package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A chunk of a deleted volume answers its punch unfound, or its primary has no room for one. The disk frees the volume's
// other chunks, names that one and why in its facts, tries it again after a rest and not at once, and does not report the
// volume swept. Once the punch is taken the chunk goes, and the volume with it.
func TestAnUnfoundChunkIsAllASweepLeaves(t *testing.T) {
	t.Parallel()
	refusedSweep(t, chunkstore.StatusUnfound)
}

func TestARefusedChunkIsAllASweepLeaves(t *testing.T) {
	t.Parallel()
	refusedSweep(t, chunkstore.StatusNoSpace)
}

func refusedSweep(t *testing.T, status chunkstore.Status) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	c := r.vs[r.nodesRun.leader()].h.Control()
	stuck := r.chunks()[0]
	pgs := c.Table().Pools[0].PGs
	pg := pgs[core.PGIndexOf(stuck.Hash(), uint32(len(pgs)))]
	if len(pg.Members) != 2 {
		t.Fatalf("the chunk's placement group has members %+v", pg.Members)
	}
	var primary, sweeper *devMachine
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			switch dm.dl.D.Replica().Disk() {
			case pg.Members[0].Disk:
				primary = dm
			case pg.Members[1].Disk:
				sweeper = dm
			}
		}
	}
	// The primary orders the volume's punches but sweeps none itself, as its own would never cross the network.
	var waits []Hand
	r.take = func(dm *devMachine, o *Output) {
		if dm != primary {
			return
		}
		o.Hands = slices.DeleteFunc(o.Hands, func(h Hand) bool {
			acked := h.Device == dm.dl.Cfg.Device && slices.ContainsFunc(h.Table.Deleting, func(x chunkstore.DeletingVolume) bool { return x.Acked })
			if acked {
				waits = []Hand{h}
			}
			return acked
		})
	}
	refuses, tries := true, 0
	var asks []chunkstore.Update
	r.hold = func(dm *devMachine, a *core.Action) bool {
		var u chunkstore.Update
		if k, err := chunkstore.Peek(a.Msg.Inline()); !refuses || dm != sweeper || err != nil || k != chunkstore.KindPunch || chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) != nil || u.Chunk != stuck {
			return false
		}
		asks = append(asks, u)
		return true
	}
	to := core.NodeID{Node: sweeper.sr.id, Loop: sweeper.dl.Cfg.Loop}
	from := core.NodeID{Node: primary.sr.id, Loop: primary.dl.Cfg.Loop}
	answer := func() {
		for _, u := range asks {
			tries++
			r.s.Node(from.Node).Call(from, func(_ *core.Context, acts []core.Action) []core.Action {
				a := core.Action{Kind: core.ActNetSend, Peer: to}
				a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Status: status})))
				return append(acts, a)
			})
		}
		asks = asks[:0]
	}
	if err := r.deleteVolume(); err != nil {
		t.Fatal(err)
	}
	only := func() bool { return slices.Equal(r.kept(), []core.ChunkID{stuck}) }
	if !r.until(purgeWithin, func() bool { answer(); return tries > 0 && only() }) {
		t.Fatalf("at %d, %d tries of the refused chunk, the chunks held are %v", r.s.Time(), tries, r.kept())
	}
	// The facts count on the node's own clock, which may run slower than the run's.
	clock := func() core.Tick { return r.s.Node(sweeper.sr.id).Context().Now }
	before, began := tries, clock()
	r.until(3*chunkstore.SweepRetry, func() bool { answer(); return false })
	if n := tries - before; n < 2 || n > 4 {
		t.Errorf("%d tries in three rests", n)
	}
	l := sweeper.dl.D.sweepLeft(clock())
	if l == nil || l.Inode != uint64(stuck.Inode) || l.Chunk != stuck.Index || l.Unfound != (status == chunkstore.StatusUnfound) || l.Refused == l.Unfound || l.Chunks != 1 || l.ForUs < clock()-began || l.PG == nil {
		t.Errorf("the disk's facts name the chunk left as %+v", l)
	}
	if len(sweeper.sr.nl.N.report.Swept) != 0 || !only() || r.recordGone() {
		t.Errorf("with the chunk left node %d reports %+v swept, the chunks held are %v, the record gone: %v", sweeper.sr.id, sweeper.sr.nl.N.report.Swept, r.kept(), r.recordGone())
	}
	refuses = false
	if !r.until(2*chunkstore.SweepRetry, func() bool { return len(r.kept()) == 0 }) {
		t.Fatalf("at %d the chunk is held though its placement group takes punches", r.s.Time())
	}
	r.take = nil
	for _, h := range waits {
		primary.post(func(ctx *core.Context) { primary.dl.Take(ctx, &Output{Hands: []Hand{h}}) })
	}
	if !r.until(purgeWithin, r.recordGone) {
		t.Fatalf("at %d the volume's record stays with no chunk held", r.s.Time())
	}
	if l := sweeper.dl.D.sweepLeft(clock()); l != nil {
		t.Errorf("with the volume gone the disk's facts name %+v", l)
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}
