package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// finish answers everything h holds and serves it from then on.
func (h *mount) finish() {
	h.held = false
	for len(h.reads)+len(h.sent)+len(h.chunks) > 0 {
		h.settle()
		cs := h.chunks
		h.chunks = nil
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
}

// Two nodes whose scans both find a file unlocked, neither's Txn applied yet, do not both get its lock.
func TestTwoNodesWhoseScansFoundNoKeyDoNotBothGetTheLock(t *testing.T) {
	for _, flock := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		h.held, b.held = true, true
		u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock))
		v := b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, flock))
		for _, n := range []*mount{h, b} {
			for len(n.sent) == 0 {
				rd := n.reads[0]
				n.reads = n.reads[1:]
				n.answerRead(rd)
				n.serve()
			}
		}
		h.finish()
		b.finish()
		h.ok(u)
		b.errno(v, EAGAIN)
	}
}

// A lock released while the node's fsync is in flight carries the write acknowledged since the
// fsync was sent, buffered or not, to the next holder on another node; and of a file's two locks,
// fcntl's and flock's, each release carries what was written before it.
func TestEachReleaseCarriesTheWritesMadeSinceACommitInFlight(t *testing.T) {
	for name, cfg := range map[string]Config{"write through": {}, "write back": {Grants: granted(0, 8), WriteBack: 1 << 20}} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, cfg)
			ino, fh := h.create(meta.RootInode, "f")
			b := otherNode(h)
			bfh := b.open(ino).Fh
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, true)))
			want := ""
			for i, flock := range []bool{false, true} {
				h.ok(h.write(ino, fh, uint64(len(want)), []byte("1111")))
				h.held = true
				sync := h.sync(fuseproto.OpFsync, ino, fh)
				for len(h.sent) == 0 {
					c := h.chunks[0]
					h.chunks = h.chunks[1:]
					h.answerChunk(c)
					h.serve()
				}
				w := h.write(ino, fh, uint64(len(want)+4), []byte("2222"))
				for len(h.chunks) > 0 {
					c := h.chunks[0]
					h.chunks = h.chunks[1:]
					h.answerChunk(c)
					h.serve()
				}
				want += "11112222"
				u := h.send(lk(fuseproto.OpSetlk, ino, fh, uint64(1+i), 0, wholeFile, fuseproto.LockUnlock, flock))
				h.finish()
				h.ok(sync)
				h.ok(w)
				h.ok(u)
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockRead, flock)))
				if got := b.read(ino, bfh, 0, 64); string(got) != want {
					t.Fatalf("flock %v: the next holder reads %q, want %q", flock, got, want)
				}
			}
		})
	}
}
