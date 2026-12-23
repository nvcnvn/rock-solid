package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// f and g are links of one file, so mv f g changes nothing, but another node saves over g, or over f, before the
// Txn: the mv then moves f over the new g, or the new f over g. No test of the branch fails when
// (*FS).Rename's check of the target is taken out for two names of one inode.
func TestReview476ARenameOntoAnotherLinkOfTheFileSeesTheNameReplaced(t *testing.T) {
	for _, over := range []string{"g", "f"} {
		t.Run(over, func(t *testing.T) {
			h := newMount(t, Config{})
			f, _ := h.create(meta.RootInode, "f")
			h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: f, Name: []byte("g")}))
			n, _ := h.create(meta.RootInode, "n")
			o := h.another()
			h.held = true
			u := h.rename(meta.RootInode, "f", meta.RootInode, "g")
			h.untilTxn()
			o.ok(o.rename(meta.RootInode, "n", meta.RootInode, over))
			s := h.sent[0]
			h.sent, h.held = nil, false
			h.answerTxn(s)
			h.serve()
			h.ok(u)
			want := map[string]uint64{"g": f, "f": n}[over]
			if h.names("f") != 0 || h.names("g") != want {
				t.Errorf("f names %#x and g %#x, want nothing and %#x", h.names("f"), h.names("g"), want)
			}
			h.countsHold(map[string]uint64{"f": f, "n": n})
		})
	}
}
