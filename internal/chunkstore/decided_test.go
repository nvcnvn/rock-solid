package chunkstore

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The tree a checkpoint freezes holds no decision whose marker lies past the checkpoint's replay point, so replay,
// which applies that marker again, holds a write logged before it as it did when the write was logged (issue 165, seed
// 3633 of TestNoPGServesReadsFromTwoPrimaries: a member's tree held interval 22's decision while its replay started
// before a write interval 9's image entry had dropped, so replay mapped the write and the next peering kept it):
//  1. PG 0 decides interval 2 at LSN 10 and interval 9 at LSN 30.
//  2. A checkpoint at replay point 20 freezes the tree; then one at 30.
func TestACheckpointsTreeHoldsNoDecisionItsReplayAppliesAgain(t *testing.T) {
	x := newIndex(t)
	for _, d := range []struct {
		interval uint32
		lsn      uint64
	}{{2, 10}, {9, 30}} {
		e := disklog.DecisionEntry(testPool, 0, 1, d.interval)
		if err := x.Apply(&disklog.Event{Kind: disklog.Replayed, LSN: d.lsn, Entries: []disklog.Entry{e}, Payloads: []uint64{0}}); err != nil {
			t.Fatal(err)
		}
	}
	tree := func() uint32 {
		v, ok := x.Tree().Get(x.decisionKey(testPool, 0, 1))
		if !ok {
			return 0
		}
		return binary.LittleEndian.Uint32(v)
	}
	x.Pass(20)
	if got, live := tree(), x.Decided(testPool, 0, 1); got != 2 || live != 9 {
		t.Fatalf("at replay point 20 the tree holds interval %d's decision and the index reports %d, want 2 and 9", got, live)
	}
	x.Pass(30)
	if got := tree(); got != 9 {
		t.Fatalf("at replay point 30 the tree holds interval %d's decision, want 9", got)
	}
}

// BenchmarkDecidedHeldBack looks up a PG's decision with 1,000 decisions held back from the tree, as after a restart
// whose checkpoint's replay point lies before them.
func BenchmarkDecidedHeldBack(b *testing.B) {
	x := newIndex(b)
	const pgs = 1 << 16
	for pg := uint32(0); pg < 1000; pg++ {
		e := disklog.DecisionEntry(testPool, pg*7, pgs, 5)
		if err := x.Apply(&disklog.Event{Kind: disklog.Replayed, LSN: uint64(pg) + 1, Entries: []disklog.Entry{e}, Payloads: []uint64{0}}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if x.Decided(testPool, 999*7, pgs) != 5 {
			b.Fatal("decision lost")
		}
	}
}
