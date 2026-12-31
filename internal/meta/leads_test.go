package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

func (r *grantRun) led() map[uint32]int {
	led := map[uint32]int{}
	for _, e := range r.ctl.Table().Pools[0].PGs {
		led[e.Members[0].Disk]++
	}
	return led
}

// whole reports every PG led active in its current interval, PG 0 with unfound chunks unfound, and steps the leader once with one move allowed.
func (r *grantRun) whole(unfound uint32) {
	pgs := r.ctl.Table().Pools[0].PGs
	for i, e := range pgs {
		s := chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: uint32(i)}, PGCount: uint32(len(pgs)), Interval: e.Interval, Active: true}
		if i == 0 {
			s.Unfound = unfound
		}
		r.leads(e.Members[0].Disk-1, s)
	}
	in := *r.inputs()
	in.Moves = 1
	r.settle(&in)
}

// The leader evens out which disks lead once every primary has reported its PG whole: not on the table's record
// alone, as after a failover, nor while a chunk is unfound, when a new primary could change which copy a give-up keeps.
func TestLeadsEvenOutOnceEveryPrimaryReports(t *testing.T) {
	r := newGrantRunOf(t, 3, gb(1000), 8*mib(64), 90, 1, gb(500), gb(500), gb(500))
	for i := range r.ctl.Table().Pools[0].PGs {
		if err := r.ctl.Edit(chunkstore.Edit{PG: core.PGID{Pool: 1, Index: uint32(i)}, Disks: []uint32{1, 2, 3}}); err != nil {
			t.Fatal(err)
		}
	}
	r.settle(r.inputs())
	r.recovered()
	in := *r.inputs()
	in.Moves = 1
	r.settle(&in)
	if led := r.led(); led[1] != 8 {
		t.Fatalf("leads moved with no primary heard: %v", led)
	}
	r.whole(1)
	if led := r.led(); led[1] != 8 {
		t.Fatalf("leads moved with a chunk unfound: %v", led)
	}
	for range 4 {
		r.whole(0)
		r.recovered()
	}
	led := r.led()
	for d := range uint32(3) {
		if n := led[d+1]; n < 2 || n > 3 {
			t.Fatalf("disk %d leads %d of 8 PGs on three equal disks: %v", d+1, n, led)
		}
	}
	epoch := r.ctl.Table().Epoch
	r.whole(0)
	if got := r.ctl.Table().Epoch; got != epoch {
		t.Fatalf("an even pool's table went from epoch %d to %d", epoch, got)
	}
}
