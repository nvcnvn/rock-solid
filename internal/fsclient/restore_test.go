package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// exported is every pair of the mount's shard, as a metadata export holds them.
func (h *mount) exported() []meta.KV {
	var kvs []meta.KV
	for _, kv := range h.scanNow(Read{Start: []byte{meta.SpaceVolume}, End: []byte{0xff}, Limit: 1 << 30}) {
		kvs = append(kvs, meta.KV{Key: slices.Clone(kv.Key), Value: slices.Clone(kv.Value)})
	}
	return kvs
}

// restored replaces the shard with export's, as `meta restore` loads it in generation gen; the
// chunks stay as they are.
func (h *mount) restored(export []meta.KV, gen uint64) {
	h.t.Helper()
	s, err := meta.NewState(lsm.Config{MaxPiece: 64 << 10}, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	h.s = s
	for _, kv := range export {
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(kv.Key, meta.RestoreValue(kv.Key, kv.Value, gen))}})
	}
}

// Files written after an export, in the root and in a directory made after it, are lost by a
// restore and their chunks stay. A file made after the restore, by a daemon started again or by one
// that ran on with numbers in hand, and extended without a write, reads zeros over its whole size;
// a file of the export reads its bytes, and one unlinked and purged since reads zeros or its own.
func TestAFileMadeAfterARestoreReadsNoLostFilesBytes(t *testing.T) {
	const size, files = 8192, 70
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newMount(t, Config{})
			secret := bytes.Repeat([]byte{0xa5}, size)
			kept, fh := h.create(meta.RootInode, "kept")
			h.ok(h.write(kept, fh, 0, bytes.Repeat([]byte{1}, size)))
			h.ok(h.sync(fuseproto.OpFsync, kept, fh))
			gone, fh := h.create(meta.RootInode, "gone")
			h.ok(h.write(gone, fh, 0, bytes.Repeat([]byte{2}, size)))
			h.ok(h.sync(fuseproto.OpFsync, gone, fh))
			export := h.exported()

			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("gone")}))
			delete(h.data, gone)
			lost := map[uint64]bool{}
			work := func(what string, data []byte) {
				d := h.mkdir(meta.RootInode, what)
				lost[d] = data != nil
				for i := range files {
					for _, dir := range []uint64{meta.RootInode, d} {
						ino, fh := h.create(dir, fmt.Sprint(what, i))
						if data != nil {
							h.ok(h.write(ino, fh, 0, data))
							h.ok(h.sync(fuseproto.OpFsync, ino, fh))
							lost[ino] = true
							continue
						}
						h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Fh: fh, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
						if got := h.read(ino, fh, 0, size); lost[ino] || !bytes.Equal(got, make([]byte, size)) {
							t.Fatalf("%s%d has inode %#x, a lost file's: %v; it reads %x, want zeros", what, i, ino, lost[ino], got[:8])
						}
					}
				}
			}
			work("lost", secret)
			for gen := uint64(1); gen <= 2; gen++ {
				h.restored(export, gen)
				if restart {
					h.restart()
				}
				work(fmt.Sprint("new", gen), nil)
				work(fmt.Sprint("lost", gen), secret)
			}
			h.restart()
			for ino, own := range map[uint64]byte{kept: 1, gone: 2} {
				got := h.read(ino, h.open(ino).Fh, 0, size)
				if len(got) != size || slices.ContainsFunc(got, func(b byte) bool { return b != own && (ino == kept || b != 0) }) {
					t.Fatalf("inode %#x reads %x after the restore", ino, got[:8])
				}
			}
		})
	}
}
