package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A truncate to the size the daemon last read still truncates what another node appended and
// closed since.
func TestATruncateToTheSizeHeldCutsAnotherNodesClosedAppend(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	other.ok(other.write(ino, ofh, 64, words(2, 64, 64)))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))

	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Fh: fh,
		Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 64}}))
	if got := other.getattrSize(ino); got != 64 {
		t.Errorf("the file is %d bytes after a truncate to 64 returned", got)
	}
}
