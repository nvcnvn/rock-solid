package meta

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// adminWait is an operator's command the Control took: who sent it under which request, the
// command, and for a pool, the settings it waits to see committed.
type adminWait struct {
	starter
	a    Admin
	want chunkstore.Pool
	// top is the highest group ID the map held before an AdminRestore.
	top uint64
	// did is what an AdminUndrain does, for its answer and its audit entry.
	did string
}

// undrainDoes says what an AdminUndrain of disk id does, and whether it resets a flicker count above 0.
func (c *Control) undrainDoes(id uint32) (string, bool) {
	if id == 0 || int(id) > len(c.disks) || c.disks[id-1].Gone {
		return "", false
	}
	var did []string
	st := c.det.Flicker(id, c.now)
	if slices.Contains(c.drains, id) {
		did = append(did, "no longer draining")
	}
	switch {
	case st.Out:
		did = append(did, fmt.Sprintf("taken back into use, flicker count reset from %d to 0", st.Count))
	case st.Count > 0:
		did = append(did, fmt.Sprintf("flicker count reset from %d to 0", st.Count))
	case len(did) == 0:
		did = append(did, "nothing left to do: it is not draining, not out of use, and its flicker count is 0")
	}
	return fmt.Sprintf("disk %d: %s", id, strings.Join(did, "; ")), st.Count > 0
}

// ErrDrivesPending refuses a new pool with no pg_count while drives have yet to join: its count goes by the disks there are, and
// only ever doubles from there. ErrNodesUnheard refuses it while a node may still tell of such drives.
var (
	ErrDrivesPending = errors.New("meta: with drives yet to join the pool would get too few placement groups for good")
	ErrNodesUnheard  = errors.New("meta: the pool may get too few placement groups for good")
)

// maxNamed is how many nodes or held drives a refusal names of a kind; it counts the others.
const maxNamed = 8

// sized is ErrDrivesPending, saying of each node heard from which drives have yet to join, for a pool whose pg_count the disks
// known now would set. A drive the record holds a disk of is counted already. A node with a disk that this leader has not heard from
// may have new drives beside it, so it is waited for too, for NodeDownAfter from the lead, and one with no disk, which nothing names, while
// the leader is new to the nodes. What no wait can mend is refused for itself: an ID no pool may take, a setting spec may not have, and
// too few failure domains even with all that is waited for.
func (h *CtlHost) sized(id core.PoolID, spec chunkstore.PoolSpec) error {
	if _, ok := slices.BinarySearchFunc(h.ctl.pools, id, cmpPool); ok || spec.PGCount != nil {
		return nil
	}
	if id == 0 || chunkstore.Reserved(id) {
		return ErrReservedPool
	}
	p, err := chunkstore.NewPool(spec, 1)
	if err != nil {
		return err
	}
	disks := h.ctl.poolDisks(h.ctl.AppendDisks(h.disks[:0]))
	joins := func(node uint32, drives int) {
		for range min(drives, p.Replicas) {
			disks = append(disks, chunkstore.Disk{ID: math.MaxUint32 - uint32(len(disks)), Node: node, Class: p.DiskClass})
		}
	}
	var waits []string
	opened, formatting, reading, held := moreDrives{what: "just opened"}, moreDrives{what: "under format"}, moreDrives{what: "still being read"}, 0
	for _, n := range h.nodes {
		open := h.unrecorded(&n)
		joins(n.at.Node, int(open+n.formatting))
		waits = formatting.add(opened.add(waits, open, n.at.Node), n.formatting, n.at.Node)
		read := uint32(0)
		for _, d := range n.pending {
			if h.ctl.records(n.at.Node, d.Device) {
				continue
			}
			joins(n.at.Node, 1)
			if d.Held == "" {
				read++
			} else if held++; held <= maxNamed {
				waits = append(waits, fmt.Sprintf("node %d waits for %s", n.at.Node, d.Held))
			}
		}
		waits = reading.add(waits, read, n.at.Node)
	}
	waits = reading.rest(formatting.rest(opened.rest(waits)))
	if held > maxNamed {
		waits = append(waits, fmt.Sprintf("%s more held by something else", driveCount(uint32(held-maxNamed))))
	}
	refusal, again := ErrDrivesPending, "run the command again once they have joined, which rock-solid status shows, or give -pg-count"
	if held > 0 {
		again = "free a held drive that is its node's and take any other off the node's devices, then " + again
	}
	if waits == nil {
		refusal, again = ErrNodesUnheard, "run the command again, or give -pg-count"
	}
	if ns := h.unheard(); len(ns) > 0 {
		for _, n := range ns {
			joins(n, p.Replicas)
		}
		waits = append(waits, fmt.Sprintf("the leader waits up to %d s to hear from %s, which may have new drives", chunkstore.NodeDownAfter/1_000_000, nodeNames(ns)))
	}
	if l, err := p.CheckLayout(disks); err != nil {
		if l.Domains == 0 {
			return err
		}
		counting := ""
		if waits != nil {
			counting = ", counting the drives yet to join"
		}
		return fmt.Errorf("%w%s; start the missing nodes, then run the command again", err, counting)
	}
	if waits == nil {
		why, do := h.yetToSpeak()
		if why == "" {
			return nil
		}
		waits, again = append(waits, why), do+again
	}
	return fmt.Errorf("%w: %s; %s", refusal, strings.Join(waits, ", "), again)
}

// unrecorded counts the drives that n, heard from only before the lead, had opened by then and the record has no disk of: a format that
// ends while no voter leads is recorded once the node reports it to a leader, which may refuse the log.
func (h *CtlHost) unrecorded(n *heardNode) uint32 {
	drives := uint32(0)
	for _, l := range n.loops {
		if n.heard <= h.ledAt && !slices.ContainsFunc(h.ctl.rec.Disks(), func(d chunkstore.RecordedDisk) bool { return d.Log == l.log }) {
			drives++
		}
	}
	return drives
}

// moreDrives counts the nodes with drives of which what holds, and the drives of those past maxNamed.
type moreDrives struct {
	what   string
	nodes  int
	drives uint32
}

// add names node's drives in waits, or counts them once maxNamed nodes are named.
func (m *moreDrives) add(waits []string, drives, node uint32) []string {
	if drives == 0 {
		return waits
	}
	if m.nodes++; m.nodes > maxNamed {
		m.drives += drives
		return waits
	}
	return append(waits, fmt.Sprintf("%s of node %d %s", driveCount(drives), node, m.what))
}

func (m *moreDrives) rest(waits []string) []string {
	if m.nodes <= maxNamed {
		return waits
	}
	return append(waits, fmt.Sprintf("%s of %s %s", driveCount(m.drives), moreNodes(m.nodes-maxNamed), m.what))
}

// unheard is the nodes with a disk in the record that this leader has not heard from within NodeDownAfter, none once it has led for as
// long and was not cut off itself since, or heard its nodes for DoubtMost in all between its cuts.
func (h *CtlHost) unheard() []uint32 {
	if h.ctl.now-max(h.ledAt, h.cut.last.Boot) >= chunkstore.NodeDownAfter || h.wait.touched >= chunkstore.DoubtMost {
		return nil
	}
	var ns []uint32
	for _, d := range h.ctl.rec.Disks() {
		if !d.Gone && !slices.Contains(ns, d.Node) && !slices.ContainsFunc(h.nodes, func(n heardNode) bool { return n.at.Node == d.Node }) {
			ns = append(ns, d.Node)
		}
	}
	return ns
}

// nodeNames is "node 2, node 3 and node 4" of ns, the nodes past maxNamed counted.
func nodeNames(ns []uint32) string {
	var names []string
	for i, n := range ns {
		if i == maxNamed {
			names = append(names, moreNodes(len(ns)-maxNamed))
			break
		}
		names = append(names, fmt.Sprintf("node %d", n))
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func moreNodes(n int) string {
	if n == 1 {
		return "1 more node"
	}
	return fmt.Sprintf("%d more nodes", n)
}

// records reports whether the disk record holds a disk of node's device that is not gone.
func (c *Control) records(node uint32, device uint64) bool {
	return slices.ContainsFunc(c.rec.Disks(), func(d chunkstore.RecordedDisk) bool { return d.Node == node && d.Device == device && !d.Gone })
}

// noDisk adds to an ErrUnknownNode that the node has drives under format, if it does.
func (h *CtlHost) noDisk(err error, node uint32) error {
	i := slices.IndexFunc(h.nodes, func(n heardNode) bool { return n.at.Node == node && n.formatting > 0 })
	if i < 0 || !errors.Is(err, ErrUnknownNode) {
		return err
	}
	return fmt.Errorf("%w yet: it has %s under format and holds no data", err, driveCount(h.nodes[i].formatting))
}

func driveCount(n uint32) string {
	if n == 1 {
		return "1 drive"
	}
	return fmt.Sprintf("%d drives", n)
}

// admin hands the Control an operator's command while the leader holds its lease, once per request
// the command line still waits on. A refusal is answered at once, as a read is, the membership
// as a node's report gets it; a command taken is answered once nothing of it is staged, by settle.
func (h *CtlHost) admin(ctx *core.Context, ev *core.Event, request uint64, out *CtlHostOutput) {
	w := adminWait{starter: starter{at: ev.Peer, request: request}}
	if !h.leased(ctx) || slices.ContainsFunc(h.admins, func(o adminWait) bool { return o.starter == w.starter }) {
		return
	}
	c := h.ctl
	var err error
	switch w.a, err = DecodeAdmin(ctx.Pool, &ev.Msg); {
	case err != nil:
		err = fmt.Errorf("the control-plane leader is of release %d and does not know this command or one of its arguments: a later release sent it; run it with the leader's own rock-solid, or upgrade the leader first", h.release)
	case w.a.Op == AdminFailed:
		h.answerAdmin(ctx, &w, &AdminAnswer{Failed: c.FailedDevices()}, out)
		return
	case w.a.Op == AdminMembership:
		h.sendDisks(ctx, ev.Peer, out)
		return
	case w.a.Op == AdminExported:
		if err = c.Exported(w.a.Export); err == nil {
			h.admins = append(h.admins, w)
			return
		}
	case w.a.Op == AdminPool:
		h.forgetSilent(ctx)
		h.hearing(ctx)
		c.begin(ctx.Now)
		if err = h.sized(w.a.Pool, w.a.Spec); err == nil {
			err = c.SetPool(w.a.Pool, w.a.Spec, c.poolDisks(c.AppendDisks(h.disks[:0])))
		}
		if err == nil {
			w.want = c.nextPool(w.a.Pool)
		}
		err = wrap(err, "pool %d", w.a.Pool)
	case w.a.Op == AdminFinalize && w.a.Level > c.format:
		err = c.Finalize(w.a.Level, h.release)
	case w.a.Op == AdminFinalize:
	case w.a.Op == AdminReplaceVoter:
		c.begin(ctx.Now)
		err = h.replaceVoter(w.a.Node, w.a.Voter, w.a.Addr)
	case w.a.Op == AdminVoterAddr:
		err = c.setVoterAddr(h.group, w.a.Node, w.a.Addr)
	case w.a.Op == AdminLost:
		err = wrap(c.Lost(ctx.Now, w.a.Disk), "disk %d", w.a.Disk)
	case w.a.Op == AdminDrain:
		c.begin(ctx.Now)
		if err = c.Drainable(w.a.Disk, c.AppendDisks(h.disks[:0])); err == nil {
			err = c.Drain(w.a.Disk, true)
		}
		err = wrap(err, "disk %d", w.a.Disk)
	case w.a.Op == AdminUndrain:
		c.begin(ctx.Now)
		w.did, w.a.reset = c.undrainDoes(w.a.Disk)
		if w.a.DryRun && w.did != "" {
			h.answerAdmin(ctx, &w, &AdminAnswer{Did: w.did}, out)
			return
		}
		err = wrap(c.Drain(w.a.Disk, false), "disk %d", w.a.Disk)
	case w.a.Op == AdminPG:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		an := AdminAnswer{Refused: wrap(ErrUnknownPG, "PG %s", pgName(pg)).Error()}
		if e := c.table.Entry(pg); e != nil {
			an = AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: e.Interval}}
			if l := c.watch.Lead(&c.table, pg); l != nil && l.Interval == e.Interval {
				an.Unfound, an.GiveUp.Hear = l.Unfound, l.Lost
				if i := slices.IndexFunc(e.Members, func(m chunkstore.Member) bool { return m.Mark == chunkstore.MarkUp }); l.Unfound > 0 && i >= 0 {
					an.GiveUp.Hear = []uint32{e.Members[i].Disk}
				}
			}
		}
		h.answerAdmin(ctx, &w, &an, out)
		return
	case w.a.Op == AdminGiveUp:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		err = wrap(c.GiveUp(ctx.Now, pg, w.a.Interval), "PG %s", pgName(pg))
	case w.a.Op == AdminRestore:
		c.begin(ctx.Now)
		w.top, err = c.RestoreGroups(w.a.Above)
	case w.a.Op == AdminEdit:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		err = wrap(c.Edit(chunkstore.Edit{PG: pg, Disks: w.a.Disks, Pinned: w.a.Pin}), "PG %s", pgName(pg))
	case nodeAction(w.a.Op) && w.a.DryRun:
		an := AdminAnswer{Preview: new(chunkstore.Delta)}
		if *an.Preview, err = c.Preview(ctx.Now, &w.a, c.AppendDisks(h.disks[:0])); err != nil {
			an = AdminAnswer{Refused: wrap(h.noDisk(err, w.a.Node), "node %d", w.a.Node).Error()}
		}
		h.answerAdmin(ctx, &w, &an, out)
		return
	case nodeAction(w.a.Op):
		note := ""
		if w.a.Op == AdminMaintenance && w.a.Force && !w.a.End {
			if pgs := c.lastCopies(w.a.Node); len(pgs) > 0 {
				note = fmt.Sprintf("forced past: %v: %d PGs, PG %s first", ErrLastCleanCopy, len(pgs), pgName(pgs[0]))
			}
		}
		if err = wrap(h.noDisk(c.act(ctx.Now, &w.a, c.AppendDisks(h.disks[:0])), w.a.Node), "node %d", w.a.Node); err == nil {
			w.a.reset = w.a.Op == AdminMaintenance && c.diskless(w.a.Node)
			c.Audit(&w.a, w.want, note)
		}
	default:
		err = wrap(c.Remove(ctx.Now, w.a.Disk), "disk %d", w.a.Disk)
	}
	if err != nil {
		h.answerAdmin(ctx, &w, &AdminAnswer{Refused: err.Error()}, out)
		return
	}
	if !nodeAction(w.a.Op) {
		c.Audit(&w.a, w.want, w.did)
	}
	h.admins = append(h.admins, w)
}

// settle answers each operator's command the Control no longer stages: one that took effect, a
// pool committed with its settings, a disk gone or its drain committed as asked, a PG pinned as asked, with no leaving
// member and the members the edit named in its order, with no refusal; one the Control dropped, as a change the committed state refused after a
// reload, with that.
func (h *CtlHost) settle(ctx *core.Context, out *CtlHostOutput) {
	c := h.ctl
	h.admins = slices.DeleteFunc(h.admins, func(w adminWait) bool {
		var refused string
		var gave chunkstore.GiveUp
		if nodeAction(w.a.Op) {
			switch done, waits := c.nodeSettled(&w.a); {
			case waits:
				return false
			case !done:
				refused = fmt.Sprintf("node %d: the committed state refused it before it committed", w.a.Node)
			}
		} else if w.a.Op == AdminGiveUp {
			x := chunkstore.PGInterval{PG: core.PGID{Pool: w.a.Pool, Index: w.a.PG}, Interval: w.a.Interval}
			if slices.Contains(c.giveUps, x) {
				return false
			}
			if gave, _ = c.GivenUp(x); gave.Interval == 0 {
				refused = fmt.Sprintf("PG %s: the committed state refused the give-up of interval %d before it committed", pgName(x.PG), x.Interval)
			}
		} else if w.a.Op == AdminPool {
			if slices.ContainsFunc(c.staged, func(s PoolRecord) bool { return s.ID == w.a.Pool }) {
				return false
			}
			if i, ok := slices.BinarySearchFunc(c.pools, w.a.Pool, cmpPool); !ok || c.pools[i].Pool != w.want {
				refused = fmt.Sprintf("pool %d: the change was dropped before it committed", w.a.Pool)
			}
		} else if w.a.Op == AdminEdit {
			pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
			if slices.ContainsFunc(c.edits, func(ed chunkstore.Edit) bool {
				return ed.PG == pg && ed.Pinned == w.a.Pin && slices.Equal(ed.Disks, w.a.Disks)
			}) {
				return false
			}
			e := c.table.Entry(pg)
			if ms, err := editMembers(e); err != nil || e.Pinned != w.a.Pin || len(w.a.Disks) > 0 && !slices.Equal(ms, w.a.Disks) {
				refused = fmt.Sprintf("PG %s: the placement rules ignored the edit or another overtook it before it committed", pgName(pg))
			}
		} else if w.a.Op == AdminFinalize {
			if c.stagedFormat != 0 {
				return false
			}
			if c.format < w.a.Level {
				refused = fmt.Sprintf("format level %d: the committed state refused it before it committed", w.a.Level)
			}
		} else if w.a.Op == AdminReplaceVoter {
			switch done, waits := c.replaced(h.group, w.a.Node, w.a.Voter); {
			case waits:
				return false
			case !done:
				refused = fmt.Sprintf("node %d: the replacement was dropped before it committed", w.a.Node)
			}
		} else if w.a.Op == AdminVoterAddr {
			if c.stagedAddr != nil {
				return false
			}
			if a, ok := c.voterAddr(w.a.Node); !ok || a != w.a.Addr {
				refused = fmt.Sprintf("node %d: the address change was dropped before it committed", w.a.Node)
			}
		} else if w.a.Op == AdminExported {
			if c.stagedExport != nil {
				return false
			}
		} else if w.a.Op == AdminRestore {
			if c.stagedMap != nil {
				return false
			}
			if !c.restored(w.top) {
				refused = "the new shard map was dropped before it committed"
			}
		} else if on := w.a.Op == AdminDrain; on || w.a.Op == AdminUndrain {
			switch d := c.disks[w.a.Disk-1]; {
			case d.Gone:
				refused = fmt.Sprintf("disk %d: declared lost or removed before the drain change committed", w.a.Disk)
			case !on && slices.Contains(c.resets, w.a.Disk):
				return false
			case d.Out && !on:
				refused = fmt.Sprintf("disk %d: it reached its flicker limit again before this committed, and is out of use", w.a.Disk)
			case d.Drain == on:
			case slices.Contains(c.drains, w.a.Disk) == on:
				return false
			default:
				refused = fmt.Sprintf("disk %d: another command changed its drain before this one committed", w.a.Disk)
			}
		} else {
			if slices.Contains(c.exits, diskExit{w.a.Disk, w.a.Op == AdminRemove}) {
				return false
			}
			if !c.disks[w.a.Disk-1].Gone {
				refused = fmt.Sprintf("disk %d: the committed state refused it before it committed", w.a.Disk)
			}
		}
		if refused != "" {
			w.did = ""
			c.unaudit(&w.a)
		}
		h.answerAdmin(ctx, &w, &AdminAnswer{Refused: refused, GiveUp: gave, Did: w.did}, out)
		return true
	})
}

func (h *CtlHost) answerAdmin(ctx *core.Context, w *adminWait, an *AdminAnswer, out *CtlHostOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: w.at, Reply: true}
	if EncodeAdminAnswer(ctx.Pool, h.group, w.request, an, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}
