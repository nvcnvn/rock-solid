package disklog_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

const startBlocks = disklog.StartBytes / core.BlockSize

// putByte writes a block of zeros but for one byte, at byte at of the disk.
func (h *harness) putByte(at uint64) {
	b := make([]byte, core.BlockSize)
	b[at%core.BlockSize] = 1
	h.disk.Put(core.LBA(at/core.BlockSize), b)
}

// Issue #544: a disk that holds anything in its first 64 MiB is never called blank, wherever that lies, and the refusal
// names the first byte that is not zero.
func TestADiskThatHoldsAnythingInItsFirst64MiBIsNotBlank(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what string
		disk uint64
		at   uint64
	}{
		{"an ext4 superblock", gib, 1080},
		{"an md 1.2 superblock", gib, 4 << 10},
		{"a ZFS label", gib, 16<<10 + 3},
		{"a btrfs superblock", gib, 64<<10 + 64},
		{"a btrfs superblock, on a disk of 64 MiB segments", 300 * gib, 64<<10 + 64},
		{"the last byte of the start", gib, disklog.StartBytes - 1},
		{"the last byte of the start, on a disk of 64 MiB segments", 300 * gib, disklog.StartBytes - 1},
		{"the last byte of a disk smaller than the start", 16 << 20, 16<<20 - 1},
	} {
		t.Run(c.what, func(t *testing.T) {
			h := blankHarness(t, c.disk, 64<<20, testConfig(0))
			h.putByte(c.at)
			res := h.recover(disklog.ModeOpen)
			var nb *disklog.NotBlankError
			if !errors.As(res.err, &nb) || nb.At != c.at || nb.Array || !errors.Is(res.err, disklog.ErrUnrecognized) {
				t.Fatalf("recovery: %v, want it to name byte %d", res.err, c.at)
			}
			h.wantOnlyReads(res)
		})
	}
	h := blankHarness(t, gib, 64<<20, testConfig(0))
	h.putByte(disklog.StartBytes)
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrNotFormatted) {
		t.Fatalf("a disk cleared as the operator's guide says: %v, want NotFormatted", res.err)
	}
}

// An md array of format 0.90 or 1.0 keeps its superblock near a member's end, so a member whose data starts with zeros has a blank start.
func TestAMemberOfAnArrayWithABlankStartIsNotBlank(t *testing.T) {
	t.Parallel()
	md := make([]byte, core.BlockSize)
	binary.LittleEndian.PutUint32(md, 0xa92b4efc)
	for _, blocks := range []uint64{gib / core.BlockSize, gib/core.BlockSize + 7, gib/core.BlockSize + 15, startBlocks + 32} {
		for format, lba := range map[string]core.LBA{"0.90": core.LBA(blocks/16*16 - 16), "1.0": core.LBA(blocks - 2)} {
			h := blankHarness(t, blocks*core.BlockSize, 64<<20, testConfig(0))
			h.disk.Put(lba, md)
			res := h.recover(disklog.ModeOpen)
			var nb *disklog.NotBlankError
			if !errors.As(res.err, &nb) || !nb.Array || nb.At != uint64(lba)*core.BlockSize {
				t.Fatalf("a member of a %s array on %d blocks: %v, want its superblock at byte %d named", format, blocks, res.err, uint64(lba)*core.BlockSize)
			}
			h.wantOnlyReads(res)
		}
	}
}

// A disk whose start cannot be read whole may hold something there.
func TestADiskWhoseStartFailsAReadIsNotBlank(t *testing.T) {
	t.Parallel()
	for _, lba := range []core.LBA{1, 5000, startBlocks - 1, gib/core.BlockSize - 2, gib/core.BlockSize - 16} {
		h := blankHarness(t, gib, 64<<20, testConfig(0))
		h.disk.FailReads(lba)
		res := h.recover(disklog.ModeOpen)
		if res.err == nil || errors.Is(res.err, disklog.ErrNotFormatted) {
			t.Fatalf("block %d fails its read: %v", lba, res.err)
		}
		h.wantOnlyReads(res)
	}
}

// A drive that reads block 0 as something, then as zeros, is not blank.
func TestADiskWhoseBlock0ReadsTwoWaysIsNotBlank(t *testing.T) {
	h := blankHarness(t, gib, 64<<20, testConfig(0))
	h.putByte(9)
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA > 0 {
			h.disk.Put(0, make([]byte, core.BlockSize))
		}
		return core.DiskOK
	}
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrUnrecognized) {
		t.Fatalf("recovery: %v, want Unrecognized", res.err)
	}
}

// A used disk, full of an earlier use past the 64 MiB its operator cleared, is formatted, and the node dies after any of format's
// actions but the trims in the middle, which are alike, every unflushed write landing or none, on a drive that reads a trimmed block as ones: the next start finds the
// disk blank, and so formats it again on its own, or finds the new log; never something it must leave to an operator.
func TestAFormatCutShortAnywhereIsMadeAgain(t *testing.T) {
	t.Parallel()
	const pool = 16 << 20
	ones, old := bytes.Repeat([]byte{0xff}, core.BlockSize), pattern(1, core.BlockSize)
	for _, c := range []struct {
		size uint64
		geo  disklog.Geometry
	}{
		{16 << 20, disklog.Geometry{SegmentBlocks: 4, SegmentCount: 1024}},
		{68 << 20, disklog.Geometry{SegmentBlocks: 4, SegmentCount: 4352}},
		{320 << 20, disklog.Geometry{SegmentBlocks: startBlocks, SegmentCount: 5}},
	} {
		t.Run(fmt.Sprintf("%d segments of %d blocks", c.geo.SegmentCount, c.geo.SegmentBlocks), func(t *testing.T) {
			var blank, fresh int
			for k, done := 0, false; !done; k++ {
				h := blankHarness(t, c.size, pool, testConfig(0))
				h.poolBytes, h.geo = pool, c.geo
				for s := startBlocks / h.geo.SegmentBlocks; s < h.geo.SegmentCount; s++ {
					h.disk.Put(h.geo.LBA(s, 0), old)
					h.disk.Put(h.geo.LBA(s, 1), old)
				}
				total := int(h.formatTrims()) + 9
				if k == 12 && total > 24 {
					k = total - 12
				}
				format := func() {
					t.Helper()
					var err error
					if h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, h.formatIO(), &h.out); err != nil {
						t.Fatal(err)
					}
					h.own = h.pool.Live()
					h.absorb()
				}
				format()
				for i := 0; i < k && len(h.pending) > 0; i++ {
					a := h.pending[0].act
					h.step(0)
					if a.Kind == core.ActDiskTrim {
						h.disk.Put(a.LBA+1, ones)
					}
				}
				done = len(h.pending) == 0
				h.disk.Crash(func(int, core.LBA) bool { return k%2 == 0 })
				res := h.recover(disklog.ModeOpen)
				if errors.Is(res.err, disklog.ErrNotFormatted) {
					blank++
					h.resetIO()
					format()
					h.run()
					res = h.reopen()
				} else {
					fresh++
				}
				if res.err != nil || res.durable != 0 || h.log.Superblock().LogID != testLogID {
					t.Fatalf("crash after %d of format's %d actions: %v, recovered LSN %d", k, total, res.err, res.durable)
				}
			}
			if blank == 0 || fresh == 0 {
				t.Fatalf("%d crashes left a blank disk, %d the new log", blank, fresh)
			}
		})
	}
}
