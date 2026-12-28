package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A full disk, with room left in its open segment for a freeze but not for the write behind it:
//  1. a write after cut 1 and one after cut 2 each log their freeze and fail with NoSpace, and the
//     store gives both version numbers back;
//  2. a punch after cut 2 takes the first number and is acknowledged;
//  3. a punch of another block after cut 4 is the chunk's next change.
//
// The snapshots at cuts 3 and 4 read the first punch's zeros, and those at cuts 1 and 2 the bytes
// before it, also after a restart.
func TestASnapshotReadsAPunchThatTookAFailedWritesNumber(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Log.NoReserve, cfg.Log.Reserve = false, 2
	cfg.CleanFree = -1
	h := newHarnessOn(t, cfg, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 16})
	c := chunk(1)
	h.sync(h.write(c, 0, fill(core.BlockSize, 0x11), 0))
	refused := func(id uint64) bool {
		h.settle()
		err := h.reply(id).Err
		if err != nil && !errors.Is(err, disklog.ErrNoSpace) {
			t.Fatal(err)
		}
		return err != nil
	}
	const blocks = 10
	for i := uint32(0); !refused(h.write(chunk(10+i/16), i%16*blocks*core.BlockSize, fill(blocks*core.BlockSize, 1), 0)); i++ {
		if i == 200 {
			t.Fatal("the disk never filled")
		}
	}
	first := h.write(c, 20*core.BlockSize, fill(blocks*core.BlockSize, 2), 1)
	second := h.write(c, 20*core.BlockSize, fill(blocks*core.BlockSize, 3), 2)
	if !refused(first) || !refused(second) {
		t.Fatal("a write found room on the full disk")
	}
	h.sync(h.punch(c, 0, core.BlockSize, 2))
	h.sync(h.punch(c, 5*core.BlockSize, core.BlockSize, 4))
	check := func(when string) {
		t.Helper()
		for epoch, want := range []byte{0, 0x11, 0x11, 0, 0} {
			if got := h.block(c, 0, uint64(epoch))[0]; got != want {
				t.Errorf("%s: block 0 at cut %d, live at 0, reads %#x, want %#x", when, epoch, got, want)
			}
		}
	}
	check("the store up")
	h.recoverStore(disklog.ModeOpen)
	check("after a restart")
}

// The same chunk's records applied again, one by one and as a restart from an older replay point
// applies them, change nothing: a freeze of the failed write's number, met again once a later write
// holds it, files no second map.
func TestAFreezeOfAReusedNumberAppliedAgainChangesNothing(t *testing.T) {
	t.Parallel()
	x, c := newIndex(t), chunk(9)
	log := []*disklog.Event{
		record(100, disklog.WriteEntry(1, c, 1, 0, 4)),
		record(200, disklog.FreezeEntry(1, c, 1, 1)),
		record(300, disklog.FreezeEntry(1, c, 2, 2)),
		record(400, disklog.PunchEntry(1, c, 2, 0, 1)),
		record(500, disklog.WriteEntry(1, c, 3, 1, 1)),
		record(600, disklog.FreezeEntry(1, c, 3, 4), disklog.WriteEntry(1, c, 4, 2, 1)),
	}
	for i, ev := range log {
		apply(t, x, ev)
		before := dumpIndex(x)
		for _, again := range log[:i+1] {
			if e := again.Entries[0]; e.Kind != disklog.EntryFreeze {
				continue
			}
			apply(t, x, &disklog.Event{Kind: again.Kind, LSN: again.LSN, LBA: again.LBA, HeaderBlocks: again.HeaderBlocks, Entries: again.Entries[:1], Payloads: again.Payloads[:1]})
			if !slices.Equal(dumpIndex(x), before) {
				t.Fatalf("with the records up to %d applied, the freeze at %d applied again changed the index", ev.LBA, again.LBA)
			}
		}
	}
	if got := x.frozen(nil, 1, c); !slices.Equal(got, []uint64{1, 2, 3, 4}) {
		t.Fatalf("frozen versions and epochs %v, want version 1 up to cut 2 and version 3 up to cut 4", got)
	}
}
