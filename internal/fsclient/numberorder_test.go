package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The mark rests on the kernel numbering a connection's requests upward. Under one that does not, the first
// call numbered below one answered before in its slot fails with EIO, as its process can't be told from a late
// copy's; from then on the mount names no oldest request, so every later call runs, whatever its number.
func TestAKernelThatNumbersOutOfOrderFailsOneCallAtMost(t *testing.T) {
	h := newMount(t, Config{})
	at := func(unique uint64, op fuseproto.Opcode, name string) int32 {
		h.unique = unique - 2
		errno, _ := h.reply(h.send(fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: []byte(name), Mode: 0o755}))
		return errno
	}
	if e := at(1000, fuseproto.OpMkdir, "a"); e != 0 || h.m.unordered {
		t.Fatalf("mkdir answered %d, out of order %v", e, h.m.unordered)
	}
	if e := at(500, fuseproto.OpRmdir, "a"); e != int32(EIO) || !h.m.unordered || h.names("a") == 0 {
		t.Fatalf("the first call numbered below another answered %d, out of order %v", e, h.m.unordered)
	}
	for i, u := range []uint64{3000, 2000, 2500, 1500, 1002} {
		if e := at(u, fuseproto.OpMkdir, string(rune('b'+i))); e != 0 {
			t.Errorf("request %d answered %d", u, e)
		}
	}
	if h.m.forgottenCalls != 1 {
		t.Errorf("%d calls taken for late copies", h.m.forgottenCalls)
	}
}

// The release of a handle no process holds, which the mount sends itself with no number, says nothing of the
// kernel's order.
func TestAReleaseOfTheMountsOwnIsNotOutOfOrder(t *testing.T) {
	h := newMount(t, Config{})
	_, fh := h.create(meta.RootInode, "f")
	h.m.unheld(fh, &h.out)
	h.serve()
	if h.create(meta.RootInode, "g"); h.m.unordered || h.m.handles[fh] != nil {
		t.Fatalf("out of order %v, handle %v", h.m.unordered, h.m.handles[fh])
	}
}
