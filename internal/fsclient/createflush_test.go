package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// truncatingCreate is a mount with "synced" of a file on disk and "buffer" over it in memory, and a
// CREATE with O_TRUNC of the file in hand, as the kernel sends for a name it holds as absent and
// another node renamed the file to; stopped once its flush of the buffer is at a disk.
func truncatingCreate(t *testing.T) (h *mount, ino, fh, u uint64) {
	h = newMount(t, Config{Grants: granted(0, 2), WriteBack: 1 << 20})
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("synced")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, []byte("buffer")))
	h.held = true
	u = h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 1 | oTrunc})
	for i := 0; i < 20 && len(h.chunks) == 0; i++ {
		rs, ts := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ts {
			h.answerTxn(s)
		}
		for _, p := range h.out.Openers {
			h.m.OpenerDone(&h.ctx, p.Token, &Creds{Override: true}, &h.out)
		}
		h.serve()
	}
	if len(h.chunks) != 1 {
		t.Fatalf("the CREATE has %d chunk writes in flight, want its flush", len(h.chunks))
	}
	return h, ino, fh, u
}

// A CREATE that truncates the file it opens and fails once it flushed the node's buffered bytes
// leaves the file as it was, those bytes too: an fsync that then returns 0 has them on disk. Its
// truncate fails here as the metadata group's leader halted, which ends no session.
func TestACreateWhoseTruncateFailsKeepsTheFilesBytes(t *testing.T) {
	h, ino, fh, u := truncatingCreate(t)
	for len(h.sent) == 0 && h.step() {
	}
	if len(h.sent) != 1 {
		t.Fatalf("the CREATE sent %d Txns after its flush, want its truncate", len(h.sent))
	}
	h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, meta.ErrHalted, &h.out)
	h.sent, h.held = nil, false
	h.serve()
	h.errno(u, EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.read(ino, fh, 0, 6); !bytes.Equal(got, []byte("buffer")) {
		t.Fatalf("after an fsync that returned 0 the file holds %q, want %q", got, "buffer")
	}
}

// A CREATE that truncates the file it opens flushes that file, so while the flush is at a disk the
// mount says that a drain of the file goes on, and one that fails is told to the file's handles.
func TestACreateThatTruncatesFlushesItsOwnFile(t *testing.T) {
	h, ino, fh, _ := truncatingCreate(t)
	if got := h.chunks[0].File.Inode; got != core.InodeID(ino) {
		t.Errorf("the flush of inode %#x's bytes goes to inode %#x", ino, got)
	}
	for range 2 {
		h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
		h.serve()
	}
	words := 0
	for _, rd := range h.regs {
		if rd.Reg == meta.RegDraining {
			words++
		}
	}
	if words != 1 {
		t.Errorf("asked twice to drain the file while that flush is at a disk, the mount said %d times that it goes on, want once", words)
	}
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	if h.m.handles[fh].lost == 0 {
		t.Error("the file's handle was not told that the flush failed")
	}
}
