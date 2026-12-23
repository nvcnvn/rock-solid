package fsclient

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What losses of many files cost: adopting them, a read and an open beside them, and one more state.
func TestReviewWhatManyLossesCost(t *testing.T) {
	for _, n := range []int{0, 1000, 65536, 100000} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "clean")
		h.ok(h.write(ino, fh, 0, []byte("old")))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		hs := make([]Handle, n)
		for i := range hs {
			hs[i] = Handle{Fh: uint64(1<<32 + i), Ino: uint64(1<<32 + i), Open: uint64(2 * (i + 1)), Lost: true}
		}
		at := time.Now()
		for _, a := range hs {
			h.m.lose(a.Ino, EIO)
		}
		lose := time.Since(at)
		at = time.Now()
		const reads = 200
		for range reads {
			h.m.unreadable(ino)
		}
		read := time.Since(at) / reads
		at = time.Now()
		ls := h.m.Unreported(nil)
		t.Logf("%6d losses: noting them all %v; the scan each READ of a clean file makes %v; listing them for a state write %v, %d bytes of state", n, lose, read, time.Since(at), 16*len(ls))
	}
}

// The handles of a crash that lost n files, all told by an FSYNC but for the writer: Unreported looks each up.
func TestReviewWhatManyToldLossesCost(t *testing.T) {
	for _, n := range []int{1000, 5000, 20000} {
		h := newMount(t, Config{})
		for i := range n {
			ino, fh := uint64(1<<32+i), uint64(1<<32+i)
			h.m.node(ino)
			h.m.handles[fh] = &handle{ino: ino, file: true, session: h.m.cfg.Session, lost: EIO}
			h.m.files = append(h.m.files, fh)
		}
		at := time.Now()
		ls := h.m.Unreported(nil)
		t.Logf("%6d files reported with a writer yet to be told: one state write lists them in %v (%d entries)", n, time.Since(at), len(ls))
	}
}
