package ops

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func (n *NodeStatus) name() string {
	if n.Node == 0 {
		return n.Addr
	}
	return NodeName(n.Node)
}

// release is the node's release and build, unknown while its loop 0 did not answer.
func (n *NodeStatus) release() string {
	if n.Release == 0 {
		return "unknown"
	}
	if n.Build != "" {
		return strconv.FormatUint(uint64(n.Release), 10) + " (" + n.Build + ")"
	}
	return strconv.FormatUint(uint64(n.Release), 10)
}

func (n *NodeStatus) markText() string {
	s := "cluster map not read"
	switch {
	case n.Mark != "":
		s = n.Mark
	case n.MapRead:
		s = "no mark in the cluster map"
	}
	if n.OutOfService {
		s += ", out of service"
	}
	return s
}

// CantReach is why this collector holds no report of n, in the words every screen uses: the
// cluster map's mark kept apart, its Kubernetes node, and why its answer is not one, or which of
// its ports accept a connection, which saved answers do not say.
func (n *NodeStatus) CantReach() string {
	if n.Node == 0 && !n.Answered {
		return "no answer at " + n.Addr + ", an address no node names"
	}
	s := "can't reach " + n.name()
	if n.Answered {
		s = "can't read " + n.name() + "'s answer"
	}
	if n.Mark != "" {
		s += ", which the cluster map marks " + n.Mark
	} else if n.MapRead {
		s += ", which holds no disk in the cluster map"
	}
	var kube string
	if n.Kube != "unknown" {
		kube = "Kubernetes: " + n.Kube + "; "
	}
	switch {
	case n.Answered:
		return s + " (" + kube + n.Error + ")"
	case n.saved && n.Error != "":
		return s + " (" + kube + "no port facts from saved answers: " + n.Error + ")"
	case n.saved:
		return s + " (" + kube + "no port facts from saved answers)"
	case n.Addr == "":
		return s + " (" + kube + "no address known)"
	}
	port := func(ok bool) string { return map[bool]string{true: "open", false: "not accepting"}[ok] }
	return fmt.Sprintf("%s (%sloop port %s, admin port %s)", s, kube, port(n.LoopPort), port(n.AdminPort))
}

// Text is st as `rock-solid status` prints it.
func (st *Status) Text() string {
	var b strings.Builder
	read, known := 0, 0
	var rel, addrs []string
	for _, n := range st.Nodes {
		if n.Node != 0 {
			known++
		}
		switch {
		case n.Node == 0:
			addrs = append(addrs, n.Addr)
		case n.Answered:
			rel = append(rel, n.name()+" (answer unreadable)")
		case !n.Read:
			rel = append(rel, n.name()+" (can't reach)")
		case n.Release == 0:
			read++
			rel = append(rel, n.name()+" (release unknown)")
		default:
			read++
		}
	}
	names, nodes := builds(st)
	for i := range names {
		names[i] += " on " + strings.Join(nodes[i], ", ")
	}
	rel = append(names, rel...)
	switch {
	case known == 0:
		b.WriteString(fmt.Sprintf("%s · %s · no node answered at %s\n", st.Cluster, st.At, strings.Join(addrs, ", ")))
	case len(addrs) > 0:
		b.WriteString(fmt.Sprintf("%s · %s · read %d of %d nodes; no answer at %s, which no node names\n", st.Cluster, st.At, read, known, strings.Join(addrs, ", ")))
	default:
		b.WriteString(fmt.Sprintf("%s · %s · read %d of %d nodes\n", st.Cluster, st.At, read, known))
	}
	if len(rel) > 0 {
		b.WriteString(fmt.Sprintf("releases  %s", strings.Join(rel, "; ")))
		if st.Format != 0 {
			b.WriteString(fmt.Sprintf(" · format level %d", st.Format))
		}
		if st.UpgradeInProgress {
			b.WriteString(" · upgrade in progress")
		}
		b.WriteString("\n")
	}
	b.WriteString(fmt.Sprintf("%s\n%s\n", strings.ToUpper(st.Name), st.Summary))
	if st.Action != "" {
		b.WriteString(fmt.Sprintf("→ next: %s\n", st.Action))
	}
	items := func(title string, its []Item) {
		b.WriteString(title + "\n")
		if len(its) == 0 {
			b.WriteString("  nothing\n")
		}
		for _, it := range its {
			b.WriteString(fmt.Sprintf("  ■ %s · %s\n", it.Text, it.Rule))
			b.WriteString("      → " + it.Action)
			if it.Explain != "" {
				b.WriteString(" · " + it.Explain)
			}
			b.WriteString("\n")
		}
	}
	items("now", st.Now)
	items("coming up", st.Coming)
	if len(st.Violations) > 0 {
		b.WriteString("violations\n")
		for _, v := range st.Violations {
			b.WriteString(fmt.Sprintf("  ■ %s: %s\n", v.Check, v.Text))
		}
	}
	var marks, unread, unreadable []string
	up := 0
	for _, n := range st.Nodes {
		switch {
		case n.OutOfService:
			marks = append(marks, n.name()+" "+n.Mark+" and out of service")
		case n.Mark == "up":
			up++
		case n.Mark != "":
			marks = append(marks, n.name()+" "+n.Mark)
		}
		switch {
		case n.Answered:
			unreadable = append(unreadable, n.name())
		case !n.Read && n.Node != 0:
			unread = append(unread, n.name())
		}
	}
	line := fmt.Sprintf("%d up", up)
	if len(marks) > 0 {
		line += ", " + strings.Join(marks, ", ") + " (cluster map)"
	}
	if len(unreadable) > 0 {
		line += "; can't read the answer of " + strings.Join(unreadable, ", ")
	}
	if len(unread) > 0 {
		line += "; can't reach " + strings.Join(unread, ", ")
	}
	b.WriteString(fmt.Sprintf("nodes     %s\n", line))
	var full, short, risk, gone, unknown, recovering int
	for _, p := range st.PGs {
		switch {
		case p.Health == Unavailable:
			gone++
		case !p.Known:
			unknown++
		case p.Health == AtRisk:
			risk++
		case p.Health == Degraded:
			short++
		default:
			full++
		}
		if p.Recovering {
			recovering++
		}
	}
	if len(st.PGs) == 0 {
		b.WriteString("pgs       none: no pool yet\n")
	} else {
		b.WriteString(fmt.Sprintf("pgs       %d: %d with all copies, %d short, %d at risk, %d unavailable, %d unknown; %d recovering\n",
			len(st.PGs), full, short, risk, gone, unknown, recovering))
	}
	for _, p := range st.Pools {
		if !p.CannotReprotect && p.ReprotectCopying > 0 {
			b.WriteString(fmt.Sprintf("pool %d    cannot_reprotect held false while %d PGs copy, last evaluated while no PG copied\n", p.Pool, p.ReprotectCopying))
		}
	}
	var healthy, halted, other int
	ctl := ""
	for _, g := range st.Groups {
		switch {
		case g.Control:
			ctl = g.Text
			for _, c := range g.VoterChanges {
				if !c.Done {
					ctl += "; " + c.Text
				}
			}
		case g.Health == Healthy:
			healthy++
		case g.Halted > 0:
			halted++
		default:
			other++
		}
	}
	b.WriteString(fmt.Sprintf("groups    %d: %d healthy, %d short or without a majority, %d halted; control plane: %s\n", len(st.Groups)-1, healthy, other, halted, ctl))
	var working, cut, unreached, csi, stopped int
	var oldest MountStatus
	for _, m := range st.Mounts {
		if m.OldestAgeUs > oldest.OldestAgeUs {
			oldest = m
		}
		switch m.State {
		case "working":
			working++
		case "cut off":
			cut++
		case "can't reach":
			unreached++
		case "not read":
			csi++
		default:
			stopped++
		}
	}
	b.WriteString(fmt.Sprintf("mounts    %d: %d working, %d cut off, %d waiting or failed, %d not read (CSI), %d on nodes this collector can't reach", len(st.Mounts), working, cut, stopped, csi, unreached))
	if oldest.OldestAgeUs >= SlowInHand {
		b.WriteString(fmt.Sprintf("; %s on %s has had a %s in hand for %s", mountName(oldest), mountNode(oldest), oldest.Oldest, inHandFor(oldest.OldestAgeUs)))
	}
	b.WriteString("\n")
	b.WriteString(fmt.Sprintf("map       %s\n", st.Map.text()))
	return b.String()
}

func (m MapSource) text() string {
	switch m.From {
	case "leader":
		return fmt.Sprintf("the leading voter %s's, applied index %d, table %d", NodeName(m.Node), m.Applied, m.Epoch)
	case "voter":
		return fmt.Sprintf("%s's view, no leader: the highest applied index read, %d, table %d", NodeName(m.Node), m.Applied, m.Epoch)
	case "table":
		return fmt.Sprintf("%s's table %d, the newest read: no sessions or groups", NodeName(m.Node), m.Epoch)
	}
	return "none read"
}

// MountsText is st's mounts as `rock-solid status mounts` prints them.
func (st *Status) MountsText() string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%s · %s\n", st.Cluster, st.At))
	if len(st.Mounts) == 0 {
		b.WriteString("no mounts\n")
	}
	for _, m := range st.Mounts {
		b.WriteString(fmt.Sprintf("%-12s %-10s %s", m.State, mountNode(m), mountName(m)))
		if m.Why != "" {
			b.WriteString(": " + m.Why)
		}
		if m.Locks != "" {
			b.WriteString("; locks " + m.Locks)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// ErrExplain is an explain of a kind or a name the status does not hold.
var ErrExplain = errors.New("ops: nothing to explain")

// Explain is `rock-solid explain <kind> <name>` of st: kind pg, pool, mount, node, disk, group or volume.
func (st *Status) Explain(kind, name string) (string, error) {
	var b strings.Builder
	at, _ := time.Parse("2006-01-02 15:04:05 UTC", st.At)
	ago := func(us int64) string { return Stamp(at.Add(-time.Duration(us) * time.Microsecond)) }
	if name == "" {
		return "", fmt.Errorf("%w: explain %s of an empty name", ErrExplain, kind)
	}
	switch kind {
	case "pg":
		pool, pg, ok := strings.Cut(name, ".")
		i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return strconv.Itoa(int(p.Pool)) == pool && strconv.Itoa(int(p.PG)) == pg })
		if !ok || i < 0 {
			return "", fmt.Errorf("%w: no PG %s in the cluster map", ErrExplain, name)
		}
		p := st.PGs[i]
		copies := fmt.Sprintf("%d of %d clean copies", p.Clean, p.Replicas)
		if !p.Known {
			copies = "copies unknown"
		}
		b.WriteString(fmt.Sprintf("PG %s  %s, %s\n", name, copies, StateName(p.Health)))
		from := map[string]string{"primary": "its primary's report", "unled": "its primary's node, which answered without leading it", "leader": "what its primary's last heartbeat told the leader", "": "neither its primary nor the leader was read"}[p.From]
		b.WriteString(fmt.Sprintf("from     %s\n", from))
		state := p.State
		if p.Recovering {
			state += ", recovery under way"
		}
		if p.Unfound > 0 {
			state += fmt.Sprintf(", %d unfound chunks", p.Unfound)
		}
		if p.Lacking > 0 {
			state += fmt.Sprintf(", %s to recover", count(int(p.Lacking), "chunk copy"))
		}
		b.WriteString(fmt.Sprintf("state    %s; min_live %d, %d members up\n", state, p.MinLive, p.Up))
		primary := slices.IndexFunc(p.Members, func(m PGMember) bool { return m.Mark == "up" })
		if primary >= 0 {
			m := p.Members[primary]
			b.WriteString(fmt.Sprintf("primary  acting: disk %d (%s), the first member up\n", m.Disk, NodeName(m.Node)))
		} else {
			b.WriteString("primary  none: no member is up\n")
		}
		b.WriteString(fmt.Sprintf("%-22s %-12s %-13s %s\n", "copy", "mark", "data", "recovery source"))
		for k, m := range p.Members {
			role, data := "copy", "clean"
			switch {
			case k == primary:
				role = "primary"
			case m.Leaving:
				role = "leaving"
			}
			switch {
			case !p.Known:
				data = "unknown"
			case m.Rebuilding:
				data = "rebuilding"
			case m.Unreported:
				data = "not reported"
			case m.Short:
				data = "lacks copies"
			case m.Mark != "up":
				data = "-"
			}
			b.WriteString(fmt.Sprintf("%-22s %-12s %-13s %s\n", fmt.Sprintf("disk %d (%s)", m.Disk, NodeName(m.Node)), m.Mark+", "+role, data, st.sourceText(&p, m)+m.readsText()))
		}
		if p.waits() {
			b.WriteString(st.peeringLine(&p))
		}
		b.WriteString(unfoundLines(&p))
		if p.Writes.InFlight > 0 {
			b.WriteString("writes   " + st.writesText(&p.Writes) + "\n")
		}
		if p.Health != Healthy && primary >= 0 {
			b.WriteString(st.peersLine(p.Members[primary].Node, p.Members))
		}
		var serves []string
		for _, m := range st.poolMounts(p.Pool) {
			serves = append(serves, fmt.Sprintf("%s on %s", mountName(m), mountNode(m)))
		}
		if len(serves) > 0 {
			b.WriteString(fmt.Sprintf("serves   pool %d's volumes, mounted as %s\n", p.Pool, strings.Join(serves, ", ")))
		}
		for _, it := range st.pgComing(&p) {
			b.WriteString(fmt.Sprintf("next     %s\n", it.Text))
		}
		b.WriteString(fmt.Sprintf("raw      interval %d\n", p.Interval))
	case "node":
		id := strings.TrimPrefix(name, "node-")
		i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return strconv.Itoa(int(n.Node)) == id || n.Addr == name })
		if i < 0 {
			return "", fmt.Errorf("%w: no node %s", ErrExplain, name)
		}
		n := st.Nodes[i]
		b.WriteString(fmt.Sprintf("%s  %s\n", n.name(), n.markText()))
		if n.Read {
			b.WriteString(fmt.Sprintf("report   read from %s, release %s, roles %s", n.Addr, n.release(), strings.Join(n.Roles, ", ")))
			if n.AnswerAgeUs > 0 {
				b.WriteString(fmt.Sprintf(", from an answer built %s before it was served", us(n.AnswerAgeUs).Round(time.Millisecond)))
			}
			b.WriteString("\n")
		} else {
			b.WriteString(fmt.Sprintf("report   %s\n", n.CantReach()))
		}
		if n.Error != "" && (n.Read || !strings.Contains(n.CantReach(), n.Error)) {
			b.WriteString(fmt.Sprintf("error    %s\n", n.Error))
		}
		if len(n.Unanswered) > 0 {
			b.WriteString(fmt.Sprintf("loops    %v did not answer in time: their parts are unanswered, not absent\n", n.Unanswered))
		}
		if n.ReportsTo != 0 {
			b.WriteString("reports  to the control-plane voter on " + NodeName(n.ReportsTo))
			switch m := n.Map; {
			case m.Memberships > 0:
				b.WriteString(fmt.Sprintf(", the last of %s %s ago", count(int(m.Memberships), "membership"), us(m.MembershipAgeUs).Round(time.Millisecond)))
			case m.MovesInUs > 0:
				b.WriteString(", no membership since it started")
			}
			if n.Map.MovesInUs > 0 {
				b.WriteString(fmt.Sprintf("; it moves to the next voter in %s if none comes", us(n.Map.MovesInUs).Round(time.Millisecond)))
			}
			b.WriteString("\n")
		}
		for _, it := range st.Now {
			if strings.HasPrefix(it.Rule, "voter_") && it.Explain == explainNode(n.Node) {
				b.WriteString("voter    " + it.Text + "\n")
			}
		}
		for _, d := range n.Devices {
			b.WriteString(fmt.Sprintf("device   %s %s", d.name(), d.State))
			if d.Disk != 0 {
				b.WriteString(fmt.Sprintf(", disk %d", d.Disk))
			}
			if d.StartUs != 0 {
				b.WriteString(fmt.Sprintf(" for %s, its I/O unanswered for %s", us(d.StartUs).Round(time.Second), us(d.StartIdleUs).Round(time.Second)))
			}
			if d.Error != "" {
				b.WriteString(": " + d.Error)
			}
			b.WriteString("\n")
		}
		if s := n.Session; s.ID != 0 {
			b.WriteString(fmt.Sprintf("session  %d, incarnation %d: lease %s left, last renewal answered %s ago\n", s.ID, s.Incarnation, us(s.LeaseLeftUs), us(s.RenewalAgeUs)))
			for _, it := range st.Coming {
				if it.Rule == "session_evicting" && it.Explain == explainNode(n.Node) {
					b.WriteString("evicted  " + it.Text + "\n")
				}
			}
			for _, g := range s.Grants {
				b.WriteString(fmt.Sprintf("grant    pool %d: %d blocks, %d buffered, %d flushed since the heartbeat its answer named; budget %d blocks flushed and buffered\n", g.Pool, g.Grant, g.Buffered, g.Flushed, g.Budget()))
			}
		}
		switch r := n.Recorder; {
		case !n.Read:
		case r.Dir == "":
			b.WriteString("recorder off\n")
		case r.Error != "":
			b.WriteString(fmt.Sprintf("recorder not writing to %s: %s, %d lines lost\n", r.Dir, r.Error, r.LinesLost))
		default:
			b.WriteString(fmt.Sprintf("recorder writing to %s\n", r.Dir))
		}
		for _, l := range n.Links {
			var text []string
			if l.LostHour > 0 {
				text = append(text, fmt.Sprintf("broke %d times in the last hour", l.LostHour))
			}
			if c := l.Held(); c != "" {
				text = append(text, c)
			}
			if c := l.Closed(); c != "" {
				text = append(text, c)
			}
			if l.NoBuffer > 0 {
				text = append(text, fmt.Sprintf("closed %d times for want of a buffer, the last %s ago", l.NoBuffer, us(l.NoBufferAgeUs)))
			}
			if l.OverLimit > 0 {
				text = append(text, l.OverLimitText())
			}
			if l.SendsLost > 0 {
				text = append(text, fmt.Sprintf("%d sends lost with no connection, the last %s ago: %s", l.SendsLost, us(l.SendLostAgeUs), l.SendLost))
			}
			b.WriteString(fmt.Sprintf("link     to %s: %s\n", NodeName(l.Node), strings.Join(text, ", ")))
		}
		for _, d := range n.Dropped {
			b.WriteString(fmt.Sprintf("dropped  loop %d: %d frames of kind %s that did not decode\n", d.Loop, d.Frames, d.Kind))
		}
		for _, l := range n.Loops {
			b.WriteString(fmt.Sprintf("loop %-4d %s\n", l.Loop, l.Text()))
		}
		for _, d := range st.Disks {
			if d.Node == n.Node {
				b.WriteString(fmt.Sprintf("%s%s\n", strings.TrimSpace(fmt.Sprintf("disk %-4d %s %s", d.Disk, d.Mark, d.Path)), d.marksText(ago)))
			}
		}
	case "disk":
		i := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return strconv.Itoa(int(d.Disk)) == name })
		if r := slices.IndexFunc(st.Retired, func(d RetiredDisk) bool { return strconv.Itoa(int(d.Disk)) == name }); i < 0 && r >= 0 {
			return st.Retired[r].text(), nil
		}
		if i < 0 {
			return "", fmt.Errorf("%w: no disk %s in the disk record", ErrExplain, name)
		}
		d := st.Disks[i]
		b.WriteString(fmt.Sprintf("%s\n", strings.TrimSpace(fmt.Sprintf("disk %d  %s, on %s %s", d.Disk, d.Mark, NodeName(d.Node), d.Path))))
		b.WriteString(strings.TrimSuffix(fmt.Sprintf("state    %s: %s", d.StateName, strings.Join(d.Concerns, "; ")), ": ") + "\n")
		if d.Mark == "down" {
			b.WriteString(fmt.Sprintf("down     since %s\n", ago(int64(d.DownAgeUs))))
			b.WriteString(d.rejoinText())
		}
		if d.NotHeard {
			b.WriteString(fmt.Sprintf("heard    not since this leader took over, %d marks within flap_window\n", d.Flaps))
		} else if d.HeardAgeUs != 0 || d.Mark == "up" {
			b.WriteString(fmt.Sprintf("heard    %s, %d marks within flap_window", ago(int64(d.HeardAgeUs)), d.Flaps))
			if d.StallAgeUs != 0 {
				b.WriteString(fmt.Sprintf("; last stalled %s, its oldest I/O %s old", ago(int64(d.StallAgeUs)), time.Duration(d.StallIOUs)*time.Microsecond))
			}
			b.WriteString("\n")
		}
		if d.Flicker.Count > 0 || d.Flicker.Out {
			b.WriteString("flicker  " + st.flickerText(&d) + "\n")
		}
		if d.Drain || d.ClassDrain != "" {
			b.WriteString(strings.TrimSuffix("drain    under way: "+d.ClassDrain, ": ") + "\n")
		}
		if d.Maintenance {
			b.WriteString(fmt.Sprintf("maint    until %s, or sooner: once the node is back, or by node maintenance -end\n", ago(-int64(d.MaintenanceLeftUs))))
		}
		if d.Hold {
			b.WriteString(fmt.Sprintf("hold     refills held until %s, or sooner: once the node is back, or by node hold -end\n", ago(-int64(d.HoldLeftUs))))
		}
		if d.Failing != "" {
			b.WriteString(fmt.Sprintf("failing  %s\n", d.Failing))
		}
		if d.Doubted {
			b.WriteString("silent   kept up though silent for node_down_after: the control plane's leader was cut off itself lately, so it cannot tell yet whether the disk's node died\n")
		}
		if d.SlowKept {
			b.WriteString("slow     kept up though slower than slow_disk_factor times its pool's median for slow_disk_window: marking it down would leave a PG below min_live, so writes wait on it\n")
		}
		if f := d.Floor; f.Held && (f.WindowBytes != 0 && f.LagBytes >= f.WindowBytes || f.CleanerShort) {
			what := "an unmapped write"
			if f.Gated {
				what = "an undecided gated write"
			}
			b.WriteString(fmt.Sprintf("floor    replay floor held by %s of PG %d.%d, durable %s ago,", what, f.Pool, f.PG, us(f.AgeUs)))
			b.WriteString(fmt.Sprintf(" %s of log past it against a %s replay window; %d segments and %d chunk slots wait on it",
				mib(f.LagBytes), mib(f.WindowBytes), f.Segments, f.Slots))
			if f.CleanerShort {
				b.WriteString(", and the cleaner is short of clean_free")
			}
			if f.Unreadable {
				b.WriteString("; its record failed to read when the store went to log it again, which it retries after half a window, then twice as long each time up to 8 windows; a PG that keeps the write has read repair fetch its blocks from another member")
			}
			if st.floorUnnamed(&d) {
				b.WriteString(fmt.Sprintf("; PG %d.%d no longer names this disk, so its store drops the write once the PG activates an interval without it", f.Pool, f.PG))
			}
			if d.Error != "" {
				b.WriteString("; its store has stopped, so nothing drops the write until it opens again")
			}
			b.WriteString("\n")
		} else if f.Slots > 0 {
			b.WriteString(f.slotsWait())
		}
		b.WriteString(d.Floor.lostText())
		b.WriteString(d.Admission.text())
		if s := d.Space; s.ReserveSegments != 0 {
			b.WriteString(fmt.Sprintf("log      %d segments free, reserve %d, %d lent; durable LSN %d, a restart loads the manifest at LSN %d, replay floor %d, newest replay point %d",
				s.FreeSegments, s.ReserveSegments, s.LentSegments, s.DurableLSN, s.NamedLSN, s.FloorLSN, s.NewestReplayLSN))
			if s.Naming != "" {
				b.WriteString(fmt.Sprintf("; naming the newest manifest (%s)", s.Naming))
			}
			if s.Queued > 0 {
				b.WriteString(fmt.Sprintf("; %d items queued on its lanes", s.Queued))
			}
			if s.Stalled {
				b.WriteString("; items wait for room")
				if s.StalledUs != 0 {
					b.WriteString(fmt.Sprintf(", nothing written for %s", us(s.StalledUs).Round(time.Second)))
				}
				if s.Persisting > 0 {
					b.WriteString(fmt.Sprintf(", while it persists %s, which peering waits on", count(int(s.Persisting), "missing list")))
				}
			}
			b.WriteString("\n")
		}
		if s := d.Space; s.ReserveSegments != 0 && (s.Full || d.Cause == "full" || d.storeFull()) {
			full := "full: a PG's decision has no room"
			switch {
			case !s.Full:
				full = "not full by its own facts"
			case s.DecisionRoom:
				full = "full: a recovery copy has no room"
			}
			lent := "free"
			if s.LentSegments > 0 {
				lent = "in use"
			}
			b.WriteString(fmt.Sprintf("store    %s: %d segments free against a reserve of %d, the reserve segment lent to decisions %s\n", full, s.FreeSegments, s.ReserveSegments, lent))
		}
		b.WriteString(d.LogFill.text(d, ago))
		if g := d.Segments; g.Used+g.Free > 0 {
			var tenths []string
			for i, n := range g.LiveTenths {
				if n > 0 {
					tenths = append(tenths, fmt.Sprintf("%d %d-%d%%", n, 10*i, 10*i+10))
				}
			}
			b.WriteString(fmt.Sprintf("segments %d free, %d used, %d quarantined, %d of chunk slots; used by live share: %s\n", g.Free, g.Used, g.Quarantined, g.Slot, cmp.Or(strings.Join(tenths, ", "), "none")))
			b.WriteString(g.streamsText())
		}
		b.WriteString(d.writesText())
		if h := d.Health; h.SMARTError == "" && h.SMARTAgeUs != 0 {
			b.WriteString(fmt.Sprintf("wear     %d%% of its rated endurance used, %s written in the last day\n", h.WearPercent, gibOrMib(h.WrittenDayBytes)))
		}
		if d.Error != "" && d.Health.IOErrors+d.Health.ChecksumErrors > 0 {
			b.WriteString(fmt.Sprintf("errors   %d I/O errors, %d checksum failures since it opened\n", d.Health.IOErrors, d.Health.ChecksumErrors))
		}
		if h := d.Health; h.Repaired > 0 {
			b.WriteString(fmt.Sprintf("repairs  %d bad blocks rewritten from another member's copy since it opened\n", h.Repaired))
		}
		switch h := d.Health; {
		case h.ScrubPasses > 0:
			b.WriteString(fmt.Sprintf("scrub    %d whole passes since it opened, the last ended at %s; %d blocks read in this pass\n", h.ScrubPasses, ago(int64(h.ScrubAgeUs)), h.ScrubBlocks))
		case h.ScrubBlocks > 0:
			b.WriteString(fmt.Sprintf("scrub    first pass since it opened: %d blocks read\n", h.ScrubBlocks))
		}
		switch {
		case d.Health.SMARTError != "" && d.Health.SMARTAgeUs != 0:
			b.WriteString(fmt.Sprintf("smart    last read failed: %s; counters read %s\n", d.Health.SMARTError, ago(int64(d.Health.SMARTAgeUs))))
		case d.Health.SMARTError != "":
			b.WriteString(fmt.Sprintf("smart    unread: %s\n", d.Health.SMARTError))
		}
		for _, it := range st.diskNow(&d) {
			b.WriteString(fmt.Sprintf("now      %s\n", it.Text))
		}
		for _, it := range st.Coming {
			if it.Explain == "rock-solid explain disk "+name {
				b.WriteString(fmt.Sprintf("next     %s\n", it.Text))
			}
		}
		b.WriteString(fmt.Sprintf("pgs      %s\n", cmp.Or(pgNames(st.pgsOf(d.Disk)), "none")))
		b.WriteString("if lost  " + st.ifLost(d.Disk) + "\n")
	case "pool":
		i := slices.IndexFunc(st.Pools, func(p PoolState) bool { return strconv.Itoa(int(p.Pool)) == name })
		if i < 0 {
			return "", fmt.Errorf("%w: no pool %s in the leader's facts", ErrExplain, name)
		}
		p := st.Pools[i]
		var conds []string
		for _, c := range []struct {
			on   bool
			name string
		}{{p.Full, "full"}, {p.WritesWait, "writes_wait"}, {p.NearFull, "near_full"}, {st.stuckNow(p.Pool), "stuck"}, {p.CannotReprotect, "cannot_reprotect"}, {p.Unbalanced, "unbalanced"}, {p.Stranded, "stranded"}} {
			if c.on {
				conds = append(conds, c.name)
			}
		}
		b.WriteString(fmt.Sprintf("pool %d  %s\n", p.Pool, cmp.Or(strings.Join(conds, ", "), "no condition")))
		b.WriteString(st.stuckLines(p.Pool))
		for _, s := range p.Stalls {
			b.WriteString(fmt.Sprintf("stalled  %s\n", s))
		}
		if len(p.Stalls) == 0 {
			b.WriteString("balance  every disk within its fill margin\n")
		}
		if len(p.Domains) > 0 {
			own := make([]string, len(p.Domains))
			for j, d := range p.Domains {
				own[j] = fmt.Sprintf("%d %s", d.Domain, mib(d.Data*core.BlockSize))
			}
			b.WriteString(fmt.Sprintf("held     %s, reprotectable %s; own data by failure domain: %s%s\n", mib(p.Held*core.BlockSize), mib(p.Reprotectable*core.BlockSize), strings.Join(own, ", "), p.reprotectHeld()))
		}
		switch {
		case p.Ready && p.Raw == 0:
			b.WriteString("figures  unknown: the leader runs a release that gives no raw size, so the grant cap, usable size and fit after losing the largest node are not known\n")
		case p.Ready:
			b.WriteString(fmt.Sprintf("grants   at most %s in all\n", mib(p.GrantLimit*core.BlockSize)))
		}
		if p.UnheardMounts > 0 {
			b.WriteString(fmt.Sprintf("unheard  %s held back for %s the control plane has not heard from yet", mib(p.Unheard*core.BlockSize), count(int(p.UnheardMounts), "mount")))
			if p.WritesWait {
				b.WriteString(": the pool has room, its writes wait for them")
			}
			b.WriteString("\n")
			for _, u := range p.UnheardFrom {
				renewed := "this leader has not renewed its session yet, as in the first seconds of its lead; if it stays so, its daemon is gone, and its session is fenced soon, or it cannot reach the leader"
				if u.RenewedAgeUs != 0 {
					renewed = "its session was renewed " + inHandFor(u.RenewedAgeUs) + " ago, with no word yet of what it may write"
				}
				b.WriteString(fmt.Sprintf("         %s: %s\n", st.unheardName(&u), renewed))
			}
			if n := int(p.UnheardMounts) - len(p.UnheardFrom); n > 0 && len(p.UnheardFrom) > 0 {
				b.WriteString(fmt.Sprintf("         and %d more\n", n))
			}
		}
		for _, d := range p.Disks {
			b.WriteString(fmt.Sprintf("disk %-4d", d.Disk))
			if j := slices.IndexFunc(st.Disks, func(s DiskStatus) bool { return s.Disk == d.Disk }); j >= 0 && st.Disks[j].Mark != "up" {
				b.WriteString(fmt.Sprintf("%s, outside the grant cap, %d members\n", st.Disks[j].Mark, d.Members))
				continue
			}
			b.WriteString(fmt.Sprintf("grant gap %s, log reserve %s, %d members", mib(d.Gap*core.BlockSize), mib(d.Reserve*core.BlockSize), d.Members))
			if d.Gap == 0 {
				b.WriteString(": the pool grants nothing while it stays 0")
			}
			b.WriteString("\n")
		}
	case "group":
		i := slices.IndexFunc(st.Groups, func(g GroupStatus) bool {
			return g.Control && name == "control-plane" || !g.Control && strconv.FormatUint(g.Group, 10) == name
		})
		if i < 0 {
			return "", fmt.Errorf("%w: no group %s", ErrExplain, name)
		}
		g := st.Groups[i]
		title := "metadata group " + name
		if g.Control {
			title = "control-plane group"
		}
		b.WriteString(fmt.Sprintf("%s  %s\n", title, strings.Join(slices.Compact([]string{g.Text, StateName(g.Health)}), ", ")))
		switch {
		case g.Spare:
			b.WriteString("spare    keeps a majority of its voters up if one more node holding one of them stops\n")
		case g.NoMajority:
			b.WriteString("spare    none: it has no majority of its voters up already\n")
		default:
			b.WriteString("spare    none: one more node holding a voter stopping leaves it without a majority\n")
		}
		for _, v := range g.Voters {
			b.WriteString("voter    " + NodeName(v.Node))
			if v.ID != 0 {
				b.WriteString(fmt.Sprintf(" replica %d", v.ID))
			}
			if v.Disk != 0 {
				b.WriteString(fmt.Sprintf(" on disk %d", v.Disk))
			}
			if v.ID != 0 && v.ID == g.Leader {
				b.WriteString(", leader")
			}
			if i := slices.IndexFunc(g.Replicas, func(r GroupReplica) bool { return r.ID == v.ID }); v.ID != 0 && i >= 0 {
				b.WriteString(", " + replicaRead(g.Replicas[i]))
			}
			b.WriteString("\n")
		}
		for _, r := range g.Replicas {
			if !slices.ContainsFunc(g.Voters, func(v Voter) bool { return v.ID == r.ID }) {
				b.WriteString(fmt.Sprintf("replica  %s replica %d, not in the plan", NodeName(r.Node), r.ID))
				if r.ID == g.Leader {
					b.WriteString(", leader")
				}
				b.WriteString(", " + replicaRead(r) + "\n")
			}
		}
		if g.Purge != "" {
			b.WriteString("purger   " + g.Purge + "\n")
		}
		for _, c := range g.VoterChanges {
			b.WriteString("voters   " + c.Text + "\n")
		}
		for _, c := range g.LeaderChanges {
			b.WriteString(fmt.Sprintf("leader   term %d: replica %d", c.Term, c.Leader))
			if i := slices.IndexFunc(g.Voters, func(v Voter) bool { return v.ID == c.Leader }); i >= 0 {
				b.WriteString(" on " + NodeName(g.Voters[i].Node))
			}
			b.WriteString(", at " + ago(int64(c.AgeUs)) + "\n")
		}
		for _, a := range g.AuditLog {
			b.WriteString(fmt.Sprintf("audit    %d at %s by %s: %s", a.Seq, Stamp(time.Unix(int64(a.At), 0)), cmp.Or(a.Operator, "an unnamed operator"), strings.TrimSpace(a.Command+" "+a.Args)))
			if a.Note != "" {
				b.WriteString("; " + a.Note)
			}
			b.WriteString("\n")
		}
	case "mount", "volume":
		if err := st.explainMounts(&b, kind, name, ago); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("%w: explain pg|pool|mount|node|disk|group|volume, not %q", ErrExplain, kind)
	}
	return b.String(), nil
}

// DeviceStatus is a device of a storage node: its path and stable identity, its disk once its store
// opened, its state (held by something else, for HeldUs, waiting, recovering, formatting, open or failed), why it failed or its store stopped, and
// once failed whether it ever held rock-solid data, as Disk's HeldData says.
type DeviceStatus struct {
	Path     string    `json:"path" name:"yes"`
	Device   uint64    `json:"device,string" name:"yes"`
	Disk     uint32    `json:"disk"`
	State    string    `json:"state" name:"no"`
	Error    string    `json:"error" name:"no"`
	HeldData string    `json:"held_data,omitempty" name:"no"`
	HeldUs   core.Tick `json:"held_us,omitempty"`
	// StartUs and StartIdleUs are Disk's.
	StartUs     core.Tick `json:"start_us,omitempty"`
	StartIdleUs core.Tick `json:"start_idle_us,omitempty"`
}

// name is the device's path, else its identity.
func (d *DeviceStatus) name() string {
	if d.Path != "" {
		return d.Path
	}
	return fmt.Sprintf("%#x", d.Device)
}

// readsText is the recovery reads the primary has out to m, "" for none.
func (m *PGMember) readsText() string {
	if m.Reads == 0 {
		return ""
	}
	return fmt.Sprintf("; %s out to it, the oldest %s old", count(int(m.Reads), "recovery read"), us(m.ReadAgeUs))
}

// sourceText is whether member m can be a recovery source of PG p, which recovery reads from an up
// member of the interval holding a chunk's kept version clean, or one down only because its log is
// full that held it clean at peering, and why.
func (st *Status) sourceText(p *PGStatus, m PGMember) string {
	var d DiskStatus
	if i := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == m.Disk }); i >= 0 {
		d = st.Disks[i]
	}
	failing := ""
	if d.Failing != "" {
		failing = "; its disk is failing (" + d.Failing + "), so a read there may fail and move to another source"
	}
	switch {
	case m.Mark == "down" && d.Cause == "full" && m.Gone:
		return "no: down only because its log is full, and it refused a recovery read at the current table, its disk formatted again, so recovery reads it no more this interval"
	case m.Mark == "down" && d.Cause == "full" && m.Unreached:
		return "not yet: down only because its log is full and not reached at peering, so a chunk only it holds clean is unfound until a recovery read of it there serves the kept version"
	case m.Mark == "down" && d.Cause == "full":
		return "for what it held clean at peering: down only because its log is full, which recovery still reads" + failing
	case m.Mark == "maintenance":
		return "no: in maintenance, it counts toward min_live but recovery does not read it"
	case m.Mark != "up":
		why := m.Mark
		if d.Cause != "" {
			why += ", " + d.Cause
		}
		return "no: " + why + "; recovery reads only up members and those down for a full log"
	case m.Rebuilding:
		return "no: its disk rebuilds its index and serves nothing until it finishes"
	case m.Unreported:
		return "no: its node answered without its disk, whose store is not running or whose loop did not answer"
	case !p.Known:
		return "unknown: no active primary's report says what it holds"
	case m.Short && m.Lacking > 0:
		return fmt.Sprintf("for what it holds: not of the %d chunk copies it lacks, which recovery writes to it", m.Lacking) + failing
	case m.Short:
		return "for what it holds: not of the copies it lacks, which recovery writes to it" + failing
	}
	return "yes: up, holds every kept version clean" + failing
}

// reprotectHeld notes that cannot_reprotect is held while PGs copy, at the value last evaluated while no PG copied.
func (p *PoolState) reprotectHeld() string {
	if p.ReprotectCopying == 0 {
		return ""
	}
	return fmt.Sprintf(" (cannot_reprotect held while %d PGs copy, last evaluated while no PG copied)", p.ReprotectCopying)
}

func mib(bytes uint64) string { return fmt.Sprintf("%.1f MiB", float64(bytes)/(1<<20)) }

// gibOrMib is bytes in GiB from 1 GiB up, else in MiB.
func gibOrMib(bytes uint64) string {
	if bytes >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(bytes)/(1<<30))
	}
	return mib(bytes)
}

// marksText is the disk's flap damping, maintenance mark and hold with their deadlines, as a disk line ends.
func (d *DiskStatus) marksText(ago func(int64) string) string {
	var s string
	if d.Damped {
		s += fmt.Sprintf(", flap damping holds it down after %d marks within flap_window", d.Flaps)
	}
	if d.Maintenance {
		s += ", maintenance until " + ago(-int64(d.MaintenanceLeftUs))
	}
	if d.Hold {
		s += ", hold until " + ago(-int64(d.HoldLeftUs))
	}
	return s
}

// storeFull reports a disk whose store stopped for want of a free segment.
func (d *DiskStatus) storeFull() bool { return d.Error == disklog.ErrNoSpace.Error() }

// rejoinText is the cause and rejoin lines of explain disk for a down disk: why the leader's
// detector holds it down, and what its return waits on. The wait is the longer of flap_window
// when flap damping holds it and slow_disk_window when it failed or was slow, counted from the
// first of the heartbeats that have been normal since; a silent or once-stalled disk waits for the next.
func (d *DiskStatus) rejoinText() string {
	var cause string
	switch d.Cause {
	case "silent":
		cause = "silent: no heartbeat for node_down_after, or no answer to a probe"
	case "full":
		cause = "its log is full: no room for a peering decision even in the reserve segment lent to decisions, or for a recovery copy it kept refusing; held down while its heartbeats say full"
	case "stalled":
		cause = "stalled once: its oldest I/O passed member_timeout, or a probe showed it so; a first stall within flap_window is not counted as failing"
	case "failed":
		cause = "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window"
		if d.storeFull() {
			cause = "its log is full: its store stopped with no free segment left and nothing its cleaner could free (see cleaner)"
		}
	default:
		return "cause    not known: no leader was read, or the one read does not hold the disk down itself (it runs an older release)\n"
	}
	if d.Damped {
		cause += fmt.Sprintf("; flap damping holds it down too, after %d marks within flap_window", d.Flaps)
	}
	if d.Flicker.Out {
		rejoin := "only while a PG it belongs to cannot serve without it: it is out of use for flickering"
		if d.Needed && !(d.Damped && d.Refilled) {
			rejoin = fmt.Sprintf("once its heartbeats have been normal for node_down_after (%s), though it is out of use for flickering: a PG it belongs to cannot serve without it", time.Duration(chunkstore.NodeDownAfter)*time.Microsecond)
		}
		return fmt.Sprintf("cause    %s\nrejoin   %s; take it back with rock-solid disk undrain %d\n", cause, rejoin, d.Disk)
	}
	if d.storeFull() {
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, "once a restart of its node opens its store with room and its heartbeats are normal; nothing frees its log while it is stopped: free space on it or add a disk to the pool")
	}
	if d.Cause == "full" {
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, "once its heartbeats stop saying full, as a failed disk; nothing frees its log for it: free space on it or add a disk to the pool, and do not declare it lost, as it still serves recovery reads")
	}
	wait, window := time.Duration(0), ""
	switch {
	case d.Damped:
		wait, window = time.Duration(chunkstore.FlapWindow)*time.Microsecond, "flap_window"
	case d.Cause != "silent" && d.Cause != "stalled":
		wait, window = time.Duration(chunkstore.SlowDiskWindow)*time.Microsecond, "slow_disk_window"
	}
	rejoin := "at its next normal heartbeat"
	if window != "" && d.Needed && !(d.Damped && d.Refilled) {
		if d.Normal {
			rejoin = "at the leader's next pass"
		}
		rejoin += ": a PG it belongs to cannot serve without it"
		if d.Damped {
			rejoin += ", and placement cannot refill its member there"
		}
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, rejoin)
	}
	switch normal := time.Duration(d.NormalAgeUs) * time.Microsecond; {
	case window == "" && d.Normal:
		rejoin = "at the leader's next pass: its heartbeats are normal"
	case window == "":
	case !d.Normal:
		rejoin = fmt.Sprintf("after %s (%s) of normal heartbeats, which have not started", window, wait)
	case normal >= wait:
		rejoin = fmt.Sprintf("at the leader's next pass: its heartbeats have been normal for %s, past %s (%s)", normal.Round(time.Second), window, wait)
	default:
		rejoin = fmt.Sprintf("after %s (%s) of normal heartbeats: normal for %s, so in %s", window, wait, normal.Round(time.Second), (wait - normal).Round(time.Second))
	}
	switch {
	case d.Damped && d.Refilled:
		rejoin += "; not lifted early though a PG it belongs to cannot serve without it: placement can refill its member there"
	case d.Damped:
		rejoin += "; sooner while a PG it belongs to cannot serve without it and placement cannot refill its member there"
	case window != "":
		rejoin += "; sooner while a PG it belongs to cannot serve without it"
	}
	return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, rejoin)
}

// replicaRead is what a metadata replica's node reported of it: its term, commit index, the leader
// it follows, which a leader's own line says, and the voters of the configuration it applied.
func replicaRead(r GroupReplica) string {
	if r.Term == 0 && r.Commit == 0 && r.NamingRetries > 0 {
		return fmt.Sprintf("not started: the round naming it on its disk failed for room %d times, written again until the disk has room", r.NamingRetries)
	}
	if r.Term == 0 && r.Commit == 0 {
		return "empty: term 0, nothing committed, no leader has reached it"
	}
	read := fmt.Sprintf("term %d, commit %d", r.Term, r.Commit)
	if r.Halted {
		read = "halted, " + read
	}
	switch r.Leader {
	case r.ID:
	case 0:
		read += ", no leader known"
	default:
		read += fmt.Sprintf(", follows replica %d", r.Leader)
	}
	if len(r.Voters) > 0 {
		read += fmt.Sprintf(", applied configuration's voters %v", r.Voters)
	}
	switch r.Progress {
	case "up to date":
		read += ", up to date"
	case "catching up":
		read += fmt.Sprintf(", catching up: %s behind the leader's commit", count(int(r.Behind), "entry"))
	case "cut off":
		read += fmt.Sprintf(", cut off: the leader does not hear it, %s behind its commit", count(int(r.Behind), "entry"))
	}
	return read
}

// SlowInHand is how long a mount's oldest request in hand runs before status names it: the
// longest a request waits through a leader's election and a session lease is well under it.
const SlowInHand = core.Tick(30_000_000)

// inHandFor writes an age in µs to a tenth of a second.
func inHandFor(us core.Tick) string {
	return (time.Duration(us) * time.Microsecond).Round(100 * time.Millisecond).String()
}
