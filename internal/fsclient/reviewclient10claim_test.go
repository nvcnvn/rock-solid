package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Review: a node's own truncate leaves its claim at the size cut to, though its Txn committed that size, so another
// node's lower cut finds the node showing its own again. The recall model ends the claim (trace recall-truncate-19-3).
func TestReviewANodesOwnTruncateEndsItsClaim(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.resize(ino, 6000)
	claim := h.m.node(ino).written
	otherNode(h).resize(ino, 1000)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	n := h.m.node(ino)
	t.Logf("claim %d after its own cut to 6000; after another's to 1000 it holds size %d and shows %d", claim, n.attr.Size, shown(n).Size)
	if s := shown(n).Size; s != 1000 {
		t.Errorf("shows %d", s)
	}
	t.Logf("a read at 1000 gives %d bytes", len(h.read(ino, h.open(ino).Fh, 1000, 8192)))
}
