package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// twoDisksDownSweep deletes volume 1, whose chunks have three copies on four disks, and takes a disk of node 5 and
// the whole of node 4 down as the sweeps begin, so that each placement group with members on both serves nothing. It
// reboots a third node meanwhile, and then brings the two disks back. It returns how many chunks of the other groups
// were left as it did.
func twoDisksDownSweep(t *testing.T, seed uint64, p purgePlants) (left int, err error) {
	r := newPurgeRun(t, seed, p)
	r.files = sweepingFiles
	if err := r.prepare(); err != nil {
		return 0, err
	}
	r.rep3()
	c := r.vs[r.nodesRun.leader()].h.Control()
	if !r.until(settleWithin, func() bool {
		return r.settled() && !slices.ContainsFunc(c.Table().Pools[0].PGs, func(e chunkstore.PGEntry) bool { return len(e.Members) != 3 })
	}) {
		return 0, fmt.Errorf("at %d the pool never had three copies: %s", r.s.Time(), r.unsettled())
	}
	down := []uint32{1, 2}
	for i, n := range []uint32{r.ns[0].id, r.ns[1].id} {
		if got := c.Disks()[down[i]-1].Node; got != n {
			return 0, fmt.Errorf("disk %d is node %d's, not node %d's", down[i], got, n)
		}
	}
	pgs := c.Table().Pools[0].PGs
	stops := func(id core.ChunkID) bool {
		ms := pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members
		return !slices.ContainsFunc(down, func(d uint32) bool {
			return !slices.ContainsFunc(ms, func(m chunkstore.Member) bool { return m.Disk == d })
		})
	}
	var stuck, healthy []core.ChunkID
	for _, id := range r.chunks() {
		if stops(id) {
			stuck = append(stuck, id)
		} else {
			healthy = append(healthy, id)
		}
	}
	held := func(ids []core.ChunkID) (n int) {
		for _, id := range ids {
			holds := false
			r.stores(func(d *Device) {
				holds = holds || !slices.Contains(down, d.Replica().Disk()) && member(d.Replica(), 1, id) && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0
			})
			if holds {
				n++
			}
		}
		return n
	}
	if err := r.deleteVolume(); err != nil {
		return 0, err
	}
	if !r.until(settleWithin, func() bool { d, _ := r.deleting(); return d.Acked }) {
		return 0, fmt.Errorf("at %d the deletion is not acknowledged", r.s.Time())
	}
	const away = 60 * Interval
	back := r.s.Time() + away
	r.s.CrashFor(r.ns[0].id, away)
	// Which of its two drives is disk 2 is the order their formats ended in.
	silent := r.ns[1].dms[slices.IndexFunc(r.ns[1].dms, func(dm *devMachine) bool { return dm.dl.D.Replica().Disk() == down[1] })]
	r.hold = func(dm *devMachine, _ *core.Action) bool { return dm == silent }
	r.until(away/3, func() bool { return false })
	r.s.Reboot(r.ns[2].id)
	named := func() (l *ops.SweepLeft, ok bool) {
		if d := r.ns[2].dms[0].dl.D; d != nil {
			l = d.sweepLeft(r.s.Node(r.ns[2].id).Context().Now)
		}
		return l, l != nil && l.ForUs >= 10*Interval && slices.Contains(stuck, core.ChunkID{Volume: 1, Inode: core.InodeID(l.Inode), Index: l.Chunk})
	}
	r.until(back-Interval-r.s.Time(), func() bool { _, ok := named(); return ok && held(healthy) == 0 })
	left = held(healthy)
	if n := held(stuck); n != len(stuck) || r.recordGone() {
		return left, fmt.Errorf("at %d %d of %d chunks of the stopped groups are held, the volume's record gone: %v", r.s.Time(), n, len(stuck), r.recordGone())
	}
	if l, ok := named(); !p.waitsAlways && !ok {
		return left, fmt.Errorf("the facts name %+v as the chunk that waits", l)
	}
	t.Logf("%d chunks of stopped groups, %d of others, %d left", len(stuck), len(healthy), left)
	r.hold = nil
	r.s.Reboot(r.ns[1].id)
	if !r.until(4*away, r.recordGone) {
		return left, fmt.Errorf("at %d the volume is not swept though every disk is back", r.s.Time())
	}
	if kept := r.kept(); len(kept) != 0 {
		return left, fmt.Errorf("the volume's record is gone and %d chunks are held", len(kept))
	}
	t.Logf("swept at %d", r.s.Time())
	return left, r.inv.Check()
}

// Placement groups short of disks keep their chunks of a deleted volume, and the others' are freed meanwhile. The
// volume's record goes only once the stopped ones serve again and no chunk is left.
func TestStoppedGroupsHoldUpNoOtherChunkOfASweep(t *testing.T) {
	t.Parallel()
	if left, err := twoDisksDownSweep(t, 0, purgePlants{}); err != nil || left != 0 {
		t.Errorf("%d chunks of groups that serve are left, %v", left, err)
	}
	if left, err := twoDisksDownSweep(t, 0, purgePlants{waitsAlways: true}); err != nil || left == 0 {
		t.Errorf("with every punch waited for, %d chunks of groups that serve are left, %v", left, err)
	}
}
