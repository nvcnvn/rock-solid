package disklog_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func (h *harness) wantSuperblockAt(lba core.LBA, want disklog.Superblock) {
	h.t.Helper()
	sb, err := disklog.DecodeSuperblock(h.read(lba, 1))
	if err != nil || sb != want {
		h.t.Fatalf("superblock at LBA %d: %+v, %v; want %+v", lba, sb, err, want)
	}
}

// superblockTrace runs a recovery and returns its trace up to the first segment-header read.
func superblockTrace(res *recovered) (*recovered, []string) {
	i := slices.IndexFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "read 64+2 ") })
	if i < 0 {
		return res, res.trace
	}
	return res, res.trace[:i+1]
}

func TestSuperblockCopyRepairsADamagedCopy(t *testing.T) {
	cases := []struct {
		name  string
		flip  core.LBA
		trace []string
	}{
		{"bit flip in block 0's log ID", 0, []string{"read 0+1 io100", "read 63+1 io101", "write 0+1 io102", "fsync io103", "read 64+2 io104"}},
		{"bit flip in the copy's log ID", 63, []string{"read 0+1 io100", "read 63+1 io101", "write 63+1 io102", "fsync io103", "read 64+2 io104"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(3)
			want := h.log.Superblock()
			h.disk.FlipBit(c.flip, 17, 0x04)
			res, trace := superblockTrace(h.reopen())
			if !slices.Equal(trace, c.trace) {
				t.Fatalf("trace %q, want %q", trace, c.trace)
			}
			h.wantLSNs(res, lsnRange(1, 3))
			h.wantSuperblockAt(0, want)
			h.wantSuperblockAt(63, want)
		})
	}
}

func TestSuperblockCopyRestoresAnUnreadableBlock0(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	want := h.log.Superblock()
	h.disk.Put(0, make([]byte, core.BlockSize))
	h.disk.FailReads(0)
	res, trace := superblockTrace(h.reopen())
	if wantTrace := []string{"read 0+1 io100", "read 63+1 io101", "write 0+1 io102", "fsync io103", "read 64+2 io104"}; !slices.Equal(trace, wantTrace) {
		t.Fatalf("trace %q, want %q", trace, wantTrace)
	}
	h.wantLSNs(res, lsnRange(1, 2))
	h.wantSuperblockAt(0, want)
}

func TestSuperblockCopyNeverOverwritesAReusedBlock0(t *testing.T) {
	t.Parallel()
	efi := bytes.Repeat([]byte("EFI PART"), core.BlockSize/8)
	cases := []struct {
		name   string
		damage func(h *harness)
		block0 error
	}{
		{"zeros", func(h *harness) { h.disk.Put(0, make([]byte, core.BlockSize)) }, disklog.ErrBadMagic},
		{"another format", func(h *harness) { h.disk.Put(0, efi) }, disklog.ErrBadMagic},
		{"bit flip in the magic", func(h *harness) { h.disk.FlipBit(0, 3, 1) }, disklog.ErrBadMagic},
		{"bit flip in the version", func(h *harness) { h.disk.FlipBit(0, 8, 2) }, disklog.ErrBadVersion},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(2)
			want := h.log.Superblock()
			c.damage(h)
			block0 := h.read(0, 1)
			res, trace := superblockTrace(h.recover(disklog.ModeOpen))
			var co *disklog.CopyOnlyError
			if !errors.As(res.err, &co) || !errors.Is(res.err, disklog.ErrCopyOnly) || co.Copy != want || !errors.Is(co.Block0, c.block0) {
				t.Fatalf("recovery: %v, want CopyOnly(%v, copy %+v)", res.err, c.block0, want)
			}
			if wantTrace := []string{"read 0+1 io100", "read 63+1 io101"}; !slices.Equal(trace, wantTrace) {
				t.Fatalf("trace %q, want only the two superblock reads", trace)
			}
			if !bytes.Equal(h.read(0, 1), block0) {
				t.Fatal("block 0 was written")
			}
		})
	}
}

func TestNoValidSuperblockOnAWrittenDiskIsUnrecognized(t *testing.T) {
	t.Parallel()
	foreign := bytes.Repeat([]byte("EFI PART"), core.BlockSize/8)
	zeros := make([]byte, core.BlockSize)
	cases := []struct {
		name   string
		damage func(h *harness)
	}{
		{"both superblocks damaged", func(h *harness) {
			h.disk.FlipBit(0, 17, 1)
			h.disk.FlipBit(63, 17, 1)
		}},
		{"block 0 another format's and the copy zeros", func(h *harness) {
			h.disk.Put(0, foreign)
			h.disk.Put(63, zeros)
		}},
		{"block 0 zeros and the copy another format's", func(h *harness) {
			h.disk.Put(0, zeros)
			h.disk.Put(63, foreign)
		}},
		{"block 0 damaged and the copy zeros", func(h *harness) {
			h.disk.FlipBit(0, 17, 1)
			h.disk.Put(63, zeros)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			c.damage(h)
			res := h.recover(disklog.ModeOpen)
			if !errors.Is(res.err, disklog.ErrUnrecognized) {
				t.Fatalf("recovery: %v, want Unrecognized", res.err)
			}
			if i := slices.IndexFunc(res.trace, func(s string) bool { return !strings.HasPrefix(s, "read ") }); i >= 0 {
				t.Fatalf("recovery sent %q", res.trace[i])
			}
		})
	}
}

func TestSuperblockCopyAfterAReformatThatCrashed(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(3)
	h.resetIO()
	h.logID = 4
	newSB := disklog.Superblock{LogID: 4, Geometry: h.geo}
	var err error
	if h.log, err = disklog.Format(&h.ctx, h.cfg, newSB, h.formatIO(), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	for range h.geo.SegmentCount + 4 {
		h.step(0)
	}
	h.trace = h.trace[h.geo.SegmentCount+4:]
	h.round()
	h.wantTrace("write 0+1 io100", "fsync io101", "write 63+1 io102", "fsync io103")
	h.crashLanding()
	if !bytes.Equal(h.read(63, 1), make([]byte, core.BlockSize)) {
		t.Fatal("the copy is not the zeros format wrote over it")
	}
	res := h.reopen()
	h.wantLSNs(res, nil)
	if res.durable != 0 || h.log.Superblock() != newSB {
		t.Fatalf("recovered LSN %d of %+v", res.durable, h.log.Superblock())
	}
	h.wantSuperblockAt(0, newSB)
	h.wantSuperblockAt(63, newSB)
	if free := disklog.FreeSegments(h.log); free != int(h.geo.SegmentCount)-1 {
		t.Fatalf("%d segments free, want every one of the old log's", free)
	}
}

func TestSuperblockCopyWithAnImpossibleGeometryIsNotUsed(t *testing.T) {
	geo, err := disklog.GeometryFor(gib)
	if err != nil {
		t.Fatal(err)
	}
	oversized := geo
	oversized.SegmentCount *= 2
	displaced := disklog.Geometry{SegmentBlocks: geo.SegmentBlocks / 2, SegmentCount: geo.SegmentCount * 2}
	if displaced.DiskBlocks() != geo.DiskBlocks() || displaced.SuperblockCopyLBA() == geo.SuperblockCopyLBA() {
		t.Fatalf("geometry %+v does not fill the disk with its copy elsewhere", displaced)
	}
	put := func(h *harness, lba core.LBA, geo disklog.Geometry) {
		b, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID, Geometry: geo})
		if err != nil {
			t.Fatal(err)
		}
		h.disk.Put(lba, b)
	}
	cases := []struct {
		name   string
		damage func(h *harness)
	}{
		{"a damaged block 0 and a copy claiming more blocks than the disk", func(h *harness) {
			h.disk.FlipBit(0, 17, 1)
			put(h, 63, oversized)
		}},
		{"block 0 and the copy both claiming more blocks than the disk", func(h *harness) {
			put(h, 0, oversized)
			put(h, 63, oversized)
		}},
		{"a damaged block 0 and a copy not where its geometry puts it", func(h *harness) {
			h.disk.FlipBit(0, 17, 1)
			put(h, 63, displaced)
		}},
		{"block 0 claiming more blocks than the disk and a copy not where its geometry puts it", func(h *harness) {
			put(h, 0, oversized)
			put(h, 63, displaced)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(2)
			c.damage(h)
			res := h.recover(disklog.ModeOpen)
			if !errors.Is(res.err, disklog.ErrUnrecognized) {
				t.Fatalf("recovery: %v, want Unrecognized", res.err)
			}
			if i := slices.IndexFunc(res.trace, func(s string) bool { return !strings.HasPrefix(s, "read ") }); i >= 0 {
				t.Fatalf("recovery sent %q", res.trace[i])
			}
		})
	}
}

func TestSuperblockCopyRestoresABlock0ClaimingMoreBlocksThanTheDisk(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	want := h.log.Superblock()
	oversized := want
	oversized.SegmentCount *= 2
	b, err := disklog.AppendSuperblock(nil, oversized)
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(0, b)
	res, trace := superblockTrace(h.reopen())
	if wantTrace := []string{"read 0+1 io100", "read 63+1 io101", "write 0+1 io102", "fsync io103", "read 64+2 io104"}; !slices.Equal(trace, wantTrace) {
		t.Fatalf("trace %q, want %q", trace, wantTrace)
	}
	h.wantLSNs(res, lsnRange(1, 2))
	h.wantSuperblockAt(0, want)
}

func (h *harness) wantOnlyReads(res *recovered) {
	h.t.Helper()
	if i := slices.IndexFunc(res.trace, func(s string) bool { return !strings.HasPrefix(s, "read ") }); i >= 0 {
		h.t.Fatalf("recovery sent %q", res.trace[i])
	}
}

func TestAResizedDiskWithBlock0ZeroedIsNeverCalledBlank(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		resized uint64
		want    error
	}{
		{"grown, its copy where a smaller disk's is", 2 * gib / core.BlockSize, disklog.ErrCopyOnly},
		{"shrunk below its log", gib / 2 / core.BlockSize, disklog.ErrUnrecognized},
		{"shrunk below any geometry", 12, disklog.ErrUnrecognized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(2)
			want := h.log.Superblock()
			if c.resized < uint64(want.SuperblockCopyLBA())+1 {
				b, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID, Geometry: disklog.Geometry{SegmentBlocks: 4, SegmentCount: 16}})
				if err != nil {
					t.Fatal(err)
				}
				h.disk.Put(3, b)
			}
			h.disk.Put(0, make([]byte, core.BlockSize))
			h.resized = c.resized
			res := h.recover(disklog.ModeOpen)
			if !errors.Is(res.err, c.want) {
				t.Fatalf("recovery: %v, want %v", res.err, c.want)
			}
			if co := (*disklog.CopyOnlyError)(nil); errors.As(res.err, &co) && co.Copy != want {
				t.Fatalf("copy %+v, want %+v", co.Copy, want)
			}
			h.wantOnlyReads(res)
		})
	}
}

func TestSuperblockCopyOnAGrownDiskRestoresADamagedBlock0(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	want := h.log.Superblock()
	h.disk.FlipBit(0, 17, 0x04)
	h.resized = 2 * gib / core.BlockSize
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 2))
	h.wantSuperblockAt(0, want)
}

func TestTwoSuperblockCopiesAreNeverChosenBetween(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	stale, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID + 1, Geometry: disklog.Geometry{SegmentBlocks: 32, SegmentCount: 8192}})
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(31, stale)
	h.disk.FlipBit(0, 17, 0x04)
	h.resized = 2 * gib / core.BlockSize
	res := h.recover(disklog.ModeOpen)
	if !errors.Is(res.err, disklog.ErrUnrecognized) {
		t.Fatalf("recovery: %v, want Unrecognized", res.err)
	}
	h.wantOnlyReads(res)
}

func TestASuperblockOfAnotherFormatVersionSaysSo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		damage func(h *harness)
	}{
		{"block 0 and the copy", func(h *harness) {
			h.disk.FlipBit(0, 8, 2)
			h.disk.FlipBit(63, 8, 2)
		}},
		{"block 0, the copy zeros", func(h *harness) {
			h.disk.FlipBit(0, 8, 2)
			h.disk.Put(63, make([]byte, core.BlockSize))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			c.damage(h)
			res := h.recover(disklog.ModeOpen)
			if !errors.Is(res.err, disklog.ErrBadVersion) {
				t.Fatalf("recovery: %v, want ErrBadVersion", res.err)
			}
			h.wantOnlyReads(res)
		})
	}
}

// Block 0 and the copy where the current size puts it both damaged (this format's magic, bad
// checksum), and an older format's valid copy elsewhere: recovery has no way to tell the damaged
// copy is not the live one, so it must not write the older copy over block 0.
func TestADamagedCopyWhereTheSizePutsItIsNeverPassedOverForAnotherPlacesCopy(t *testing.T) {
	h := formatted(t, 2*gib, testConfig(0))
	h.twoBlockWrites(2)
	stale, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID + 1, Geometry: disklog.Geometry{SegmentBlocks: 64, SegmentCount: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(63, stale)
	h.disk.FlipBit(0, 17, 0x04)
	h.disk.FlipBit(h.log.Superblock().SuperblockCopyLBA(), 17, 0x04)
	res := h.recover(disklog.ModeOpen)
	if !errors.Is(res.err, disklog.ErrUnrecognized) {
		t.Fatalf("recovery: %v, want Unrecognized; trace %q", res.err, res.trace[:min(16, len(res.trace))])
	}
	h.wantOnlyReads(res)
}

// A disk shrunk so its superblock copy sits past the device's new end, with block 0 zeroed, still
// holds its log below the end and all of it once grown back: recovery must not call it blank.
func TestAShrunkDiskWhoseCopyIsPastItsEndIsNeverCalledBlank(t *testing.T) {
	for _, c := range []struct {
		name          string
		formatBytes   uint64
		resizedBlocks uint64
	}{
		{"1 GiB to 128 KiB", gib, 32},
		{"256 GiB to 32 MiB", 256 * gib, 32 << 20 / core.BlockSize},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, c.formatBytes, testConfig(0))
			h.twoBlockWrites(2)
			copyLBA := h.log.Superblock().SuperblockCopyLBA()
			h.disk.Put(0, make([]byte, core.BlockSize))
			h.resized = c.resizedBlocks
			if res := h.recover(disklog.ModeOpen); errors.Is(res.err, disklog.ErrNotFormatted) {
				t.Fatalf("recovery: %v, its log's copy at LBA %d past the end", res.err, copyLBA)
			}
		})
	}
}

// A disk holding two valid copies, an older format's where the current size puts it and the live
// log's elsewhere, with block 0 damaged: the two are never chosen between.
func TestAStaleCopyWhereTheSizePutsItIsNeverChosenOverAnother(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	stale, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID + 1, Geometry: disklog.Geometry{SegmentBlocks: 128, SegmentCount: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(127, stale)
	h.disk.FlipBit(0, 17, 0x04)
	h.resized = 2 * gib / core.BlockSize
	res := h.recover(disklog.ModeOpen)
	if !errors.Is(res.err, disklog.ErrUnrecognized) {
		t.Fatalf("recovery: %v, want Unrecognized; trace %q", res.err, res.trace[:min(16, len(res.trace))])
	}
	h.wantOnlyReads(res)
}

// A device shrunk below its copy's place keeps a valid block 0 claiming more blocks than the device: with an older
// format's valid copy at a smaller place still inside, recovery must not write that copy over the live block 0, or
// growing the device back opens the older log.
func TestAShrunkDisksLiveBlock0IsNeverWrittenOverWithAnOlderCopy(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	live := h.read(0, 1)
	stale, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: testLogID + 1, Geometry: disklog.Geometry{SegmentBlocks: 4, SegmentCount: 8}})
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(3, stale)
	h.resized = 32
	res := h.recover(disklog.ModeOpen)
	if res.err == nil || !bytes.Equal(h.read(0, 1), live) {
		t.Fatalf("recovery: %v, block 0 rewritten %v; trace %q", res.err, !bytes.Equal(h.read(0, 1), live), res.trace[:min(12, len(res.trace))])
	}
	h.wantOnlyReads(res)
}
