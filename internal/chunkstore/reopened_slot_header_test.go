package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Three disks acknowledge a client's write. On one disk its record is the first in a segment that held a chunk slot at the newest checkpoint,
// and the segment's first block, its header, then fails its reads. That node, or every node, restarts. The write must read back.
// A primary that restarts serves nothing before its next interval, so it has no case in the same one.
func TestAnAcknowledgedWriteOutlivesAnUnreadableHeaderOfAReopenedSlotSegment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		bad     int // the node whose header block fails, -1 for none
		down    []int
		nextInt bool
	}{
		{"no bad block, every node restarts", -1, []int{0, 1, 2}, true},
		{"primary restarts, next interval", 0, []int{0}, true},
		{"replica restarts, same interval", 1, []int{1}, false},
		{"replica restarts, next interval", 1, []int{1}, true},
		{"every node restarts, primary bad", 0, []int{0, 1, 2}, true},
		{"every node restarts, replica bad", 1, []int{0, 1, 2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl := rtable(1, 2)
			c := newRClusterOnDisks(t, tbl, sim.New(1, sim.DefaultSettings()), nil, slotGeometry)
			n := max(tc.bad, 0)
			disk := c.s.Node(uint32(n)).Disk(0)
			slotted := chunkIn(pg0, 1, 0)
			c.writeWhole(pg0, slotted, 0, core.BlocksPerChunk, 1)
			slots := c.reps[n].Store().Log().SlotsInUse(nil)
			if len(slots) != 1 {
				t.Fatalf("slots in use %v", slots)
			}
			seg, _, _ := slotGeometry.SlotOf(slots[0])
			for i := range 4 {
				c.writeWhole(pg0, slotted, uint16(i)*256, 256, 2)
			}
			heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
			for d := range c.reps {
				c.call(d, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
			}
			c.settle()
			opened := func() bool {
				h, err := disklog.DecodeSegmentHeader(disk.Read(slotGeometry.LBA(seg, 0), 1))
				return err == nil && h.Index == seg
			}
			var ch core.ChunkID
			fill := byte(0)
			for i := uint32(1); !opened(); i++ {
				if i > 3000 {
					t.Fatalf("segment %d never opened again", seg)
				}
				ch, fill = chunkIn(pg0, 1, i%8), byte(i%250)+3
				c.writeWhole(pg0, ch, 0, 128, fill)
			}
			if tc.bad >= 0 {
				disk.StickyBad(slotGeometry.LBA(seg, 0), slotGeometry.LBA(seg, 0), sim.FailIO)
			}
			for _, d := range tc.down {
				c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
			}
			for _, d := range tc.down {
				c.s.Restart(uint32(d))
			}
			c.runFor(RetryAfter)
			t.Logf("after the restart: serving %v, headerless %d, holds %+v", c.reps[n].Store().Serving(), c.reps[n].Store().Headerless(), c.listed(n, ch))
			if tc.nextInt {
				heldReplyInterval(c, 3, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
			}
			c.runFor(6 * RetryAfter)
			st, got := readBlock(c, ch)
			held := ""
			for d := range c.reps {
				held += fmt.Sprintf("disk %d: %+v; ", d+1, c.listed(d, ch))
			}
			if st != StatusOK || !slices.Equal(got, slices.Repeat([]byte{fill}, core.BlockSize)) {
				var b byte
				if len(got) > 0 {
					b = got[0]
				}
				t.Errorf("the acknowledged write of %d reads as status %v, %d; %s", fill, st, b, held)
			}
		})
	}
}
