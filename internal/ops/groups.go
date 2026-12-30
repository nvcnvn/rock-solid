package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// GroupStatus is a metadata group, or the control-plane group: its voters, how many are up and
// halted, the leader its replicas support, 0 for none, and each replica read.
type GroupStatus struct {
	Group    uint64         `json:"group"`
	Control  bool           `json:"control_plane"`
	Voters   []Voter        `json:"voters"`
	Replicas []GroupReplica `json:"replicas"`
	Up       uint32         `json:"up"`
	Halted   uint32         `json:"halted"`
	Leader   uint64         `json:"leader"`
	Health   State          `json:"health"`
	Text     string         `json:"text" name:"yes"`
	// Purge is the state of the group's purger on its leader's node, "" for the control-plane group and for a group
	// whose leader this collector did not read.
	Purge string `json:"purge" name:"no"`
	// Spare reports that the group keeps a majority of its voters up after one more node holding one
	// of them stops, and NoMajority that half its voters or more are down or halted now.
	Spare      bool `json:"keeps_majority_losing_one_more"`
	NoMajority bool `json:"no_majority"`
	// VoterChanges are the control-plane group's voter replacements and deletions, none for a metadata group.
	VoterChanges []VoterChange `json:"voter_changes"`
	// LeaderChanges are the group's last leaders the replicas this read reached learned of, newest
	// first, each aged by the replica that learned it first.
	LeaderChanges []LeaderChange `json:"leader_changes"`
	// AuditLog is the control-plane group's newest audit entries, as its committed state holds them.
	AuditLog []AuditRecord `json:"audit_log"`
	// purgeBad is whether Purge says the purger is missing or stalled, and lost whether the group
	// lost its majority for good.
	purgeBad, lost bool
	// seats are the voters of each half of its configuration, one half unless joint, as a stop counts them.
	seats [][]seat
	// reads are the nodes of the control-plane voters read that can read the control record, and
	// unread whether another cannot.
	reads  []uint32
	unread bool
	// leaderless is whether a metadata group's voters read name no leader while a majority is up,
	// and electing whether that alone keeps it from Healthy, within a failover's budget.
	leaderless, electing bool
	// held is the rule of a group whose leader answers clients nothing for now, one a metadata restore has not
	// loaded whole or one that waits for a session table, empty for any other.
	held string
}

// VoterChange is a control-plane voter's replacement or deletion: its node, whether it is done, and
// what it waits on.
type VoterChange struct {
	Node uint32 `json:"node"`
	Done bool   `json:"done"`
	Text string `json:"text" name:"yes"`
}

// Leaderless reports whether a metadata group's voters read name no leader while a majority of
// them is up: a collector reads it again after a failover to tell an election from a group that
// never elects.
func (g GroupStatus) Leaderless() bool { return g.leaderless }

// GroupReplica is a replica of a group as its node reported it: its term, commit index and the
// leader it supports, 0 for none; and, as the group's leader read reports it, its Progress:
// "leader", "cut off", "up to date", "catching up" or "unknown", and the committed entries it lacks.
type GroupReplica struct {
	ID       uint64   `json:"id"`
	Node     uint32   `json:"node"`
	Term     uint64   `json:"term"`
	Commit   uint64   `json:"commit"`
	Leader   uint64   `json:"leader"`
	Voters   []uint64 `json:"voters,omitempty"`
	Progress string   `json:"progress" name:"no"`
	Behind   uint64   `json:"entries_behind"`
	// NamingRetries is the replica's facts' NamingRetries.
	NamingRetries uint32 `json:"naming_retries,omitempty"`
	// Checks, CheckIndex, CheckHash and CheckReplayed are the replica's facts'.
	Checks        bool   `json:"checks,omitempty"`
	CheckIndex    uint64 `json:"check_index,omitempty"`
	CheckHash     uint64 `json:"check_hash,omitempty"`
	CheckReplayed bool   `json:"check_replayed,omitempty"`
	// Halted reports that the replica stopped applying, as one a comparison found different.
	Halted bool `json:"halted,omitempty"`
	// HandingTo is the replica's facts' HandingTo.
	HandingTo uint64 `json:"handing_to,omitempty"`
}

// groupVoters is meta.Voters, the voters the leader places in every metadata group.
const groupVoters = 3

// rate is s's health from its n voters, live of them up and not halted, those halted for causes.
func (s *GroupStatus) rate(n, live uint32, causes []string) {
	switch {
	case n == 0:
		s.Health, s.Text = Degraded, "no voter placed yet: no node that holds metadata has a drive in the cluster"
	case 2*live <= n:
		s.Health, s.Text, s.NoMajority = Unavailable, fmt.Sprintf("%d of %d voters up", live, n), true
		if s.Halted > 0 {
			s.Text += " and not halted"
		}
		s.Text += ", no majority"
		if s.Halted > 0 {
			s.Text += fmt.Sprintf("; %d halted%s", s.Halted, haltWhy(causes, s.Halted >= n))
		}
	case s.Halted > 0:
		s.Health, s.Text = Degraded, fmt.Sprintf("%d of %d voters halted%s", s.Halted, n, haltWhy(causes, false))
	case live < n:
		s.Health, s.Text = Degraded, fmt.Sprintf("short a voter: %d of %d up", live, n)
	default:
		s.Health, s.Text = Healthy, "healthy"
	}
}

// formatting names the drives the nodes read have under format, "" for none.
func (v *view) formatting() string {
	var nodes []string
	for _, f := range v.read {
		n := 0
		for _, d := range f.Disks {
			if d.State == "formatting" {
				n++
			}
		}
		if n > 0 {
			nodes = append(nodes, fmt.Sprintf("%s of %s", count(n, "drive"), NodeName(f.Node.ID)))
		}
	}
	if nodes == nil {
		return ""
	}
	return ", with " + strings.Join(nodes, ", ") + " still under format"
}

// haltWhy is how a group's voters halted, at an entry their release cannot decode, by a replica
// comparison or on a lost log, with what to do about each; all is whether every voter halted.
func haltWhy(causes []string, all bool) string {
	var why []string
	if slices.Contains(causes, "decode") {
		why = append(why, "at an entry their release cannot decode, so run the release of the group's other voters on their nodes")
	}
	if slices.Contains(causes, "lost log") {
		why = append(why, "on a heartbeat showing their disk lost writes they had acknowledged, under the same log, which the control plane replaces them for after refill_after, so check that disk for a volatile write cache or a restored image")
	}
	switch {
	case slices.Contains(causes, "comparison") && all:
		why = append(why, "by a replica comparison, which replaces none of them, so the group stays down, each replica's state on its disk, until it is recovered from a chosen replica or a metadata export, which no command does yet: keep those disks, check that their nodes run one release, and collect a support bundle, which keeps no replica's state: rock-solid support-bundle")
	case slices.Contains(causes, "comparison"):
		why = append(why, "by a replica comparison, so check that their nodes run the release of the group's other voters; the replacement deletes their state, and a support bundle keeps no replica's state: rock-solid support-bundle")
	}
	var stopped []string
	for _, c := range causes {
		if err, ok := strings.CutPrefix(c, "stopped: "); ok {
			stopped = append(stopped, err)
		}
	}
	switch {
	case len(stopped) > 0 && all:
		why = append(why, "by their own stores, "+strings.Join(stopped, "; ")+", which the control plane replaces none of, since no majority holds the plan, so the group stays down until their nodes restart and a majority of those stores open again: keep those disks")
	default:
		for _, err := range stopped {
			why = append(why, "by its own store, "+err+", which the control plane replaces after refill_after")
		}
	}
	if len(why) == 0 {
		return ""
	}
	return " " + strings.Join(why, ", and ")
}

func (v *view) groups() []GroupStatus {
	cg := v.controlGroup()
	out := []GroupStatus{cg}
	if v.ctl == nil {
		return out
	}
	for _, g := range v.ctl.Groups {
		if g.Group == cg.Group {
			continue
		}
		s := GroupStatus{Group: g.Group, Voters: g.Voters, Replicas: []GroupReplica{}}
		for _, f := range v.read {
			for _, r := range f.Replicas {
				if r.Group == g.Group {
					s.Replicas = append(s.Replicas, GroupReplica{ID: r.ID, Node: f.Node.ID, Term: r.Term, Commit: r.Commit, Leader: r.Leader, Voters: r.Voters, NamingRetries: r.NamingRetries, Checks: r.Checks, CheckIndex: r.CheckIndex, CheckHash: r.CheckHash, CheckReplayed: r.CheckReplayed, Halted: r.HaltIndex != 0, HandingTo: r.HandingTo})
				}
			}
		}
		var live, empty, read, blanks, naming uint32
		var causes, lost []string
		var seats []seat
		var lead *Replica
		for _, f := range v.read {
			for i, r := range f.Replicas {
				if r.Group == g.Group && r.Leader == r.ID && (lead == nil || r.Term > lead.Term) {
					lead = &f.Replicas[i]
				}
			}
		}
		for i := range s.Replicas {
			s.Replicas[i].progress(lead)
		}
		heard := func(id uint64) bool {
			return lead == nil || id == lead.ID || slices.ContainsFunc(lead.Followers, func(fl Follower) bool { return fl.ID == id && fl.Live })
		}
		for _, vt := range g.Voters {
			if why := v.lostLog(vt.Disk); why != "" {
				lost = append(lost, fmt.Sprintf("replica %d's disk %d %s", vt.ID, vt.Disk, why))
			}
			up := slices.ContainsFunc(v.ctl.Disks, func(d RecordedDisk) bool { return d.Disk == vt.Disk && d.Up && !d.Gone })
			halted, blank, seen := false, false, false
			for _, f := range v.read {
				for _, r := range f.Replicas {
					if r.Group == g.Group && r.ID == vt.ID {
						switch {
						case r.Error != "":
							halted, causes = true, append(causes, "stopped: "+r.Error)
						case r.HaltIndex != 0:
							halted, causes = true, append(causes, r.HaltCause)
						case r.Term == 0 && r.Commit == 0:
							blank = true
							if r.NamingRetries > 0 {
								naming++
							}
						}
						s.Leader, read, seen = max(s.Leader, r.Leader), read+1, true
					}
				}
			}
			if up && !blank {
				s.Up++
			}
			if halted {
				s.Halted++
			}
			if up && blank {
				empty++
			}
			if blank {
				blanks++
			}
			if up && !halted && !blank {
				live++
			}
			seats = append(seats, seat{vt.ID, vt.Node, up && !halted && !blank && heard(vt.ID) && (seen || lead != nil && !v.answeredWhole(vt.Node))})
		}
		s.seats = [][]seat{seats}
		switch {
		case lead != nil && len(lead.Outgoing) > 0:
			s.seats = [][]seat{v.half(g.Group, lead.Incoming, seats, heard), v.half(g.Group, lead.Outgoing, seats, heard)}
		case lead != nil:
			ids := []uint64{lead.ID}
			for _, fl := range lead.Followers {
				if !fl.Learner {
					ids = append(ids, fl.ID)
				}
			}
			s.seats = [][]seat{v.half(g.Group, ids, seats, heard)}
		}
		s.rate(uint32(len(g.Voters)), live, causes)
		if len(g.Voters) == 0 {
			s.Text += v.formatting()
		}
		if lead == nil || !lead.Restoring {
			s.Purge, s.purgeBad = v.purger(g.Group)
		}
		if n := len(g.Voters); s.Health == Healthy && n < groupVoters {
			s.Health, s.Text = Degraded, fmt.Sprintf("%d of %d voters placed, so one node stopping leaves it without a majority: a cluster needs three nodes that hold metadata", n, groupVoters)
		}
		if empty > 0 {
			s.Text += fmt.Sprintf("; %d up but empty, at term 0 with nothing committed", empty)
		}
		if naming > 0 {
			s.Text += fmt.Sprintf("; %d not started, its disk short of room for the round that names it", naming)
		}
		if read > 0 && s.Leader == 0 {
			since := v.in.leaderless(g.Group)
			s.noLeader(since)
			if slow := v.slowReplica(g); since > Failover && !s.NoMajority && slow != "" {
				s.Text += "; " + slow
			}
		}
		s.Text += hangNear(lead)
		if wait := v.waitsSessions(lead); wait != "" {
			s.Health, s.held, s.Text = Unavailable, "sessions_behind", wait
		}
		if lead != nil && lead.Restoring && s.Leader != 0 && !s.NoMajority {
			s.Health, s.held = Unavailable, "restore_loading"
			s.Text = "restore loading: it answers no client until rock-solid meta restore ends"
			if idle := us(lead.RestoreIdleUs); idle > restoreIdle {
				s.held = "restore_unfinished"
				s.Text = fmt.Sprintf("restore unfinished: nothing loaded for %s, and it answers no client until rock-solid meta restore is run again, from the same export", idle.Round(time.Second))
			}
		}
		// A voter at term 0 with nothing committed is one no leader reached, so the group's
		// configuration may not hold it: the voters that can elect are the others.
		if n := uint32(len(g.Voters)) - blanks; s.Health == Unavailable && s.Leader == 0 && len(lost) > 0 && 2*(n-uint32(len(lost))) <= n {
			s.lost = true
			s.Text += "; " + strings.Join(lost, ", and ") + ", so no majority of its voters with a log can return, and only a restore from a metadata export brings the group back, once you have confirmed that drive was wiped: rock-solid meta restore -from <the newest verified export>"
		}
		out = append(out, s)
	}
	for i := range out {
		out[i].Spare, out[i].LeaderChanges = out[i].spare(), v.leaderChanges(out[i].Group)
	}
	return out
}

// leaderChanges merges the leader changes group's replicas read report: one per term and leader,
// the oldest age of those reporting it, newest first.
func (v *view) leaderChanges(group uint64) []LeaderChange {
	var out []LeaderChange
	for _, f := range v.read {
		for _, r := range f.Replicas {
			if r.Group != group {
				continue
			}
			for _, c := range r.LeaderChanges {
				if i := slices.IndexFunc(out, func(o LeaderChange) bool { return o.Term == c.Term && o.Leader == c.Leader }); i >= 0 {
					out[i].AgeUs = max(out[i].AgeUs, c.AgeUs)
				} else {
					out = append(out, c)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b LeaderChange) int {
		return cmp.Or(cmp.Compare(b.Term, a.Term), cmp.Compare(a.Leader, b.Leader))
	})
	return out
}

// progress sets how far r is behind lead, the group's leader read, nil for none: the leader
// itself, a follower the leader does not hear (cut off), one whose acknowledged index reached the
// leader's commit index, one that has not, or unknown with no leader read or one that names no such
// follower; Behind is how many committed entries a follower lacks.
func (r *GroupReplica) progress(lead *Replica) {
	k := -1
	if lead != nil {
		k = slices.IndexFunc(lead.Followers, func(fl Follower) bool { return fl.ID == r.ID })
	}
	switch {
	case lead != nil && r.ID == lead.ID:
		r.Progress = "leader"
	case k < 0:
		r.Progress = "unknown"
		return
	case !lead.Followers[k].Live:
		r.Progress = "cut off"
	case lead.Followers[k].Match >= lead.Commit:
		r.Progress = "up to date"
	default:
		r.Progress = "catching up"
	}
	if k >= 0 && lead.Followers[k].Match < lead.Commit {
		r.Behind = lead.Commit - lead.Followers[k].Match
	}
}

// spare reports that every half of g's configuration keeps a majority of its voters up after any one
// more node holding one of its voters stops, as SafeToStop counts them but for a voter in maintenance, up here until it stops.
func (g *GroupStatus) spare() bool {
	for _, half := range g.seats {
		for _, x := range half {
			for _, h := range g.seats {
				up := 0
				for _, y := range h {
					if y.up && y.node != x.node {
						up++
					}
				}
				if 2*up <= len(h) {
					return false
				}
			}
		}
	}
	return len(g.seats) > 0
}

// metaVerdict is how many of gs are short a voter, fewer up than placed, and the names of those
// that lose their majority if one more node stops: none means metadata can lose one more node.
func metaVerdict(gs []GroupStatus) (short uint32, noSpare []string) {
	noSpare = []string{}
	for _, g := range gs {
		if g.Up < uint32(len(g.Voters)) {
			short++
		}
		if !g.Spare {
			noSpare = append(noSpare, groupName(g))
		}
	}
	return short, noSpare
}

// noLeader rates a metadata group whose voters read name no leader, read so for since: with a
// majority up, an election until a failover's budget runs out, then a group that commits nothing.
func (s *GroupStatus) noLeader(since time.Duration) {
	switch {
	case s.Health == Unavailable:
		s.Text += "; no leader"
	case since > Failover:
		s.leaderless = true
		s.Health, s.Text = Unavailable, fmt.Sprintf("no leader for %s, longer than a failover takes, with a majority of its voters up: it commits nothing", since.Round(time.Second))
	case s.Health == Healthy:
		s.leaderless, s.electing = true, true
		s.Health, s.Text = Degraded, "electing a leader"
	default:
		s.leaderless = true
		s.Text += "; electing a leader"
	}
}

// controlGroup is the control-plane group as its voters answered: a leader under its lease and the
// followers whose fortification of it runs, or how long none has been seen, each half of a joint
// configuration rated by its own majority. Up is the voters live under the leader, without one those
// that answered.
func (v *view) controlGroup() GroupStatus {
	s := GroupStatus{Control: true, Replicas: []GroupReplica{}}
	var lead *Replica
	var halted []uint64
	var causes []string
	for _, f := range v.read {
		if !slices.Contains(f.Node.Roles, "control-plane") {
			for _, h := range f.Node.Hosts {
				if h.Ctl && !v.notVoter(h.Node) && !slices.ContainsFunc(s.Voters, func(x Voter) bool { return x.Node == h.Node }) {
					s.Voters = append(s.Voters, Voter{Node: h.Node})
				}
			}
			continue
		}
		if v.notVoter(f.Node.ID) {
			continue
		}
		if !slices.ContainsFunc(s.Voters, func(x Voter) bool { return x.Node == f.Node.ID }) {
			s.Voters = append(s.Voters, Voter{Node: f.Node.ID})
		}
		s.Up++
		if cannotRead(f) {
			s.unread = true
		} else if f.Ctl != nil {
			s.reads = append(s.reads, f.Node.ID)
		}
		if len(f.Replicas) > 0 {
			r := f.Replicas[0]
			s.Group = r.Group
			s.Replicas = append(s.Replicas, GroupReplica{ID: r.ID, Node: f.Node.ID, Term: r.Term, Commit: r.Commit, Leader: r.Leader, Voters: r.Voters, Checks: r.Checks, CheckIndex: r.CheckIndex, CheckHash: r.CheckHash, CheckReplayed: r.CheckReplayed, Halted: r.HaltIndex != 0, HandingTo: r.HandingTo})
			if i := slices.IndexFunc(s.Voters, func(x Voter) bool { return x.Node == f.Node.ID }); i >= 0 {
				s.Voters[i].ID = r.ID
			}
			if r.Leader == r.ID && r.Lease && !cannotRead(f) {
				s.Leader, lead = r.ID, &f.Replicas[0]
			}
			if r.HaltIndex != 0 {
				halted, causes = append(halted, r.ID), append(causes, r.HaltCause)
			}
		}
	}
	if v.ctl != nil {
		s.AuditLog = v.ctl.AuditLog
		for _, g := range v.ctl.Groups {
			for _, vt := range g.Voters {
				if i := slices.IndexFunc(s.Voters, func(x Voter) bool { return x.Node == vt.Node }); g.Group == s.Group && i >= 0 {
					s.Voters[i].ID = vt.ID
				} else if g.Group == s.Group {
					s.Voters = append(s.Voters, vt)
				}
			}
		}
	}
	slices.SortFunc(s.Voters, func(a, b Voter) int { return cmp.Compare(a.Node, b.Node) })
	for i := range s.Replicas {
		s.Replicas[i].progress(lead)
	}
	var answered []seat
	for _, vt := range s.Voters {
		answered = append(answered, seat{vt.ID, vt.Node, slices.ContainsFunc(v.read, func(f *Facts) bool { return f.Node.ID == vt.Node && slices.Contains(f.Node.Roles, "control-plane") })})
	}
	s.seats = [][]seat{answered}
	switch {
	case lead != nil:
		s.Up, s.Halted = 1, uint32(len(halted))
		voters := []uint64{lead.ID}
		for _, fl := range lead.Followers {
			if !fl.Learner {
				voters = append(voters, fl.ID)
				if fl.Live {
					s.Up++
				}
			}
		}
		halves := [][]uint64{voters}
		if len(lead.Outgoing) > 0 {
			halves = [][]uint64{lead.Incoming, lead.Outgoing}
		}
		worst := s
		s.seats = nil
		for i, half := range halves {
			var live uint32
			var seats []seat
			for _, id := range half {
				up := (id == lead.ID || slices.ContainsFunc(lead.Followers, func(fl Follower) bool { return fl.ID == id && fl.Live })) && !slices.Contains(halted, id)
				if up {
					live++
				}
				node := uint32(0)
				if j := slices.IndexFunc(s.Voters, func(x Voter) bool { return x.ID == id }); j >= 0 {
					node = s.Voters[j].Node
				}
				// One that restarted answers before it has a replica, or never has one, its log lost.
				runs := !v.answeredWhole(node) || slices.ContainsFunc(s.Replicas, func(r GroupReplica) bool { return r.ID == id })
				seats = append(seats, seat{id, node, up && runs})
			}
			s.seats = append(s.seats, seats)
			h := s
			h.rate(uint32(len(half)), live, causes)
			if len(halves) > 1 {
				h.Text = [...]string{"incoming half: ", "outgoing half: "}[i] + h.Text
			}
			if i == 0 || h.Health > worst.Health {
				worst = h
			}
		}
		s.Health, s.Text = worst.Health, worst.Text
		if s.Health == Healthy {
			s.Text = "leader under its lease"
		} else {
			s.Text = "leader under its lease; " + s.Text
		}
	case s.Up == 0:
		s.Health, s.Text = Degraded, "no voter answered"
	case v.in.NoLeaderFor > Failover:
		s.Health, s.Text = Unavailable, fmt.Sprintf("no leader for %s, longer than a failover takes: no session renews, every mount's writes pause", v.in.NoLeaderFor.Round(time.Second))
		if slow := v.slowVoter(); slow != "" {
			s.Text += "; " + slow
		}
		s.Text += v.unreadLead()
	default:
		s.Health, s.Text = Degraded, "electing a leader"+v.unreadLead()
	}
	s.Text += hangNear(lead)
	s.VoterChanges = v.voterChanges(s.Group, lead)
	return s
}

// noReader is what to do while no control-plane voter that answered can read the control record.
const noReader = "get every control-plane voter to answer; if none reads the record, start one on the newest build that ever ran here; if that one cannot either, collect a support bundle and report it: a metadata export does not hold this record"

// cannotRead reports whether f is of a control-plane voter that cannot read the control record: it
// answers with the record whenever it runs its replica and can, builds from before it said more too.
func cannotRead(f *Facts) bool {
	return f.Ctl == nil && len(f.Replicas) > 0 && slices.Contains(f.Node.Roles, "control-plane")
}

// unreadLead names, after "; ", the voter that leads but cannot read the control record; "" for none.
func (v *view) unreadLead() string {
	for _, f := range v.read {
		if cannotRead(f) && f.Replicas[0].Leader == f.Replicas[0].ID && f.Replicas[0].Lease {
			return "; " + NodeName(f.Node.ID) + " holds the lead but cannot read the control record, so it can do nothing with it"
		}
	}
	return ""
}

// unreadVoters adds an item for each control-plane voter that cannot read the control record, and
// why as the builds of the voters tell it. An upgrade on its way to a voter of another build than one
// that reads the record mends it, so that only informs: the walk goes on only while status is Healthy.
func (v *view) unreadVoters(st *Status) {
	build := func(f *Facts) string {
		return (&NodeStatus{Release: f.Node.Release, Build: f.Node.Build}).release()
	}
	for _, f := range v.read {
		if !cannotRead(f) {
			continue
		}
		it := item("voter_cannot_read", fmt.Sprintf("%s, on release %s, cannot read the control record", NodeName(f.Node.ID), build(f)), explainNode(f.Node.ID))
		reads := func(same bool) *Facts {
			i := slices.IndexFunc(v.read, func(o *Facts) bool { return o.Ctl != nil && (build(o) == build(f)) == same })
			if i < 0 {
				return nil
			}
			return v.read[i]
		}
		same, other := reads(true), reads(false)
		switch {
		case same != nil:
			it.Text += fmt.Sprintf("; %s, on the same build, reads it, so %s's copy is damaged", NodeName(same.Node.ID), NodeName(f.Node.ID))
		case other != nil:
			it.Text += fmt.Sprintf("; %s, on release %s, reads it, so another build wrote it: run that one on %s", NodeName(other.Node.ID), build(other), NodeName(f.Node.ID))
			if st.UpgradeInProgress {
				it.State, it.Name = Healthy, StateName(Healthy)
			}
		default:
			it.Text += ", nor can any other voter that answered: a build none of them runs wrote it, or it is damaged"
			it.Action = noReader
		}
		if same != nil || other != nil {
			it.Text += "; it still votes and stores"
		}
		st.Now = append(st.Now, it)
	}
}

// slowest is the replica read, of those match takes, whose disk took longest to make a round of its
// log durable lately, past SlowRound, and its node's facts; nil for none.
func (v *view) slowest(match func(f *Facts, r *Replica) bool) (*Facts, *Replica) {
	var sf *Facts
	var sr *Replica
	for _, f := range v.read {
		for i := range f.Replicas {
			if r := &f.Replicas[i]; match(f, r) && us(r.SlowestRoundUs) > SlowRound && (sr == nil || r.SlowestRoundUs > sr.SlowestRoundUs) {
				sf, sr = f, r
			}
		}
	}
	return sf, sr
}

// slowTook says that a replica's disk took as long as its slowest round lately, on disk.
func slowTook(who string, r *Replica, disk string) string {
	return fmt.Sprintf("%s took %s to make a round durable on %s within the last minute or two, and a takeover waits for such rounds in turn",
		who, us(r.SlowestRoundUs).Round(time.Millisecond), disk)
}

// slowVoter names the control-plane voter read whose disk took longest to make a round of its log
// durable lately, past SlowRound, and its disk file; "" for none.
func (v *view) slowVoter() string {
	f, r := v.slowest(func(f *Facts, _ *Replica) bool { return slices.Contains(f.Node.Roles, "control-plane") })
	if r == nil {
		return ""
	}
	disk := "its disk"
	if i := slices.IndexFunc(f.Node.Flags, func(fl Flag) bool { return fl.Name == "disk" }); i >= 0 {
		disk = "its disk file " + f.Node.Flags[i].Value
	}
	return slowTook(NodeName(f.Node.ID)+"'s control-plane voter", r, disk)
}

// slowReplica names the voter of metadata group g read whose disk took longest to make a round
// durable lately, past SlowRound, and that disk; "" for none. A voter is a replica some replica of
// g read applied as one: a learner's own configuration lags its promotion when its disk is slow.
func (v *view) slowReplica(g Group) string {
	voter := func(id uint64) bool {
		return slices.ContainsFunc(v.read, func(f *Facts) bool {
			return slices.ContainsFunc(f.Replicas, func(r Replica) bool { return r.Group == g.Group && slices.Contains(r.Voters, id) })
		})
	}
	f, r := v.slowest(func(_ *Facts, r *Replica) bool { return r.Group == g.Group && voter(r.ID) })
	if r == nil {
		return ""
	}
	disk := "its disk"
	if i := slices.IndexFunc(g.Voters, func(vt Voter) bool { return vt.ID == r.ID }); i >= 0 {
		disk = fmt.Sprintf("disk %d", g.Voters[i].Disk)
	}
	return slowTook(fmt.Sprintf("replica %d on %s", r.ID, NodeName(f.Node.ID)), r, disk)
}

// hangNear says, after "; ", how long the round in flight of leader lead has waited on its disk
// once that is half the wait after which it takes the disk for hung and steps down, and past that
// wait that it has; "" otherwise.
func hangNear(lead *Replica) string {
	if lead == nil || lead.HungAfterUs == 0 || 2*lead.RoundUs < lead.HungAfterUs {
		return ""
	}
	waited, after := us(lead.RoundUs).Round(10*time.Millisecond), us(lead.HungAfterUs).Round(10*time.Millisecond)
	if lead.RoundUs >= lead.HungAfterUs {
		return fmt.Sprintf("; its leader's round has waited %s on its disk, past its %s threshold: it has taken that disk for hung and steps down", waited, after)
	}
	return fmt.Sprintf("; its leader's round has waited %s on its disk, of the %s after which it takes that disk for hung and steps down", waited, after)
}

// readRemoved reports whether the control-plane voter on node answered that a plan removed it.
func (v *view) readRemoved(node uint32) bool {
	return slices.ContainsFunc(v.read, func(f *Facts) bool { return f.Node.ID == node && f.CtlVoter != nil && f.CtlVoter.Removed })
}

// notVoter reports whether the control-plane voter on node answered, or last reported to the leader, that a plan removed it, or the
// group committed it deleted, or fenced and in no group's entry: replaced.
func (v *view) notVoter(node uint32) bool {
	if v.readRemoved(node) || v.leader != nil && slices.ContainsFunc(v.leader.RemovedVoters, func(r RemovedVoter) bool { return r.Node == node }) {
		return true
	}
	return v.ctl != nil && (slices.Contains(v.ctl.VotersDeleted, node) ||
		slices.Contains(v.ctl.VotersFenced, node) && !slices.ContainsFunc(v.ctl.Groups, func(g Group) bool {
			return slices.ContainsFunc(g.Voters, func(x Voter) bool { return x.Node == node })
		}))
}

// mayVote reports that a node read names node as a control-plane voter, which nothing read says was removed.
func (v *view) mayVote(node uint32) bool {
	return !v.notVoter(node) && slices.ContainsFunc(v.read, func(f *Facts) bool {
		return slices.ContainsFunc(f.Node.Hosts, func(h Host) bool { return h.Ctl && h.Node == node })
	})
}

// named reports that the control record still names node, which has no disk left in it: a metadata group as a voter, or a PG by a
// disk retired from it, or that a PG lacks chunks only such a disk may hold.
func (v *view) named(st *Status, node uint32) bool {
	return slices.ContainsFunc(v.ctl.Groups, func(g Group) bool {
		return slices.ContainsFunc(g.Voters, func(x Voter) bool { return x.Node == node })
	}) || slices.ContainsFunc(v.ctl.Disks, func(d RecordedDisk) bool {
		return d.Node == node && slices.ContainsFunc(st.PGs, func(p PGStatus) bool {
			return len(p.UnfoundKept) > 0 || slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == d.Disk })
		})
	})
}

// ReplaceCommand is the command that replaces the fenced control-plane voter on node.
func ReplaceCommand(node uint32) string {
	return fmt.Sprintf("rock-solid meta replace-voter -node %d -with <new node ID>=<host:port> -ctl <voters>", node)
}

// voterChanges are the control-plane group's voter changes: each fenced voter, from the fence to
// the configuration that dropped it through the replacement staged on the leader and then
// committed, and each removed voter read, from its deletion's round to the group committing it
// deleted. The configuration applied is lead's, else that of the voter read furthest applied, a
// removed one aside.
func (v *view) voterChanges(group uint64, lead *Replica) []VoterChange {
	if v.ctl == nil {
		return nil
	}
	gi := slices.IndexFunc(v.ctl.Groups, func(g Group) bool { return g.Group == group })
	if gi < 0 || len(v.ctl.Groups[gi].Voters) == 0 {
		return nil
	}
	g := v.ctl.Groups[gi]
	if lead == nil {
		for _, f := range v.read {
			if r := f.Replicas; len(r) > 0 && r[0].Group == group && f.Ctl != nil && !v.notVoter(f.Node.ID) && (lead == nil || r[0].Applied > lead.Applied) {
				lead = &r[0]
			}
		}
	}
	// A control-plane voter's replica ID is its node ID plus one offset across the group.
	off := g.Voters[0].ID - uint64(g.Voters[0].Node)
	applied := func(node uint32) bool {
		return lead != nil && slices.ContainsFunc([][]uint64{lead.Voters, lead.Incoming, lead.Outgoing}, func(ids []uint64) bool { return slices.Contains(ids, uint64(node)+off) })
	}
	in := func(vs []Voter, node uint32) bool {
		return slices.ContainsFunc(vs, func(x Voter) bool { return x.Node == node })
	}
	added := func(vs []Voter, addr string, out func(uint32) bool) string {
		for _, x := range vs {
			if out(x.Node) {
				if i := slices.IndexFunc(v.ctl.VoterAddrs, func(h Host) bool { return h.Node == x.Node }); i >= 0 {
					addr = v.ctl.VoterAddrs[i].Addr
				}
				return fmt.Sprintf("%s at %s", NodeName(x.Node), cmp.Or(addr, "an address the voters' -voters give"))
			}
		}
		return "a new voter"
	}
	removing := slices.ContainsFunc(v.read, func(f *Facts) bool {
		return f.CtlVoter != nil && f.CtlVoter.Removed && !slices.Contains(v.ctl.VotersDeleted, f.Node.ID)
	}) || v.leader != nil && slices.ContainsFunc(v.leader.RemovedVoters, func(r RemovedVoter) bool { return !slices.Contains(v.ctl.VotersDeleted, r.Node) })
	// replace-voter takes one replacement at a time: none while one is staged, the configuration
	// applied is not the committed entry's, or a removed voter awaits its deletion.
	changing := v.leader != nil && len(v.leader.StagedCtl) > 0 || removing || lead != nil && (len(lead.Outgoing) > 0 || len(lead.Voters) != len(g.Voters) ||
		slices.ContainsFunc(g.Voters, func(x Voter) bool { return !slices.Contains(lead.Voters, x.ID) }))
	var out []VoterChange
	for _, n := range v.ctl.VotersFenced {
		c := VoterChange{Node: n}
		switch staged := v.leader != nil && len(v.leader.StagedCtl) > 0; {
		case staged && in(g.Voters, n) && !in(v.leader.StagedCtl, n):
			c.Text = fmt.Sprintf("replacing %s with %s: staged on the leader, not committed", NodeName(n), added(v.leader.StagedCtl, v.leader.StagedAddr, func(x uint32) bool { return !in(g.Voters, x) }))
		case in(g.Voters, n) && changing:
			c.Text = fmt.Sprintf("%s is fenced: its replacement waits for the voter change in progress, as replace-voter takes one at a time", NodeName(n))
		case in(g.Voters, n):
			c.Text = fmt.Sprintf("%s is fenced: replace it with %s", NodeName(n), ReplaceCommand(n))
		case lead == nil:
			c.Text = fmt.Sprintf("%s's replacement is committed in the shard map; no voter read shows whether the configuration change applied it", NodeName(n))
		case applied(n):
			c.Text = fmt.Sprintf("replacing %s with %s: committed in the shard map; the configuration change that swaps them has not applied", NodeName(n), added(g.Voters, "", func(x uint32) bool { return !applied(x) }))
		default:
			c.Done, c.Text = true, fmt.Sprintf("%s was replaced: the applied configuration drops it, and fenced, it never starts under its node ID again", NodeName(n))
		}
		out = append(out, c)
	}
	for _, f := range v.read {
		cv := f.CtlVoter
		if cv == nil || !cv.Removed || slices.Contains(v.ctl.VotersDeleted, f.Node.ID) {
			continue
		}
		c := VoterChange{Node: f.Node.ID, Text: NodeName(f.Node.ID) + ", removed, "}
		switch {
		case cv.DeletionError != "":
			c.Text += "cannot tell which of its records no answer holds: " + cv.DeletionError
		case cv.DeletionDurable:
			c.Text += "holds its deletion durable: it tells the voters until an answer holds it deleted; the group has not committed it deleted"
		case cv.DeletionRound == 0:
			c.Text += "waits for the leader to tell it to delete itself"
		case len(cv.Unheld) > 0:
			c.Text += fmt.Sprintf("asks round %d, answered by nodes %v: no answer holds its records of nodes %v yet, which a voter's lost log could vote under once it is gone", cv.DeletionRound, cv.Answered, cv.Unheld)
		default:
			c.Text += fmt.Sprintf("asks round %d, answered by nodes %v, which hold its every record: it deletes itself", cv.DeletionRound, cv.Answered)
		}
		out = append(out, c)
	}
	if v.leader != nil {
		for _, r := range v.leader.RemovedVoters {
			if v.readRemoved(r.Node) || slices.Contains(v.ctl.VotersDeleted, r.Node) || slices.ContainsFunc(out, func(c VoterChange) bool { return c.Node == r.Node }) {
				continue
			}
			c := VoterChange{Node: r.Node, Text: fmt.Sprintf("%s, removed, last heard %s ago, ", NodeName(r.Node), us(r.HeardAgeUs).Round(time.Millisecond))}
			if r.NotHeard {
				c.Text = NodeName(r.Node) + ", removed, not heard since this leader took office, "
			}
			if r.Told {
				c.Text += "told to delete itself: it does once the voters it asks hold its records"
			} else {
				c.Text += "waits for the plan that removed it to complete before it deletes itself"
			}
			out = append(out, c)
		}
	}
	for _, n := range v.ctl.VotersDeleted {
		out = append(out, VoterChange{Node: n, Done: true, Text: fmt.Sprintf("%s was deleted: the group committed it, and it never starts under its node ID again", NodeName(n))})
	}
	return out
}

// purgeStallAfter is how long a purger may hold entries without finishing one before `status` says so: past
// recall_timeout plus session_lease (40 s), the longest a file's drain waits on a silent mount; one whose writes
// wait for disks it waits on as long as they do.
const purgeStallAfter = time.Minute

// restoreIdle is how long a load that a restore runs may send nothing before status calls the restore unfinished.
const restoreIdle = 30 * time.Second

// purgeSeen is how long a purger holds entries unfinished before `facts --diff` shows a row: a purge normally
// ends within 100 ms of its last change.
const purgeSeen = time.Second

// held is how long p's purger has finished no entry, or its oldest drain, entry left or entry it can't read has waited if longer: entries
// of other files end meanwhile.
func (p *PurgeFacts) held() time.Duration {
	us := p.StalledUs
	if p.Drain != nil {
		us = max(us, p.Drain.ForUs)
	}
	if p.Left != nil {
		us = max(us, p.Left.ForUs)
	}
	if p.Unread != nil {
		us = max(us, p.Unread.ForUs)
	}
	return time.Duration(us) * time.Microsecond
}

// leaderPurger is the purger facts of the replica that leads group, with its node, nil when no node read leads it
// on a storage node.
func (v *view) leaderPurger(group uint64) (node uint32, p *PurgeFacts) {
	for _, f := range v.read {
		for i := range f.Replicas {
			if r := &f.Replicas[i]; r.Group == group && r.Purge != nil && r.Leader == r.ID && r.HaltIndex == 0 {
				return f.Node.ID, r.Purge
			}
		}
	}
	return 0, nil
}

// purger is the state of group's purger as its leader reports it, and whether it is missing or stalled.
func (v *view) purger(group uint64) (string, bool) {
	node, p := v.leaderPurger(group)
	switch {
	case p == nil:
		return "", false
	case !p.HasTable:
		if waited := time.Duration(p.NoTableUs) * time.Microsecond; waited >= purgeStallAfter {
			return fmt.Sprintf("its leader %s has held no placement table for %s, which its purger waits for", NodeName(node), waited.Round(time.Second)), true
		}
		return "its leader " + NodeName(node) + " holds no placement table yet, which its purger waits for", false
	case !p.Running:
		return "no purger runs on its leader " + NodeName(node) + ", so its purge entries are never run", true
	case p.Pending == 0:
		return "its purger on " + NodeName(node) + " runs, with no entry pending", false
	}
	stalled := time.Duration(p.StalledUs) * time.Microsecond
	text := fmt.Sprintf("its purger on %s holds %s, none finished for %s", NodeName(node), count(int(p.Pending), "purge entry"), stalled.Round(time.Second))
	if p.PassSlots > 0 {
		text += fmt.Sprintf("; its last pass read %s in %s", count(int(p.PassSlots), "slot"), (time.Duration(p.PassUs) * time.Microsecond).Round(time.Millisecond))
	}
	if d := p.Drain; d != nil {
		text += "; it waits for " + v.drainWait(d)
	}
	if l := p.Left; l != nil {
		text += "; " + v.purgeLeft(l, node)
	}
	if u := p.Unread; u != nil {
		text += "; " + purgeUnread(u, node)
	}
	return text, p.held() >= purgeStallAfter
}

// lostLog says how disk's log is gone for good, "" while it may return: the record holds the disk
// gone, or, as when a drive was zeroed and started under a new node ID, a storage node was read,
// no node read names the disk's node among its peers, and a disk recorded after it, the record's
// IDs rising, is up from its device on another node. A device ID is its path's hash, so the match
// alone never proves the same drive.
func (v *view) lostLog(disk uint32) string {
	i := slices.IndexFunc(v.ctl.Disks, func(d RecordedDisk) bool { return d.Disk == disk })
	if i < 0 {
		return ""
	}
	d := v.ctl.Disks[i]
	switch {
	case d.Gone:
		return "is retired"
	case d.Up:
		return ""
	}
	named, storage := false, false
	for _, f := range v.read {
		storage = storage || slices.Contains(f.Node.Roles, "storage")
		named = named || slices.ContainsFunc(f.Node.Hosts, func(h Host) bool { return h.Node == d.Node })
	}
	if !storage || named {
		return ""
	}
	for _, x := range slices.Backward(v.ctl.Disks) {
		if x.Disk > d.Disk && x.Up && x.Device == d.Device && x.Node != d.Node {
			return fmt.Sprintf("was on %s, which no node names among its peers, and its drive reports as disk %d on %s", NodeName(d.Node), x.Disk, NodeName(x.Node))
		}
	}
	return ""
}

// seat is a voter as a stop counts it: its replica ID, its node, 0 while unknown, and whether it is up.
type seat struct {
	id   uint64
	node uint32
	up   bool
}

// half is the seats of a metadata group's voters ids, the configuration its leader reports or a
// half of a joint one: a voter of the shard map as seats has it, another up while its leader hears
// it and its replica, where read, has a term and no halt.
func (v *view) half(group uint64, ids []uint64, seats []seat, heard func(uint64) bool) []seat {
	var out []seat
	for _, id := range ids {
		if i := slices.IndexFunc(seats, func(x seat) bool { return x.id == id }); i >= 0 {
			out = append(out, seats[i])
			continue
		}
		st := seat{id: id, up: heard(id)}
		for _, f := range v.read {
			for _, r := range f.Replicas {
				if r.Group == group && r.ID == id {
					st.node, st.up = f.Node.ID, st.up && r.Term != 0 && r.HaltIndex == 0 && r.Error == ""
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// MaxAuditLog is the most audit entries a control-plane voter's facts carry.
const MaxAuditLog = 16

// AuditRecord is an operator command the control plane committed: its sequence number, when the
// command line ran, in Unix seconds, the command, its arguments, the operator and the leader's note, such as the
// refusals a forced command overrode.
type AuditRecord struct {
	Seq      uint64 `json:"seq"`
	At       uint64 `json:"at"`
	Command  string `json:"command" name:"no"`
	Args     string `json:"args" name:"yes"`
	Operator string `json:"operator" name:"yes"`
	Note     string `json:"note" name:"yes"`
}
