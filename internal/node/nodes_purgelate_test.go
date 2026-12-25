package node

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// latePunch truncates a file whose first punch the network keeps, has mid happen once the purger gave that punch up and
// another one freed the chunk, writes the file again, has late happen, and then delivers the kept punch to every
// storage node, as a copy sent to any primary would arrive. It returns whether the write is gone.
func latePunch(t *testing.T, plant purgePlants, replicas int, mid, late func(r *purgeTap, primary uint32) error) (lost bool, err error) {
	var r *purgeTap
	var file int
	var primary uint32
	seeds.Find(t, 0, 20, "a placement group whose primary is not on the leader's node", func(seed uint64) (ok bool) {
		r = newPurgeTapOf(t, seed, plant, runDisk{replicas: replicas})
		file, primary, ok = r.away()
		return ok
	})
	if err := r.put(file); err != nil {
		return false, err
	}
	r.late = true
	if err := r.truncate(file); err != nil {
		return false, err
	}
	if mid != nil {
		if !r.until(60*PurgePatience, func() bool { return r.stays() }) {
			return false, fmt.Errorf("the file was not left")
		}
		if err := mid(r, primary); err != nil {
			return false, err
		}
	}
	if !r.until(120*PurgePatience, func() bool { return r.purged() }) || len(r.kept) == 0 {
		return false, fmt.Errorf("at %d the file is purged %v, with %d copies kept", r.s.Time(), r.purged(), len(r.kept))
	}
	if !r.until(settleWithin+30*Interval, r.settled) {
		return false, fmt.Errorf("not settled: %s", r.unsettled())
	}
	if err := r.remount(); err != nil {
		return false, err
	}
	if err := r.put(file); err != nil {
		return false, err
	}
	if late != nil {
		if err := late(r, primary); err != nil {
			return false, err
		}
	}
	r.late = false
	// A store that restarted holds the write back until its placement group is active again.
	if !r.until(settleWithin, func() bool { return r.holds(file) }) {
		return false, fmt.Errorf("the write is gone before the late punch")
	}
	for _, h := range r.kept {
		for _, sr := range r.ns {
			for _, dm := range sr.dms {
				if dm.dl.D == nil {
					continue
				}
				a := h.a
				a.Peer = core.NodeID{Node: sr.id, Loop: dm.dl.Cfg.Loop}
				if a.Peer == h.from {
					continue
				}
				r.s.Node(h.node).Call(h.from, func(_ *core.Context, acts []core.Action) []core.Action { return append(acts, a) })
			}
		}
	}
	r.until(10*Interval, func() bool { return false })
	return !r.holds(file), nil
}

// away is a file whose chunk's primary is not on the leader's node, and that primary's node, if there is one.
func (r *purgeTap) away() (file int, node uint32, ok bool) {
	lead, _ := r.leader()
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs, disks := c.Table().Pools[0].PGs, c.Disks()
	for i := range 1000 {
		id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i))}
		if n := disks[pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members[0].Disk-1].Node; n != lead.sr.id {
			return i, n, true
		}
	}
	return 0, 0, false
}

func crashFor(d core.Tick) func(*purgeTap, uint32) error {
	return func(r *purgeTap, primary uint32) error {
		r.s.CrashFor(primary, d)
		if !r.until(d+settleWithin, func() bool { return r.s.Node(primary).Up() && r.settled() }) {
			return fmt.Errorf("not settled after node %d's return: %s", primary, r.unsettled())
		}
		return nil
	}
}

// A punch given up takes nothing of a later write wherever it arrives: after the primary restarted, after another disk
// led the placement group meanwhile, and after the purger itself failed over.
func TestAPunchLeftFreesNothingLater(t *testing.T) {
	for _, c := range []struct {
		name      string
		replicas  int
		mid, late func(*purgeTap, uint32) error
	}{
		{"no fault", 2, nil, nil},
		{"the primary restarts after the write, one copy", 1, nil, crashFor(300_000)},
		{"the primary restarts after the write", 2, nil, crashFor(300_000)},
		{"the primary is down for long after the write", 2, nil, crashFor(30 * Interval)},
		{"the primary is down as the file is purged", 2, crashFor(30 * Interval), nil},
		{"the purger fails over before the file is purged", 2, func(r *purgeTap, _ uint32) error {
			lead, _ := r.leader()
			r.s.CrashFor(lead.sr.id, 30*Interval)
			return nil
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if lost, err := latePunch(t, purgePlants{}, c.replicas, c.mid, c.late); err != nil {
				t.Fatal(err)
			} else if lost {
				t.Error("the late punch freed the write made after the purge")
			}
		})
	}
	t.Run("planted", func(t *testing.T) {
		t.Parallel()
		if lost, err := latePunch(t, purgePlants{keepLeft: true}, 2, nil, nil); err != nil || !lost {
			t.Errorf("planted, the write is gone: %v, %v", lost, err)
		}
	})
}
