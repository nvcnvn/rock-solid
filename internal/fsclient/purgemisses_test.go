package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A file with a synced write is unlinked while open and cut to 0, as the kernel cuts it itself after a direct write
// that failed: it holds no chunk then. The purge frees the chunk, the last handle closes and the file goes, with no
// second purge entry as it holds no chunk. The purges missed no chunk. They did miss one that a write reached after
// the cut without raising the allocation again, whether or not the file is still there.
func TestAChunkATruncateCutIsPurgedBeforeTheFileGoes(t *testing.T) {
	for _, late := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		wrote, freed := map[uint64]map[uint64]bool{ino: {0: true}}, map[uint64]meta.Purge{}
		h.ok(h.write(ino, fh, 0, []byte("part")))
		h.ok(h.datasync(ino, fh))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh}}))
		if a := h.attr(ino); a.Size != 0 || a.Holds(0, 0) {
			t.Fatalf("setup: the truncate left %+v", a)
		}
		check := func(when string, want bool) {
			t.Helper()
			if err := purgeMisses(h.s.Scan, wrote, freed); (err == nil) != want {
				t.Errorf("late write %t, %s: %v", late, when, err)
			}
		}
		check("the purge pending", true)
		if err := notePurges(h.s.Scan, true, wrote, freed); err != nil {
			t.Fatal(err)
		}
		h.purgeNow(ino)
		if late {
			wrote[ino][0] = true
		}
		check("purged", !late)
		h.ok(h.release(ino, fh))
		h.free(ino)
		check("the file gone", !late)
	}
}

// A replica that has yet to apply the write after a cut says nothing of the cut's chunks: the write's chunk stays one
// to look for.
func TestAStateBehindAnotherNotesNoCut(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, core.ChunkSize)))
	h.ok(h.datasync(ino, fh))
	h.resize(ino, 0)
	wrote := map[uint64]map[uint64]bool{ino: {0: true}}
	for _, newest := range []bool{false, true} {
		if err := notePurges(h.s.Scan, newest, wrote, nil); err != nil {
			t.Fatal(err)
		}
		if wrote[ino][0] == newest {
			t.Errorf("newest %t: the chunk is one to look for: %t", newest, wrote[ino][0])
		}
	}
}
