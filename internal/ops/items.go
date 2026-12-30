package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// notReadyGrace is how long a pool's figures may stay not ready before status names it: a failover's
// leader waits a report from each node and fill_cover, and marks an unreported node's disks down
// after node_down_after.
const notReadyGrace = core.Tick(10_000_000)

func (v *view) items(st *Status) {
	for _, r := range pgRules {
		var pgs []string
		for i := range st.PGs {
			if p := &st.PGs[i]; pgRule(p) == r {
				pgs = append(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG))
			}
		}
		if len(pgs) > 0 {
			what := r.what
			if r.id == "pg_peering" {
				what += st.logFull(pgs)
			}
			what += st.givenUpWait(pgs) + st.heldWait(pgs) + st.lostWait(pgs)
			st.Now = append(st.Now, item(r.id, fmt.Sprintf("%s %s", count(len(pgs), "PG"), what), "rock-solid explain pg "+pgs[0]))
		}
	}
	st.stuckWrites()
	for _, g := range st.Groups {
		id := "group_short"
		switch {
		case g.Health == Healthy:
			continue
		case g.lost:
			id = "group_lost"
		case (g.Control && g.Leader == 0 || g.leaderless) && g.Health > Degraded:
			id = "no_leader"
		case g.held != "":
			id = g.held
		case g.Health > Degraded:
			id = "group_no_majority"
		case g.Control && g.Leader == 0 && g.Up == 0:
			if v.src.From != "none" {
				// The item below names it, with the table the map comes from instead.
				continue
			}
			id = "no_control_plane_read"
		case g.Control && g.Leader == 0 || g.electing:
			id = "electing"
		case g.Halted > 0:
			id = "halted_replica"
		}
		it := item(id, groupName(g)+": "+g.Text, "rock-solid explain group "+groupArg(g))
		if id == "no_leader" && g.Control && v.unreadLead() != "" {
			it.Action = "restart that voter, so one that reads the record wins the lead: one that keeps it runs a build from before voters handed it on"
			if v.ctl == nil {
				it.Action = noReader
			}
		}
		st.Now = append(st.Now, it)
	}
	if len(v.in.Violations) > 0 {
		st.Now = append(st.Now, item("safety_check_failed", fmt.Sprintf("the auditor found %s, first %s", count(len(v.in.Violations), "violation"), v.in.Violations[0].Check), ""))
	}
	if v.notEnough() {
		st.Now = append(st.Now, item("not_enough_read", "no control-plane voter answered and the nodes read hold fewer than half the newest table's disks", ""))
	}
	if v.ctl == nil && v.src.From != "none" {
		why, act := "no control-plane voter answered", ""
		if v.ctlRead() {
			why, act = "no control-plane voter that answered can read the control record", noReader
		}
		it := item("no_control_plane_read", fmt.Sprintf("%s: the cluster map is %s's table %d, without sessions or groups", why, NodeName(v.src.Node), v.src.Epoch), "")
		it.Action = cmp.Or(act, it.Action)
		st.Now = append(st.Now, it)
	}
	v.unreadVoters(st)
	for _, n := range st.Nodes {
		switch {
		case n.Mark == "down":
			text, target := NodeName(n.Node)+" is down in the cluster map", explainNode(n.Node)
			if i := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Node == n.Node && d.Damped }); i >= 0 {
				if d := st.Disks[i]; d.Needed && !d.Refilled {
					text += fmt.Sprintf("; flap damping holds disk %d, which a PG cannot serve without and placement cannot refill, so it rejoins at the leader's next pass once its heartbeats are normal", d.Disk)
				} else {
					text += fmt.Sprintf("; flap damping holds disk %d down until its heartbeats have been normal for flap_window", d.Disk)
				}
				target = fmt.Sprintf("rock-solid explain disk %d", st.Disks[i].Disk)
			}
			st.Now = append(st.Now, item("member_down", text+v.tooOld(st, n), target))
		case !n.Read && n.Node != 0:
			text := n.CantReach() + v.tooOld(st, n)
			if n.Mark == "" {
				if mounts := countMounts(st.Mounts, n.Node); mounts > 0 {
					text += "; the session table lists " + count(mounts, "mount") + " on it"
				}
			}
			rule := "node_unreached"
			if v.unheard(st, n.Node) {
				rule = "node_silent"
				text += "; the control plane's leader has not reported hearing from it since, so it may have just stopped"
			}
			it := item(rule, text, explainNode(n.Node))
			if rule == "node_unreached" && n.MapRead && n.Mark == "" && countMounts(st.Mounts, n.Node) == 0 && !v.mayVote(n.Node) && !v.named(st, n.Node) {
				it.Action = "nothing if the node has left the cluster: it holds no disk, vote or mount; else " + it.Action
			}
			st.Now = append(st.Now, it)
		case n.Formatting.Of != 0:
			f := n.Formatting
			st.Now = append(st.Now, item("disk_formatting", fmt.Sprintf("%s is formatting its disk file %s before it serves: %s of %s written", NodeName(n.Node), f.Path, mib(f.Bytes), mib(f.Of)), explainNode(n.Node)))
		case n.CtlVoter.FormatError != "":
			st.Now = append(st.Now, item("voter_format_failed", fmt.Sprintf("%s could not format its control-plane disk file: %s; it stays up with no log, which never votes, so voters that wait on its answer wait until it starts with one", NodeName(n.Node), n.CtlVoter.FormatError), explainNode(n.Node)))
		case n.CtlVoter.Fenced:
			text := fmt.Sprintf("%s lost its control-plane log, which a voter holding one recorded: the lost log may have voted, so it never starts under its node ID", NodeName(n.Node))
			ctl, rule := slices.IndexFunc(st.Groups, func(g GroupStatus) bool { return g.Control }), "voter_fenced"
			switch {
			case v.ctl == nil || ctl < 0:
			case slices.Contains(v.ctl.VotersFenced, n.Node):
				if i := slices.IndexFunc(st.Groups[ctl].VoterChanges, func(c VoterChange) bool { return c.Node == n.Node }); i >= 0 {
					c := st.Groups[ctl].VoterChanges[i]
					text += "; the group committed its fence: " + c.Text
					if c.Done {
						rule = "voter_replaced"
					}
				}
			default:
				text += "; the group has not committed its fence yet, which the leader does from the recording voter's next report: until then replace-voter refuses it"
			}
			st.Now = append(st.Now, item(rule, text, explainNode(n.Node)))
		case n.CtlVoter.Asking:
			text := NodeName(n.Node) + " has no control-plane log and asks every voter before it makes one"
			if v := n.CtlVoter.Silent; len(v) > 0 {
				text += fmt.Sprintf("; nodes %v have not answered", v)
			}
			if v := n.CtlVoter.NoLog; len(v) > 0 {
				text += fmt.Sprintf("; nodes %v answered with no log while a voter holding one recorded them, so their lost logs may have voted: it waits until they start or are replaced", v)
			}
			rule := "voter_asking"
			if len(n.CtlVoter.NoLog) > 0 {
				rule = "voter_waits_replace"
			}
			st.Now = append(st.Now, item(rule, text, explainNode(n.Node)))
		case len(n.Unanswered) > 0:
			st.Now = append(st.Now, item("loops_unanswered", fmt.Sprintf("%s: loops %v did not answer in time", NodeName(n.Node), n.Unanswered), explainNode(n.Node)))
		}
	}
	v.leaderCutOff(st)
	for _, d := range st.Disks {
		if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == d.Node }); d.Mark == "down" && (i < 0 || st.Nodes[i].Mark != "down") {
			st.Now = append(st.Now, item("member_down", fmt.Sprintf("disk %d (%s) is down in the cluster map", d.Disk, NodeName(d.Node)), explainDisk(d.Disk)))
		}
		if d.rebuilding() {
			st.Now = append(st.Now, item("disk_rebuilding", fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), rebuildingText(d.Store)), explainDisk(d.Disk)))
		}
		if len(d.Floor.LostPGs) > 0 {
			text := fmt.Sprintf("disk %d (%s) passed a record it could not read; %s", d.Disk, NodeName(d.Node), st.lostPGsText(d.Floor.LostPGs))
			st.Now = append(st.Now, item("disk_lost_record", text, explainDisk(d.Disk)))
		}
	}
	for _, r := range v.in.Reads {
		if f := r.Facts; f != nil && f.Recorder.Error != "" {
			st.Now = append(st.Now, item("recorder_not_writing", fmt.Sprintf("%s: the flight recorder is not writing: %s, %d lines lost", NodeName(r.Node), f.Recorder.Error, f.Recorder.LinesLost), explainNode(r.Node)))
		}
	}
	var unsized []uint32
	for _, p := range st.Pools {
		if p.Full {
			st.Now = append(st.Now, item("pool_full", fmt.Sprintf("pool %d %s", p.Pool, poolFullWhat), ""))
		}
		if !p.Ready {
			if p.NotReadyUs < notReadyGrace {
				continue
			}
			waits := "its disks' fills"
			if len(p.Unsized) > 0 {
				var ds []string
				for _, d := range p.Unsized {
					ds = append(ds, strconv.FormatUint(uint64(d), 10))
				}
				waits = "disk " + ds[0] + "'s size"
				if len(ds) > 1 {
					waits = "the sizes of disks " + strings.Join(ds, ", ")
				}
			}
			st.Now = append(st.Now, item("pool_not_ready", fmt.Sprintf("pool %d: figures not ready, waiting on %s", p.Pool, waits), ""))
		}
		for _, d := range p.Unsized {
			if !slices.Contains(unsized, d) {
				unsized = append(unsized, d)
				st.Now = append(st.Now, item("disk_unsized", fmt.Sprintf("disk %d: size unknown, its node has not reported to this leader", d), explainDisk(d)))
			}
		}
	}
	for _, m := range st.Mounts {
		for _, f := range mountRules(m) {
			st.Now = append(st.Now, item(f.id, fmt.Sprintf("%s on %s %s", mountName(m), mountNode(m), f.what), "rock-solid explain mount "+mountArg(m)))
		}
	}
	v.ruleItems(st)
	slices.SortStableFunc(st.Now, func(a, b Item) int { return cmp.Compare(b.State, a.State) })
	v.rebuildItems(st)
	if v.leader != nil {
		st.Evictions = v.leader.Evictions
		for _, e := range v.leader.Evictions {
			at := v.in.At.Add(us(e.FenceInUs))
			text := fmt.Sprintf("session %d on %s is being evicted: the leader renews it no more and fences it at %s at the earliest", e.Session, v.nodeName(e.Node), Stamp(at))
			if e.AskedBy != 0 {
				text += fmt.Sprintf("; %s asked at %s", NodeName(e.AskedBy), Stamp(v.in.At.Add(-us(e.AgeUs))))
			}
			st.Coming = append(st.Coming, item("session_evicting", text, explainNode(e.Node)))
		}
	}
}

// leaderCutOff names the disks the leader keeps up though silent, as it was cut off itself. While its cuts come back it says so with
// no disk silent too, so that the item stays as long as they do.
func (v *view) leaderCutOff(st *Status) {
	var disks, nodes []string
	for _, d := range st.Disks {
		if d.Doubted {
			disks = append(disks, strconv.Itoa(int(d.Disk)))
			if n := NodeName(d.Node); !slices.Contains(nodes, n) {
				nodes = append(nodes, n)
			}
		}
	}
	if v.leader == nil || v.leader.CutOff == nil || len(disks) == 0 && v.leader.CutOff.AgainUs == 0 {
		return
	}
	c, explain := v.leader.CutOff, explainNode(v.src.Node)
	text := fmt.Sprintf("the control plane's leader, %s, was cut off from the other nodes itself, or stood still, ", NodeName(v.src.Node))
	if c.AgainUs == 0 {
		text += fmt.Sprintf("until %s ago, so it marks no disk down for its silence for another %s", tenths(c.AgeUs), tenths(c.LeftUs))
	} else {
		text += fmt.Sprintf("again and again for %s, last %s ago, so it marks a silent disk down only once it was in touch for 17s in all", tenths(c.AgainUs), tenths(c.AgeUs))
	}
	if len(disks) > 0 {
		what := "disk"
		if len(disks) > 1 {
			what = "disks"
		}
		text += fmt.Sprintf("; silent now: %s %s (%s)", what, andList(disks), andList(nodes))
		explain = "rock-solid explain disk " + disks[0]
	}
	st.Now = append(st.Now, item("leader_cut_off", text, explain))
}

func tenths(t core.Tick) string { return us(t).Round(100 * time.Millisecond).String() }

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if y, ok := strings.CutSuffix(what, "y"); ok {
		return fmt.Sprintf("%d %sies", n, y)
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (v *view) summary(st *Status) string {
	switch st.State {
	case Healthy:
		if len(st.PGs) == 0 {
			return "No pool yet, so no PG holds data; every group has all its voters."
		}
		if slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return st.unreadMember(p) != nil }) {
			return pgSafety(st)
		}
		return "Every PG has all its copies and every group all its voters."
	case NotEnoughRead:
		return "No control-plane voter answered and the nodes that did hold fewer than half the newest table's disks: this collector cannot tell a current cluster map from a stale one."
	case SafetyFailed:
		return "The auditor found a fact the protocol forbids: collect a support bundle before changing anything."
	}
	var b strings.Builder
	switch st.State {
	case Degraded:
		b.WriteString(pgSafety(st))
	case AtRisk:
		b.WriteString("One more failure can lose acknowledged writes.")
	case Unavailable:
		b.WriteString("Some data cannot be read or written.")
	}
	if len(st.Now) > 0 {
		b.WriteString(" " + st.Now[0].Text + ".")
		if st.State != Degraded && !strings.HasPrefix(st.Now[0].Explain, "rock-solid explain pg ") {
			b.WriteString(" PGs: " + pgSafety(st))
		}
	}
	if len(st.Coming) > 0 {
		b.WriteString(" Next: " + st.Coming[0].Text + ".")
	}
	return b.String()
}

// pgSafety is whether the PGs' data is safe, as far as this collector knows.
func pgSafety(st *Status) string {
	switch {
	case len(st.PGs) == 0:
		return "No pool yet, so no PG holds data."
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return len(p.UnfoundKept) > 0 }):
		p := st.PGs[slices.IndexFunc(st.PGs, func(p PGStatus) bool { return len(p.UnfoundKept) > 0 })]
		return fmt.Sprintf("PG %d.%d has %s no disk up can prove whole: bring back a disk that is off and may hold them, or if none is coming back, give them up, again if you did before, losing the writes after the newest copy left: rock-solid pg give-up %d %d.", p.Pool, p.PG, count(len(p.UnfoundKept), "unfound chunk"), p.Pool, p.PG)
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return p.Health >= AtRisk }):
		return "Some PG can lose acknowledged writes to one more failure, or cannot be read or written."
	case !slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return p.Known }):
		return "Whether the data is safe is not known: no PG's copies are known."
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return !p.Known && p.Up < p.Replicas }):
		return "Whether the data is safe is not known: some PG with a member down in the cluster map has its copies unknown."
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return st.unreadMember(p) != nil }):
		p := st.PGs[slices.IndexFunc(st.PGs, func(p PGStatus) bool { return st.unreadMember(p) != nil })]
		m := st.unreadMember(p)
		return fmt.Sprintf("Whether the data is safe is not known: PG %d.%d has a member up in the cluster map on disk %d, which %s did not report to this collector.", p.Pool, p.PG, m.Disk, NodeName(m.Node))
	}
	if i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return p.State == "peering" }); i >= 0 {
		return fmt.Sprintf("Whether the data is safe is not known: PG %d.%d is peering, its copies not yet decided.", st.PGs[i].Pool, st.PGs[i].PG)
	}
	if slices.ContainsFunc(st.Mounts, func(m MountStatus) bool { return m.LostFiles > 0 || len(m.UnreadableFiles) > 0 }) {
		return "A mount lost writes before they reached the disks. Of the PGs known, every chunk has two clean copies or the one its pool keeps."
	}
	return "Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps."
}

// unreadMember is a member of p up in the cluster map on a disk its node's read report does not
// name, nil for none: the node was not read, its disk's loop did not answer, or its store is not
// running. Its copy counts clean only by the primary's last word, and a control plane without a
// leader never marks it down.
func (st *Status) unreadMember(p PGStatus) *PGMember {
	for i, m := range p.Members {
		if j := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == m.Disk }); m.Mark == "up" && (j < 0 || st.Disks[j].Unreported) {
			return &p.Members[i]
		}
	}
	return nil
}
