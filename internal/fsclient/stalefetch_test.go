package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An open waits for a close's commit, which holds the inode, and a getattr's fetch read before the
// commit and answered after it is fetched again rather than taken: the getattr answers the whole
// size, and a read in the handle sees the whole file.
func TestAFetchFromBeforeTheMachinesOwnCommitIsNotTaken(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	ga := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	if len(h.sent) != 1 || len(h.reads) != 1 {
		t.Fatalf("%d Txns and %d reads in flight", len(h.sent), len(h.reads))
	}
	old := h.scanNow(h.reads[0])
	h.held = false
	h.answerTxn(h.sent[0])
	h.m.ReadDone(&h.ctx, h.reads[0].Token, old, &h.out)
	h.serve()
	h.ok(flush)
	h.ok(open)
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(ga)); err != nil || a.Size != 5 {
		t.Fatalf("getattr answered size %d: %v", a.Size, err)
	}
	if got := h.read(ino, fh, 0, 100); string(got) != "hello" {
		t.Fatalf("read after the open gave %q", got)
	}
}

// A getattr's fetch read before a raise or setattr of the machine's own applied, and answered
// after it, is fetched again rather than taken: a later raise then passes its check the first time.
func TestAGetattrFetchFromBeforeTheMachinesOwnChangeIsNotTaken(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(ino, fh uint64) fuseproto.Request
	}{
		{"raise", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 40 * core.ChunkSize, Size: 4096, Data: make([]byte, 4096)}
		}},
		{"setattr", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}
		}},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("hello")))
		h.held = true
		u := h.send(c.change(ino, fh))
		for len(h.sent) == 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		ga := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		if len(h.sent) != 1 || len(h.reads) != 1 {
			t.Fatalf("%s: %d Txns and %d reads in flight", c.name, len(h.sent), len(h.reads))
		}
		old := h.scanNow(h.reads[0])
		h.held = false
		h.answerTxn(h.sent[0])
		h.m.ReadDone(&h.ctx, h.reads[0].Token, old, &h.out)
		h.serve()
		h.ok(u)
		h.ok(ga)
		before := len(h.txns)
		h.ok(h.write(ino, fh, 80*core.ChunkSize, make([]byte, 4096)))
		if n := len(h.txns) - before; n != 1 {
			t.Fatalf("%s: a later raise sent %d Txns, want 1", c.name, n)
		}
	}
}

// A raise whose check failed reads the attributes again under the inode's lock; read before an
// unlink of the machine's own applied, and answered after it, they are read once more rather than
// taken, so the raise's next Txn passes its check.
func TestARaisesRereadFromBeforeTheMachinesOwnUnlinkIsReadAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	b := h.attr(ino)
	b.AllocEnd++
	h.setAttr(ino, b)
	h.held = true
	w := h.write(ino, fh, 40*core.ChunkSize, make([]byte, 4096))
	if len(h.sent) != 1 {
		t.Fatalf("the write sent %d Txns", len(h.sent))
	}
	h.answerTxn(h.sent[0])
	h.sent = nil
	h.serve()
	if len(h.reads) != 2 {
		t.Fatalf("the failed raise sent %d reads, want its attributes' and its purge entry's", len(h.reads))
	}
	reread, purge := h.reads[0], h.reads[1]
	old := h.scanNow(reread)
	h.reads = nil
	h.answerRead(purge)
	unlink := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	for len(h.sent) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	h.ok(unlink)
	before := len(h.txns)
	h.m.ReadDone(&h.ctx, reread.Token, old, &h.out)
	h.serve()
	h.ok(w)
	if n := len(h.txns) - before; n != 1 {
		t.Fatalf("the raise sent %d more Txns, want 1", n)
	}
}
