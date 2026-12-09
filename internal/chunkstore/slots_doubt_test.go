package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// doubtSlotRun is doubtRun on disks with chunk slots, where every copy of a whole chunk, the
// primary's gated one too, lies in a slot: the acknowledged whole-chunk write's slot block rots on
// the primary or a member before it crashes, so replay finds the unvouched record's slot bad.
func doubtSlotRun(t *testing.T, primary, first bool) error {
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	r := seededSoleRunOn(t, 1, 2, 3, set, slotSeedGeometry, nil)
	c := r.c
	a := chunkIn(pg0, 1, 0)
	if !first {
		c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.ChunkSize)))
		c.settle()
	}
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	victim := c.node(s)
	if primary {
		victim = c.node(p)
	}
	id := c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.ChunkSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v answered %+v %v", rp, ok)
	}
	v := c.newest(c.node(p), a)
	if n := len(c.reps[victim].Store().Log().SlotsInUse(nil)); n == 0 {
		t.Fatalf("disk %d holds no slot", victim+1)
	}
	lba := c.rotAt(victim, a, 0, sim.DamageRead)
	if !slices.Contains(c.reps[victim].Store().Log().SlotsInUse(nil), lba) {
		t.Fatalf("the rotted block %d is not a slot's first", lba)
	}
	c.s.Crash(uint32(victim), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(victim))
	for i := 0; c.reps[victim].Store().phase != serving; i++ {
		if i > 1_000_000 {
			t.Fatal("the store never served")
		}
		c.step()
	}
	if doubt := c.reps[victim].Store().doubt; len(doubt) == 0 || doubt[0].entry.Kind != disklog.EntrySlot || doubt[0].entry.Version != v {
		t.Fatalf("disk %d replayed with doubt %+v, not its slot write of %#x", victim+1, doubt, v)
	}
	r.tick(30_000_000)
	if got := c.newest(c.node(p), a); got < v {
		return fmt.Errorf("the primary rolled acknowledged v (%d) back to %d", v, got)
	}
	if rp, data := r.readLen(a, core.ChunkSize); rp.Status != StatusOK || !bytes.Equal(data, bytes.Repeat([]byte{0xcc}, core.ChunkSize)) {
		return fmt.Errorf("acknowledged v does not read back (status %d, %d bytes)", rp.Status, len(data))
	}
	return nil
}

func TestARottedSlotOfAnAcknowledgedWholeChunkIsKept(t *testing.T) {
	t.Parallel()
	for _, primary := range []bool{true, false} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("primary %v first %v", primary, first), func(t *testing.T) {
				if err := doubtSlotRun(t, primary, first); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
