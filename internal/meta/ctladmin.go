package meta

import (
	"fmt"
	"slices"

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
		c.begin(ctx.Now)
		if err = c.SetPool(w.a.Pool, w.a.Spec, c.poolDisks(c.AppendDisks(h.disks[:0]))); err == nil {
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
		err = wrap(c.Drain(w.a.Disk, false), "disk %d", w.a.Disk)
	case w.a.Op == AdminPG:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		an := AdminAnswer{Refused: wrap(ErrUnknownPG, "PG %s", pgName(pg)).Error()}
		if e := c.table.Entry(pg); e != nil {
			an = AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: e.Interval}}
			if l := c.watch.Lead(&c.table, pg); l != nil && l.Interval == e.Interval {
				an.Unfound = l.Unfound
			}
		}
		h.answerAdmin(ctx, &w, &an, out)
		return
	case w.a.Op == AdminGiveUp:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		err = wrap(c.GiveUp(ctx.Now, pg, w.a.Interval), "PG %s", pgName(pg))
	case w.a.Op == AdminRestore:
		c.begin(ctx.Now)
		w.top, err = c.RestoreGroups()
	case w.a.Op == AdminEdit:
		pg := core.PGID{Pool: w.a.Pool, Index: w.a.PG}
		err = wrap(c.Edit(chunkstore.Edit{PG: pg, Disks: w.a.Disks, Pinned: w.a.Pin}), "PG %s", pgName(pg))
	case nodeAction(w.a.Op) && w.a.DryRun:
		an := AdminAnswer{Preview: new(chunkstore.Delta)}
		if *an.Preview, err = c.Preview(ctx.Now, &w.a, c.AppendDisks(h.disks[:0])); err != nil {
			an = AdminAnswer{Refused: wrap(err, "node %d", w.a.Node).Error()}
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
		if err = wrap(c.act(ctx.Now, &w.a, c.AppendDisks(h.disks[:0])), "node %d", w.a.Node); err == nil {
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
		c.Audit(&w.a, w.want, "")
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
			case d.Drain == on && (on || !d.Out):
			case slices.Contains(c.drains, w.a.Disk) == on && (on || c.det != nil && !c.det.Flicker(w.a.Disk, c.now).Out):
				return false
			case d.Out && !on:
				refused = fmt.Sprintf("disk %d: still out of use for its flickers: the leader read its state again, or the disk reached its limit again, before this committed; run the command again", w.a.Disk)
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
			c.unaudit(&w.a)
		}
		h.answerAdmin(ctx, &w, &AdminAnswer{Refused: refused, GiveUp: gave}, out)
		return true
	})
}

func (h *CtlHost) answerAdmin(ctx *core.Context, w *adminWait, an *AdminAnswer, out *CtlHostOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: w.at, Reply: true}
	if EncodeAdminAnswer(ctx.Pool, h.group, w.request, an, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}
