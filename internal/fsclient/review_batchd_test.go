package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// open(2) with O_CREAT, or mknod(2), makes f. Before this daemon hears that its Txn landed another node renames f to g,
// writes it and closes it, and a process here opens g: its LOOKUP is answered whole, with the closed size, and only then
// the call that made the file is. The kernel takes that answer unchecked, over the LOOKUP's.
func TestReviewAMakersAnswerHidesNoCloseALookupBroughtAlready(t *testing.T) {
	for name, req := range map[string]fuseproto.Request{
		"create": {Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1},
		"mknod":  {Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			d := h.mkdir(meta.RootInode, "d")
			h.create(d, "h")
			h.held = true
			u := h.send(req)
			o := h.m.ops[0]
			for h.settleToTxn(); !made(o); h.settleToTxn() {
				h.answerNext()
			}
			txn, ino := h.takeSent()[0], o.child
			landed := h.apply(txn.Txn)
			other := h.another()
			other.ok(other.rename(meta.RootInode, "f", d, "g"))
			h.closes(ino)
			look := h.lookup(d, "g")
			h.settle()
			if e := h.entry(look); e.NodeID != ino || e.Attr.Size != closedSize {
				t.Fatalf("the open of g got %+v", e)
			}
			h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
			h.serve()
			h.settle()
			if e := h.entry(u); e.Attr.Size != closedSize && (e.AttrValid != 0 || e.AttrValidNsec != 0) {
				t.Errorf("answered after the open of g with size %d for %d s, over the %d it was shown", e.Attr.Size, e.AttrValid, closedSize)
			}
		})
	}
}

// Two processes keep a freed file open and one's fsync reported its loss. Two restarts later, with no write since, that
// process's fsync succeeds, and the other's reports the loss.
func TestReviewAToldHandleIsNotToldAgainAfterTwoRestarts(t *testing.T) {
	for _, restarts := range []int{1, 2, 3} {
		h := newMount(t, Config{})
		ino, a := h.create(meta.RootInode, "f")
		b := h.open(ino).Fh
		h.ok(h.write(ino, a, 0, words(1, 0, 4096)))
		h.free(ino)
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: a}), EIO)
		for range restarts {
			h.crash()
		}
		if e, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: a})); e != 0 {
			t.Errorf("%d restarts: the told handle's fsync failed again, %d", restarts, e)
		}
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: b}), EIO)
	}
}

// The last handle of a freed file is closed with a loss nobody was told of, which the mount counts, and the daemon
// restarts before the commit of that release is answered. The successor ends the release and counts the loss no second time.
func TestReviewALossCountedAtAReleaseIsNotCountedAgainAfterARestart(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.crash()
	h.free(ino)
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2})
	first := len(h.m.losses)
	h.held = false
	h.crash()
	if n := first + len(h.m.losses); n != 1 || h.m.Pending() != 0 {
		t.Errorf("counted %d times, %d of them before the restart; %d requests in hand", n, first, h.m.Pending())
	}
}
