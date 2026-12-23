package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Another node gives the file a second name; this node, whose attributes of the file are from before,
// removes the first. The file lives on, so its loss must too.
func TestReviewALossOutlivesANameAnotherNodeKept(t *testing.T) {
	for name, look := range map[string]bool{"attributes old": false, "looked up again": true} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.lookup(meta.RootInode, "f")
			h.crash()
			h.close(ino, fh, EIO)
			h.lookup(meta.RootInode, "f")
			b := otherNode(h)
			b.lookup(meta.RootInode, "f")
			b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}))
			if look {
				h.lookup(meta.RootInode, "f")
			}
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
			h.lookup(meta.RootInode, "g")
			h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
		})
	}
}
