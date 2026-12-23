package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What rests on the kernel numbering a connection's requests upward, as Linux 6.18 does: under one that
// numbered them per CPU, a call numbered below one answered before in its slot fails with EIO, though its
// process waits, where before the mark it ran.
func TestACallNumberedBelowAnAnsweredOneFails(t *testing.T) {
	for _, noMark := range []bool{true, false} {
		h := newMount(t, Config{})
		if noMark {
			h.s.PlantNoMark()
		}
		h.unique = 1000
		h.create(meta.RootInode, "a")
		h.unique = 500
		errno, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("a")}))
		if want := map[bool]int32{true: 0, false: int32(EIO)}[noMark]; errno != want {
			t.Errorf("no mark %v: errno %d, want %d", noMark, errno, want)
		}
	}
}
