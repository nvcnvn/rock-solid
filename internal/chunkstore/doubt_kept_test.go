package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// While disk 2 is down the primary logs W over X, acknowledged on every disk, and W never reaches disk 3, so no client hears of
// it. A crash tears W on the primary, and disk 3 goes down as disk 2 comes back: peering keeps W, in doubt, as disk 3 may hold
// it. Disk 3 comes back without W, but the decision fixed W, which no disk holds: the chunk stays unfound, though X is whole
// on every disk, until an operator's give-up brings X back (#576: disk 3's answer should have peering drop W).
func TestAVersionInDoubtIsUnfoundUntilAGiveUpThoughNoDiskHoldsIt(t *testing.T) {
	t.Parallel()
	up := func(d uint32) Member { return Member{Disk: d} }
	down := func(d uint32) Member { return Member{Disk: d, Mark: MarkDown} }
	c := newUnfoundRig(t, up(1), up(2), up(3))
	c.interval(2, 0, up(1), down(2), up(3))
	c.drop = func(n int, a *core.Action) bool {
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite
	}
	w := MakeVersion(2, 1)
	c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	logged, last := durableWrites(c.reps[0].Store(), c.ch, w)
	for i := 0; !last; logged, last = durableWrites(c.reps[0].Store(), c.ch, w) {
		if i++; i > 100_000 || !c.step() {
			t.Fatal("the primary never logged W")
		}
	}
	c.rotRecord(0, logged[0])
	c.restart(1)
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.interval(3, 0, up(1), up(2), down(3))
	if st, _ := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Fatalf("with W in doubt and disk 3, which may hold it, down, the chunk reads as status %v", st)
	}
	c.s.Heal(0, 2)
	c.interval(4, 0, up(1), up(2), up(3))
	c.runFor(FlapWindow)
	if st, _ := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Fatalf("with disk 3 back without W the chunk reads as status %v: if #576 is fixed, want X", st)
	}
	c.giveUp(5)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 7 {
		t.Fatalf("after the give-up X reads as status %v, byte %#x", st, b[:min(1, len(b))])
	}
}
