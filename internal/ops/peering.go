package ops

import (
	"fmt"
	"slices"
	"strings"
)

// unfoundLines names the chunks PG p's primary's last decision left unfound, with the version it kept, and how to
// give them up. A disk that is up may hold one all the same: past a lost record it cannot prove its copy, and after a give-up
// it may hold another copy than the one chosen.
func unfoundLines(p *PGStatus) string {
	if len(p.UnfoundKept) == 0 {
		return ""
	}
	last := ""
	if p.State == "peering" {
		last = " as its last decision left them, before this peering"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("unfound  %s no disk up can prove whole at the version kept%s; bring back a disk that is off and may hold it, or if none is coming back, give it up, again if you did before: rock-solid pg give-up %d %d\n", count(len(p.UnfoundKept), "chunk"), last, p.Pool, p.PG))
	for _, c := range p.UnfoundKept {
		b.WriteString(fmt.Sprintf("         volume %d inode %d index %d, kept version %d.%d\n", c.Chunk.Volume, c.Chunk.Inode, c.Chunk.Index, c.Kept>>32, uint32(c.Kept)))
	}
	return b.String()
}

// peeringLine is what PG p's peering primary waits on.
func (st *Status) peeringLine(p *PGStatus) string {
	if len(p.PeerWaits) == 0 && len(p.PeerLost) > 0 {
		return "peering  " + st.lostNext(p) + "\n"
	}
	if len(p.PeerWaits) == 0 && p.PeerAsked == 0 {
		if p.Up < p.MinLive {
			return fmt.Sprintf("peering  not started: %d of its members up, and the pool's min_live is %d\n", p.Up, p.MinLive)
		}
		return "peering  no member asked yet\n"
	}
	if len(p.PeerWaits) == 0 && p.PeerPersist {
		return "peering  every member persisted its missing list; the primary serves once the leader's table records the interval active" + st.unrecordable() + "\n"
	}
	if len(p.PeerWaits) == 0 {
		return "peering  every member asked has answered; activation waits on the primary itself\n"
	}
	step := "to answer"
	if p.PeerPersist {
		step = "to persist its missing list"
	}
	next := ""
	switch {
	case p.PeerPersist:
	case p.PeerGivenUp:
		next = "; " + p.givenUpNext()
	case len(p.PeerHeld) > 0:
		next = "; " + st.heldNext(p)
	case len(p.PeerLost) > 0:
		next = "; " + st.lostNext(p)
	}
	return fmt.Sprintf("peering  waits on %s %s (asked %d times)%s\n", st.waitedText(p), step, p.PeerAsked, next)
}

// unrecordable says that this read found no control-plane leader, which alone records an interval, "" when it found one.
func (st *Status) unrecordable() string {
	if i := slices.IndexFunc(st.Groups, func(g GroupStatus) bool { return g.Control && g.Leader == 0 }); i >= 0 {
		return ", and this read found no control-plane leader to record it: " + st.Groups[i].Text
	}
	return ""
}

// waits reports whether p's primary was read and is not active yet, whatever the leader calls p.
func (p *PGStatus) waits() bool { return p.From == "primary" && !p.Known }

// givenUpNext is why PG p, given up, still waits, and what an operator does about it.
func (p *PGStatus) givenUpNext() string {
	return fmt.Sprintf("it was given up, and each disk left may hold the only copy of a write: bring back each of these, or if one is lost for good run rock-solid disk lost with its number, then rock-solid pg give-up %d %d again", p.Pool, p.PG)
}

// heldNext is why PG p's peering waits for a disk after a metadata restore, and what an operator does about it.
func (st *Status) heldNext(p *PGStatus) string {
	return fmt.Sprintf("a storage machine was paused through the metadata restore, not stopped, and may have logged a purge of data the restore brought back; only %s can say whether it was carried out: bring it back, and the data stays if it was not. If the disk is lost for good run rock-solid disk lost with its number, then rock-solid pg give-up %d %d, which may free that data", st.disksText(p.PeerHeld), p.Pool, p.PG)
}

// heldWait says what the first PG among pgs that waits so needs, "" when none does.
func (st *Status) heldWait(pgs []string) string {
	for i := range st.PGs {
		if p := &st.PGs[i]; p.waits() && !p.PeerPersist && !p.PeerGivenUp && len(p.PeerHeld) > 0 && slices.Contains(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG)) {
			return fmt.Sprintf("; PG %d.%d: %s", p.Pool, p.PG, st.heldNext(p))
		}
	}
	return ""
}

// lostNext is why PG p's peering waits though disks answered it, those past a lost record, and what an operator does about
// it: the leader refuses a give-up while a member that is not up may still return.
func (st *Status) lostNext(p *PGStatus) string {
	why := fmt.Sprintf("%s passed a log record that could not be read, or lacks a decision the table shows it made, so none of them can say what the PG keeps", st.disksText(p.PeerLost))
	give := fmt.Sprintf("rock-solid pg give-up %d %d", p.Pool, p.PG)
	switch off := st.mayReturn(p); {
	case len(off) > 0:
		return why + fmt.Sprintf(": first bring back %s, or if one is off for good run rock-solid disk lost with its number; if the PG still waits then, %s goes on with what the disks left hold, taken at their word", st.disksText(off), give)
	case len(p.PeerWaits) > 0:
		return why + ": bring back the disks it waits on, or if they are lost for good run rock-solid disk lost with each one's number, then " + give
	}
	return why + fmt.Sprintf(", and no other disk is left that can: %s goes on with what they hold, taken at their word", give)
}

// mayReturn is PG p's members that are down or in maintenance and not declared lost, and the disks its peering waits on
// beside them, none when every member is up.
func (st *Status) mayReturn(p *PGStatus) (off []uint32) {
	for _, m := range p.Members {
		if m.Mark != "up" && slices.ContainsFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == m.Disk }) {
			off = append(off, m.Disk)
		}
	}
	for _, d := range p.PeerWaits {
		if len(off) > 0 && !slices.Contains(off, d) {
			off = append(off, d)
		}
	}
	return off
}

// lostWait says what the first PG among pgs whose peering only disks past a lost record answered needs, "" when none does.
func (st *Status) lostWait(pgs []string) string {
	for i := range st.PGs {
		if p := &st.PGs[i]; p.waits() && !p.PeerPersist && len(p.PeerLost) > 0 && len(p.PeerWaits) == 0 && slices.Contains(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG)) {
			return fmt.Sprintf("; PG %d.%d: %s", p.Pool, p.PG, st.lostNext(p))
		}
	}
	return ""
}

// lostPGsText is what the PGs that a disk past a lost record cannot speak for wait on: another member, or, where only disks
// past one answered and none is left to wait for, an operator.
func (st *Status) lostPGsText(pgs []PGName) string {
	var stuck []string
	for _, pg := range pgs {
		if name := fmt.Sprintf("%d.%d", pg.Pool, pg.PG); st.lostWait([]string{name}) != "" {
			stuck = append(stuck, name)
		}
	}
	var says []string
	if n := len(pgs) - len(stuck); n > 0 {
		says = append(says, "waiting for another member to say what they keep: "+count(n, "PG"))
	}
	if len(stuck) > 0 {
		says = append(says, fmt.Sprintf("no disk left can say what these PGs keep: %s", strings.Join(stuck, ", ")))
	}
	return strings.Join(says, "; ")
}

// givenUpWait names the disks the first PG among pgs that was given up still waits to hear from, "" when none does.
func (st *Status) givenUpWait(pgs []string) string {
	for i := range st.PGs {
		if p := &st.PGs[i]; p.waits() && p.PeerGivenUp && !p.PeerPersist && len(p.PeerWaits) > 0 && slices.Contains(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG)) {
			return fmt.Sprintf("; PG %d.%d waits on %s: %s", p.Pool, p.PG, st.waitedText(p), p.givenUpNext())
		}
	}
	return ""
}

// waitedText names the disks PG p's peering primary waits on.
func (st *Status) waitedText(p *PGStatus) string { return st.disksText(p.PeerWaits) }

// disksText names disks that a peering primary asked.
func (st *Status) disksText(disks []uint32) string {
	var on []string
	for _, w := range st.peeringDisks(disks) {
		node, full := "node unknown", ""
		if w.Node != 0 {
			node = NodeName(w.Node)
		}
		if w.LogFull {
			full = logFullText(w.Persisting)
		}
		on = append(on, fmt.Sprintf("%s (disk %d%s)", node, w.Disk, full))
	}
	return strings.Join(on, ", ")
}

// WaitedDisk is a disk a PG's peering waits on: its node, 0 when no disk read names it, and
// whether its log is full while it persists missing lists, so it answers no peering request.
type WaitedDisk struct {
	Disk       uint32 `json:"disk"`
	Node       uint32 `json:"node"`
	LogFull    bool   `json:"log_full"`
	Persisting uint32 `json:"persisting_missing_lists"`
}

// peeringDisks is where disks that a peering primary asked are.
func (st *Status) peeringDisks(disks []uint32) []WaitedDisk {
	var out []WaitedDisk
	for _, d := range disks {
		w := WaitedDisk{Disk: d}
		if i := slices.IndexFunc(st.Disks, func(x DiskStatus) bool { return x.Disk == d }); i >= 0 {
			w.Node = st.Disks[i].Node
			if k := &st.Disks[i]; k.persistStuck() {
				w.LogFull, w.Persisting = true, k.Space.Persisting
			}
		}
		out = append(out, w)
	}
	return out
}

// persistStuck reports a disk persisting missing lists while items wait for room in its log: until
// they are durable it answers no peering request, so it holds up the peering of every PG it is a
// member of, in either step.
func (d *DiskStatus) persistStuck() bool { return d.Space.Stalled && d.Space.Persisting > 0 }

// logFullText is how a peering wait names a disk persistStuck holds with persisting missing lists.
func logFullText(persisting uint32) string {
	return fmt.Sprintf(", whose log is full with %s to persist", count(int(persisting), "missing list"))
}

// logFull names the first disk a PG among pgs peers with whose log has no room for the missing
// list it persists, "" when none does.
func (st *Status) logFull(pgs []string) string {
	for _, p := range st.PGs {
		if !slices.Contains(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG)) {
			continue
		}
		for _, w := range p.PeerWaits {
			if i := slices.IndexFunc(st.Disks, func(x DiskStatus) bool { return x.Disk == w }); i >= 0 && st.Disks[i].persistStuck() {
				d := st.Disks[i]
				return fmt.Sprintf("; peering waits on disk %d (%s)%s", d.Disk, NodeName(d.Node), logFullText(d.Space.Persisting))
			}
		}
	}
	return ""
}

// noAddressFor is the nodes of members that node, which holds a PG's primary copy, has no address
// for, so it cannot reach their copies; none when it has them all or was not read.
func (st *Status) noAddressFor(node uint32, members []PGMember) []uint32 {
	i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == node })
	if i < 0 || !st.Nodes[i].Read {
		return nil
	}
	var missing []uint32
	for _, m := range members {
		if m.Node != node && m.Node != 0 && !slices.Contains(st.Nodes[i].Hosts, m.Node) && !slices.Contains(missing, m.Node) {
			missing = append(missing, m.Node)
		}
	}
	return missing
}

// peersLine says which nodes noAddressFor names, "" for none.
func (st *Status) peersLine(node uint32, members []PGMember) string {
	var names []string
	for _, n := range st.noAddressFor(node, members) {
		names = append(names, NodeName(n))
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("peers    %s, which holds the primary's copy, has no address for %s, from the control plane or its -peers, so it cannot reach their copies\n", NodeName(node), strings.Join(names, ", "))
}
