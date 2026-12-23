package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A synced write on a file whose earlier loss no fsync reported, by the way it is made.
func TestReview452BesideAnUnreportedLoss(t *testing.T) {
	for _, tc := range []struct {
		name  string
		open  uint32
		flags uint32
		fsync bool
	}{
		{"O_DSYNC open, buffered: WRITE and FSYNC", 2 | openDsync, openDsync, true},
		{"O_DSYNC open, O_DIRECT by a ring: WRITE alone", 2 | openDsync | 0o40000, openDsync | 0o40000, false},
		{"plain open, RWF_DSYNC", 2, openDsync, false},
	} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 8192)))
		h.ok(h.datasync(ino, fh))
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		h.successor(h.m.Handles(nil), nil)
		o, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: tc.open})))
		w, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: o.Fh, Offset: 4096, Size: 4096, Data: words(2, 4096, 4096), Flags: tc.flags}))
		s := int32(0)
		if tc.fsync && o.Flags&fuseproto.OpenDirectIO == 0 {
			s, _ = h.reply(h.datasync(ino, o.Fh))
		}
		n, _ := h.reply(h.datasync(ino, o.Fh))
		old, _ := h.reply(h.datasync(ino, fh))
		t.Logf("%-46s direct handle %t: WRITE %d, its FSYNC %d; the next fsync here %d, through the old handle %d", tc.name, o.Flags&fuseproto.OpenDirectIO != 0, w, s, n, old)
	}
}
