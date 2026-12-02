package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A read of a block whose record header the store kept issues one disk read, its data, and still
// checks the block against the header's checksum.
func TestAReadOfAKeptHeadersBlockIssuesOneDiskRead(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HeaderCache = 8
	h := newHarness(t, cfg)
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 0x11), 0))
	reads := 0
	h.onStep = func(_ int, a *core.Action) {
		if a.Kind == core.ActDiskRead {
			reads++
		}
	}
	for _, want := range []int{2, 1} {
		reads = 0
		h.sync(h.read(chunkC, 0, core.BlockSize))
		if reads != want {
			t.Fatalf("a read issued %d disk reads, want %d", reads, want)
		}
	}
	h.inv.Off(invReads)
	h.disk.FlipBit(liveLBA(t, h, chunkC, 0), 3000, 0x10)
	id := h.read(chunkC, 0, core.BlockSize)
	h.settle()
	if err := h.reply(id).Err; !errors.Is(err, disklog.ErrBadChecksum) {
		t.Fatalf("a read of a rotted block with its header kept: %v", err)
	}
}

// A store whose pool cannot hold its header cache turns the cache off, once, and says so: its
// reads go on reading their headers from the disk.
func TestAHeaderCacheThePoolCannotHoldIsOff(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HeaderCache = 1 << 20
	h := newHarness(t, cfg)
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 0x11), 0))
	h.sync(h.read(chunkC, 0, core.BlockSize))
	if n := h.s.HeaderCache(); n != 0 {
		t.Fatalf("the store reports a header cache of %d blocks", n)
	}
}

// A segment the cleaner frees drops the record headers kept from it: once the segment holds new
// records, no kept header differs from what the disk holds at its LBA.
func TestFreeingASegmentDropsTheHeadersKeptFromIt(t *testing.T) {
	t.Parallel()
	cfg := cleanConfig()
	cfg.HeaderCache = 64
	h := primedWith(t, cfg)
	h.freeEmpty()
	x, c, b := uint32(0), chunk(1), uint16(0)
	for _, v := range h.s.chooseVictims() {
		lo, hi := cleanGeo.LBA(v, 0), cleanGeo.LBA(v+1, 0)
		for b = range uint16(64) {
			if e, ok := h.s.Index().Lookup(testPool, c, b); ok && e.BlockLBA(b) >= lo && e.BlockLBA(b) < hi && e.Header >= lo {
				x = v
				break
			}
		}
		if x != 0 {
			break
		}
	}
	if x == 0 {
		t.Fatal("no victim holds a block of chunk 1")
	}
	e, _ := h.s.Index().Lookup(testPool, c, b)
	h.sync(h.read(c, uint32(b)*core.BlockSize, core.BlockSize))
	if h.s.kept(e.Header) < 0 {
		t.Fatal("the read kept no header")
	}
	seq, hdr := h.seqOf[x], string(h.disk.Read(e.Header, 1))
	h.s.cfg.CleanFree = 100
	h.s.cl.tried = false
	r := core.NewRand(3)
	reused := func() bool { return h.seqOf[x] != seq && string(h.disk.Read(e.Header, 1)) != hdr }
	for i := 0; !reused() && i < 2000; i++ {
		overwrite(h, r, []core.ChunkID{chunk(3)}, 64)
	}
	if !reused() {
		t.Fatalf("segment %d was not reused over the kept header at %d", x, e.Header)
	}
	for k, lba := range h.s.hdrs {
		if lba != 0 && string(h.disk.Read(lba, 1)) != string(h.pool.Bytes(h.s.hdrBuf)[k*core.BlockSize:][:core.BlockSize]) {
			t.Fatalf("the header kept for LBA %d is not what the disk holds there", lba)
		}
	}
}
