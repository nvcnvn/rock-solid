package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A client that extended, truncated or moved a restored file after the export, and comes back
// under a new session without having dropped what it cached, writes it as a client started now
// would: the size and the allocation the shard holds cover its write.
func TestAClientFromBeforeARestoreReadsWhatItCachedAgain(t *testing.T) {
	const mib = 1 << 20
	for _, size := range []uint64{0, 4096, 9 * mib} {
		for _, later := range []uint64{0, 4096, 5 * mib, 20 * mib} {
			for _, at := range []uint64{0, 6 * mib, 17 * mib} {
				h := newMount(t, Config{})
				dir := h.mkdir(meta.RootInode, "dir")
				other := h.mkdir(meta.RootInode, "other")
				kept, fh := h.create(dir, "kept")
				trunc := func(n uint64) {
					h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: kept, Fh: fh, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: n}}))
				}
				trunc(size)
				export := h.exported()
				trunc(later)
				if later > 0 {
					h.ok(h.write(kept, fh, later-4096, make([]byte, 4096)))
					h.ok(h.sync(fuseproto.OpFsync, kept, fh))
				}
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: dir, Name: []byte("kept"), NewDir: other, NewName: []byte("kept")}))
				h.restored(export, 1)
				h.m.SetSession(8, &h.out)
				h.serve()
				nfh := h.open(kept).Fh
				if got := h.getattrSize(kept); got != size {
					t.Errorf("size %d later %d: the client shows size %d", size, later, got)
				}
				h.ok(h.write(kept, nfh, at, make([]byte, 4096)))
				h.ok(h.sync(fuseproto.OpFsync, kept, nfh))
				a := h.attr(kept)
				if want := max(size, at+4096); a.Size != want || a.AllocEnd < meta.Chunks(at+4096) {
					t.Errorf("size %d, later %d, written at %d: the shard holds size %d and allocation end %d", size, later, at, a.Size, a.AllocEnd)
				}
				if got := h.lookup(dir, "kept"); h.entry(got).NodeID != kept {
					t.Errorf("dir/kept does not name the file")
				}
				h.errno(h.lookup(other, "kept"), ENOENT)
				h.create(dir, "new")
			}
		}
	}
}
