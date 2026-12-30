package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestAReadStoppedShortOfAChunkLostUnheardIsCut: seed 43234391526 (#263) reads 65136 bytes at 12578000; chunk 3, from
// 12582912, is unfound at a version a wipe took and no write was answered with, so its READ fails EIO and the kernel
// returns the 4912 bytes before it, which the run excuses as it excuses that EIO; not when the kernel did not stop the
// read at a failure, nor when the bytes it did not read are in no chunk lost unheard.
func TestAReadStoppedShortOfAChunkLostUnheardIsCut(t *testing.T) {
	op := sim.Op{Input: [sim.OpWords]uint64{sim.FileRead, 12578000, 65136}, Output: [sim.OpWords]uint64{0, 4912}, Done: true}
	chunk3 := func(off, n uint64) bool { return off == 3*core.ChunkSize && n == 65136-4912 }
	if !cutShort(op, false, true, chunk3) {
		t.Error("a read stopped short of a chunk lost unheard is not cut")
	}
	if cutShort(op, false, false, chunk3) {
		t.Error("cut a read short with no failed READ")
	}
	if cutShort(op, false, true, func(uint64, uint64) bool { return false }) {
		t.Error("cut a read stopped short of a chunk not lost")
	}
	if !cutShort(op, true, false, func(uint64, uint64) bool { return false }) {
		t.Error("a read short under a new session is not cut")
	}
}

// A read that the kernel stopped at a READ of a file that lost writes is excused while the mount holds the loss, as its
// EIO is when no byte came before it, and not once an fsync reported the loss.
func TestAReadStoppedShortByALossHeldIsCut(t *testing.T) {
	w := newWbRun(t, 1)
	pr := w.procs[0]
	pr.ino, pr.openAt = 5, 200
	w.takenAt = []core.Tick{1, 100}
	w.lossIn = map[uint64][][2]core.Tick{5: {{250, 300}}, 6: {{100, 0}}}
	for _, c := range []struct {
		invoke, complete core.Tick
		stopped, want    bool
	}{{240, 260, true, true}, {240, 260, false, false}, {301, 310, true, false}} {
		op := sim.Op{Input: [sim.OpWords]uint64{sim.FileRead | 5<<8, 0, 65536}, Output: [sim.OpWords]uint64{0, 4096}, Invoke: c.invoke, Complete: c.complete, Done: true}
		if got := pr.cut(op, c.stopped); got != c.want {
			t.Errorf("a read from %d to %d, stopped at a failed READ: %v, is cut: %v, want %v", c.invoke, c.complete, c.stopped, got, c.want)
		}
	}
}

// TestLostUnheardExcusesOnlyAWipedUnacknowledgedVersion: seed 171798692198's read of chunk {1 2 2}, kept at 1.227 after
// a wipe took its only copy and no write was answered with it, is excused; the same read with a disk still holding
// 1.227, or with 1.227 acknowledged, or with no disk wiped, is not.
func TestLostUnheardExcusesOnlyAWipedUnacknowledgedVersion(t *testing.T) {
	c := core.ChunkID{Volume: 1, Inode: 2, Index: 2}
	kept := chunkstore.ChunkVersion{Chunk: c, Version: 1<<32 | 227}
	older := map[chunkstore.ChunkVersion]bool{{Chunk: c, Version: 1<<32 | 226}: true}
	whole := []uint64{0, 0, 1<<32 | 226, 0}
	if !lostUnheard(kept, true, whole, older) {
		t.Error("the wiped, unacknowledged kept version is not excused")
	}
	if lostUnheard(kept, true, []uint64{0, 1<<32 | 227, 1<<32 | 226, 0}, older) {
		t.Error("excused while a disk still holds the kept version")
	}
	if lostUnheard(kept, true, whole, map[chunkstore.ChunkVersion]bool{kept: true}) {
		t.Error("excused an acknowledged version")
	}
	if lostUnheard(kept, false, whole, older) {
		t.Error("excused with no disk wiped")
	}
}

// TestLostUnheardDoesNotExcuseAKeptVersionBelowAnAcknowledgedOne: a primary that kept 1.126, not acknowledged, unfound
// after a wipe, while 1.127 of the same chunk was acknowledged and no disk holds it, has lost an acknowledged write; a
// read of it failing EIO, or stopped short by the kernel at that EIO, is not #226's loss of a version no one heard.
func TestLostUnheardDoesNotExcuseAKeptVersionBelowAnAcknowledgedOne(t *testing.T) {
	c := core.ChunkID{Volume: 1, Inode: 2, Index: 3}
	kept := chunkstore.ChunkVersion{Chunk: c, Version: 1<<32 | 126}
	acked := map[chunkstore.ChunkVersion]bool{{Chunk: c, Version: 1<<32 | 127}: true}
	if lostUnheard(kept, true, []uint64{0, 0, 1<<32 | 125, 0}, acked) {
		t.Error("excused a kept version below an acknowledged version no disk holds")
	}
}

// Disks 3 and 4 acknowledged 1.198 of a chunk and disk 4 alone logged 1.199, so peering kept 1.198 and listed disk 4 for
// it. Disk 3 is wiped before the refill: the chunk is unfound, and a read of it fails EIO, though disk 4 holds
// every acknowledged byte under 1.199. The read is excused; not when a disk could serve the kept version, when an
// acknowledged write is newer than any copy, or when no disk was wiped.
func TestAChunkLeftOnlyUnderAWriteTakenBackIsExcused(t *testing.T) {
	const kept, over = 1<<32 | 198, 1<<32 | 199
	c := core.ChunkID{Volume: 1, Inode: 2}
	for _, tc := range []struct {
		name   string
		wiped  bool
		copies []heldCopy
		acked  uint64
		want   bool
	}{
		{"the seed's", true, []heldCopy{{over, kept}, {}, {}}, kept, true},
		{"kept, and never acknowledged", true, []heldCopy{{over, kept}, {}}, kept - 1, true},
		{"no disk wiped", false, []heldCopy{{over, kept}, {}}, kept, false},
		{"a clean copy left", true, []heldCopy{{over, kept}, {kept, 0}}, kept, false},
		{"a listed disk with the kept version whole", true, []heldCopy{{kept, kept}, {}}, kept, false},
		{"a later version on no list", true, []heldCopy{{over, 0}, {}}, kept, false},
		{"a later version listed for another", true, []heldCopy{{over, over}, {}}, kept, false},
		{"a newer write acknowledged", true, []heldCopy{{over, kept}, {}}, over + 1, false},
		{"an acknowledged write taken back, whole on two disks", true, []heldCopy{{over, kept}, {over, kept}, {}}, over, false},
		{"only an older copy", true, []heldCopy{{kept - 1, kept}, {}}, kept, false},
	} {
		acked := map[chunkstore.ChunkVersion]bool{{Chunk: c, Version: tc.acked}: true, {Chunk: core.ChunkID{Volume: 1, Inode: 3}, Version: over + 9}: true}
		if got := underTakenBack(chunkstore.ChunkVersion{Chunk: c, Version: kept}, tc.wiped, tc.copies, acked); got != tc.want {
			t.Errorf("%s: excused %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A read fails EIO for its attribute request only if its node resumed from a stop during it (#650), and nothing else does.
func TestAWriteBackReadFailsForItsAttributesOnlyOverAResume(t *testing.T) {
	w := newWbRun(t, 1)
	pr := w.procs[0]
	pr.ino, pr.openAt = 5, 50
	w.takenAt, w.woke = []core.Tick{1}, []core.Tick{300}
	for _, c := range []struct {
		name             string
		kind             uint64
		invoke, complete core.Tick
		attrErrno        int32
		dropped, want    bool
	}{
		{"over the resume", sim.FileRead, 100, 500, int32(fsclient.EIO), true, true},
		{"its file's attributes kept", sim.FileRead, 100, 500, int32(fsclient.EIO), false, false},
		{"its attributes came", sim.FileRead, 100, 500, 0, true, false},
		{"begun after it", sim.FileRead, 301, 500, int32(fsclient.EIO), true, false},
		{"ended before it", sim.FileRead, 100, 299, int32(fsclient.EIO), true, false},
		{"a write", sim.FileWrite, 100, 500, int32(fsclient.EIO), true, false},
	} {
		pr.p.Errno, pr.p.AttrErrno, pr.p.AttrDropped = int32(fsclient.EIO), c.attrErrno, c.dropped
		op := sim.Op{Input: [sim.OpWords]uint64{c.kind | 5<<8, 0, 4096}, Invoke: c.invoke, Complete: c.complete, Done: true}
		if got := pr.excused(op, c.kind); got != c.want {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.want)
		}
	}
}
