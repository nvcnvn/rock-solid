package node

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invLostSwept = "once a deleted volume's record is gone, no disk left keeps a chunk of it in its newest version"

// lostRun is the lost-disk sweep run: volume 1, on a pool of one copy, is deleted, and every disk
// but node lost's sweeps it, that node being handed no table that acknowledges the round, as one
// whose loop is behind. The pool then grows to more copies, so recovery copies the volume's
// chunks from node lost's disk to disks that reported their sweep, and the node dies for good at
// its copy number left, with what it was sending. In half the seeds the first growth's copy
// number left also hangs the disk it goes to, with the copies on their way to it unanswered,
// until well after the loss: the pool grows again once that disk is marked down, so another disk
// keeps the PG active without it. The operator declares the dead disk lost and gives up what it
// alone held, in half the seeds the control plane's leader crashes meanwhile, and the volume's
// record goes once every disk left swept.
type lostRun struct {
	*purgeRun
	lost  uint32
	left  int
	hang  bool
	hung  *devMachine
	dying bool
}

func newLostRun(t testing.TB, seed uint64) *lostRun {
	r := &lostRun{purgeRun: newPurgeRunOf(t, seed, purgePlants{}, runDisk{replicas: 1})}
	if r.hang = r.rng.Below(2) == 0; r.hang {
		// One PG: of more, one the hung disk may have served alone would hold the new round back until it returns.
		r.pgs = 1
	}
	return r
}

// ctl is the control-plane leader's machine, nil while no voter leads.
func (r *lostRun) ctl() *meta.Control {
	if l := r.nodesRun.leader(); l >= 0 {
		return r.vs[l].h.Control()
	}
	return nil
}

// recorded reports whether the control plane's leader records disk id as is has it.
func (r *lostRun) recorded(id uint32, is func(e *meta.DiskEntry) bool) bool {
	c := r.ctl()
	return c != nil && is(&c.Disks()[id-1])
}

// diskOn is the disk of node, which has one.
func (r *lostRun) diskOn(node uint32) uint32 {
	ds := r.ctl().Disks()
	return ds[slices.IndexFunc(ds, func(e meta.DiskEntry) bool { return e.Node == node })].ID
}

// widen has the leader change the pool to replicas copies, each on another disk, at min_live 1.
func (r *lostRun) widen(replicas int) {
	r.onCtl(func(_ *core.Context, c *meta.Control) {
		live, ds := 1, c.AppendDisks(nil)
		for i := range ds {
			e := c.Disks()[ds[i].ID-1]
			ds[i].Node, ds[i].Class = e.Node, e.Class
		}
		if err := c.SetPool(runPool, chunkstore.PoolSpec{Replicas: &replicas, MinLive: &live, FailureDomain: chunkstore.DomainDisk}, ds); err != nil {
			r.t.Fatal(err)
		}
	})
}

// giveUp has the operator give up what each PG lost with its members gone, which the leader
// refuses while a member down may still return.
func (r *lostRun) giveUp() {
	r.onCtl(func(ctx *core.Context, c *meta.Control) {
		for i, e := range c.Table().Pools[0].PGs {
			if !e.Recovered {
				_ = c.GiveUp(ctx.Now, core.PGID{Pool: runPool, Index: uint32(i)}, e.Interval)
			}
		}
	})
}

// onCopy counts the recovery copies node lost sends: number left hangs the disk it goes to, if
// one is still to hang, and else is the node's last.
func (r *lostRun) onCopy(dm *devMachine, a *core.Action) {
	if k, err := chunkstore.Peek(a.Msg.Inline()); err != nil || k != chunkstore.KindRecover || dm.sr.id != r.lost || r.left == 0 {
		return
	}
	if r.left--; r.left > 0 {
		return
	}
	if r.hang && r.hung == nil {
		r.hung = r.ns[a.Peer.Node-firstStore].dms[a.Peer.Loop-1]
		r.hangDisk(true)
		return
	}
	r.dying = true
}

func (r *lostRun) hangDisk(on bool) {
	r.s.Node(r.hung.sr.id).Disk(int(r.hung.dl.Cfg.Loop) - 1).Hang(on)
}

func (r *lostRun) wait(d core.Tick) {
	r.until(core.Tick(r.rng.Below(uint64(d))), func() bool { return false })
}

func (r *lostRun) run() error {
	if err := r.prepare(); err != nil {
		return err
	}
	r.lost = firstStore + 2*uint32(r.rng.Below(2))
	if d := r.diskOn(r.lost); !slices.ContainsFunc(r.ctl().Table().Pools[0].PGs, func(e chunkstore.PGEntry) bool { return e.Members[0].Disk == d }) {
		r.lost = 2*firstStore + 2 - r.lost
	}
	disk := r.diskOn(r.lost)
	r.take = func(dm *devMachine, o *Output) {
		if dm.sr.id == r.lost {
			o.Hands = slices.DeleteFunc(o.Hands, func(h Hand) bool {
				return slices.ContainsFunc(h.Table.Deleting, func(x chunkstore.DeletingVolume) bool { return x.Acked })
			})
		}
	}
	r.hold = func(dm *devMachine, _ *core.Action) bool { return r.dying && dm.sr.id == r.lost }
	punch := r.sent
	r.sent = func(dm *devMachine, a *core.Action) {
		punch(dm, a)
		r.onCopy(dm, a)
	}
	if err := r.commit("volume 1's delete", 1, func(a *meta.RoundShard) bool { v, ok := volumeRecord(a, 1); return ok && v.Deleting }, func(fs *meta.FS, a *meta.RoundShard) error {
		v, _ := volumeRecord(a, 1)
		return fs.DeleteVolume(&v)
	}); err != nil {
		return err
	}
	if !r.until(settleWithin, func() bool { d, _ := r.deleting(); return d.Acked }) {
		return fmt.Errorf("at %d volume 1's round is not acknowledged", r.s.Time())
	}
	r.wait(3 * Interval)

	r.left = 1 + int(r.rng.Below(4))
	if r.hang {
		r.left = 1 + int(r.rng.Below(2))
	}
	r.widen(2)
	if r.hang && r.until(10*Interval, func() bool { return r.hung != nil }) {
		id := r.hung.dl.D.Replica().Disk()
		if !r.until(settleWithin, func() bool { return r.recorded(id, func(e *meta.DiskEntry) bool { return !e.Up }) }) {
			return fmt.Errorf("at %d hung disk %d is not marked down", r.s.Time(), id)
		}
		r.wait(2 * Interval)
		r.left = 1 + int(r.rng.Below(2))
		r.widen(3)
	}
	r.until(10*Interval, func() bool { return r.dying })
	r.s.CrashFor(r.lost, core.Tick(1)<<50)
	r.ns[r.lost-firstStore].dms = nil
	back := r.s.Time() + 15*Interval + core.Tick(r.rng.Below(uint64(15*Interval)))

	if !r.until(settleWithin, func() bool {
		r.onCtl(func(ctx *core.Context, c *meta.Control) { _ = c.Lost(ctx.Now, disk) })
		return r.recorded(disk, func(e *meta.DiskEntry) bool { return e.Gone })
	}) {
		return fmt.Errorf("at %d disk %d is not declared lost", r.s.Time(), disk)
	}
	if r.rng.Below(2) == 0 {
		r.wait(3 * Interval)
		if l := r.nodesRun.leader(); l >= 0 {
			r.crash(uint32(l)+firstVoter, 300_000+core.Tick(r.rng.Below(uint64(5*Interval))), r.s.Time()+10*Interval)
		}
	}
	operate := r.s.Time() + core.Tick(r.rng.Below(uint64(5*Interval)))
	tend := func() {
		if r.s.Time() >= operate {
			operate += Interval
			r.giveUp()
		}
	}
	if r.hung != nil {
		r.until(back-min(back, r.s.Time()), func() bool { tend(); return false })
		r.hangDisk(false)
	}
	// A disk that hung is held down for a minute of normal heartbeats, and its chunks count once its PGs recovered.
	if !r.until(200*Interval, func() bool {
		tend()
		_, a := r.leader()
		c := r.ctl()
		if a == nil || c == nil {
			return false
		}
		_, recorded := volumeRecord(a, 1)
		return !recorded && c.Table().Pools[0].Recovered() && !slices.ContainsFunc(c.Disks(), func(e meta.DiskEntry) bool { return !e.Up && !e.Gone })
	}) {
		d, _ := r.deleting()
		return errors.Join(fmt.Errorf("at %d volume 1 is listed %+v, its record or an unrecovered PG left", r.s.Time(), d), r.inv.Check())
	}
	if err := r.volumeHeld(); err != nil {
		return fmt.Errorf("%s: %w", invLostSwept, err)
	}
	return r.inv.Check()
}

// A disk lost while recovery copies a deleted volume's chunks from it, to disks that already
// reported their sweeps, leaves none of them behind: the loss starts a new round, which counts a
// disk once its store landed every copy it took before. Over its own seeds the run loses the disk
// mid-copy, with and without another disk hanging with a copy on its way.
func TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume(t *testing.T) {
	copied, hung := 0, 0
	seeds.Run(t, 0, 10, func(seed uint64) {
		r := newLostRun(t, seed)
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if r.dying {
			copied++
			if r.hung != nil {
				hung++
			}
		}
	})
	if seeds.Default() && (hung == 0 || hung == copied) {
		t.Fatalf("%d seeds lost the disk mid-copy, %d of them with another disk hung", copied, hung)
	}
	t.Logf("%d seeds lost the disk mid-copy, %d of them with another disk hung", copied, hung)
}

// Model voldel's neg-lost-no-reset and neg-copy-landed on real nodes: a loss that starts no new
// round counts the reports made before the copies landed, and a store that acknowledges the new
// round with a copy still on its way to its disk reports a sweep that missed it. Each scan's rate
// was measured over 200 seeds.
func TestPlantedLostDiskBugsLeaveAChunk(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name  string
		seed  uint64
		n     int
		plant func(r *lostRun)
	}{
		{"a loss that starts no round", 0, seeds.For(145, 200), func(r *lostRun) {
			plantEvery(r.nodesRun, func(h *meta.CtlHost) {
				if c := h.Control(); c != nil {
					c.PlantLostNoReset()
				}
			})
		}},
		{"a round acknowledged with a copy on its way", 1, seeds.For(14, 200), func(r *lostRun) {
			r.planted = func() { r.stores(func(d *Device) { d.Store().PlantCopyLanded() }) }
		}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			r := newLostRun(t, seed)
			p.plant(r)
			return breaks(r.run(), invLostSwept)
		}) {
			t.Errorf("%s: the scan from seed %d broke no %q", p.name, p.seed, invLostSwept)
		}
	}
}
