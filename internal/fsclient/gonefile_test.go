package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A file with no name left is freed at its owner once the node's session is fenced, before the node hears of the
// fence (issue #504):
//   - two processes keep f open, one writes it, and the last name goes;
//   - the owner frees f with the session's opens;
//   - a process calls fsync or close.
//
// Writes acknowledged since the last commit are lost, so each handle open on f is told so once, by EIO. With none
// since, nothing is lost, and the calls succeed.
func TestASyncOfAFreedFileReportsTheWritesLostWithIt(t *testing.T) {
	for name, op := range map[string]fuseproto.Opcode{"fsync": fuseproto.OpFsync, "close": fuseproto.OpFlush} {
		for _, c := range []struct {
			name    string
			commits bool
			want    fuseproto.Errno
		}{{"written since the last commit", false, EIO}, {"committed", true, 0}} {
			t.Run(name+", "+c.name, func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				other := h.open(ino).Fh
				h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
				if c.commits {
					h.ok(h.datasync(ino, fh))
				}
				h.free(ino)
				for _, at := range []uint64{fh, other} {
					h.errno(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: at}), c.want)
					h.errno(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: at}), 0)
				}
			})
		}
	}
}

// A process that ends with writes to such a file and no close to report them leaves the loss for the mount to count.
func TestAReleaseOfAFreedFileCountsTheWritesLostWithIt(t *testing.T) {
	for _, commits := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		if commits {
			h.ok(h.datasync(ino, fh))
		}
		h.free(ino)
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 1}))
		if lost := len(h.m.losses) != 0; lost == commits || h.m.Pending() != 0 {
			t.Errorf("committed before %v: a loss counted %v, %d requests in hand", commits, lost, h.m.Pending())
		}
	}
}

// free deletes ino's attributes, as its owner does once it counts no open of it.
func (h *mount) free(ino uint64) {
	h.t.Helper()
	if r := h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, ino, meta.InodeAttr, nil))}}); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}
