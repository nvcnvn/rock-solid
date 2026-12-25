package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// TestAWriteMadeBetweenTheReadsAfterAResentCutStays with one step more: once the write past the cut is
// acknowledged, another node changes the file's mode, which moves its ctime past the one the write was sent
// under. The purge of the cut had ended before the write, so nothing cut it: it stays, and an fsync of it that
// returned 0 leaves a size that covers it. Linux lets no write through beside a truncate, but it does beside an
// open with O_TRUNC. That one asks for its record only if the file is not empty: another node wrote the file
// since the dead daemon's cut and cut it to 1 byte, and the entry the call reads is that cut's. Without the rule
// (replayShowsCut) the write stays.
func TestAWriteMadeBetweenTheReadsAfterAResentCutStaysThoughTheModeChanges(t *testing.T) {
	for i := range 4 {
		open, unshown, size := i&1 != 0, i&2 != 0, uint64(2)
		t.Run(fmt.Sprintf("open with O_TRUNC %t, without the rule %t", open, unshown), func(t *testing.T) {
			h, ino := othersFile(t)
			call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtimeNow, Size: size}}
			if open {
				call, size = truncOpen, 1
			}
			h.apply(h.killedAt(&call, truncates(h, ino)).Txn)
			if open {
				h.purgeNow(ino)
				a := h.beside(5)
				a.entry(a.lookup(meta.RootInode, "f"))
				afh := a.open(ino).Fh
				a.ok(a.write(ino, afh, 0, []byte("xyz")))
				a.ok(a.sync(fuseproto.OpFsync, ino, afh))
				a.resize(ino, size)
			}
			h.restart()
			h.m.plant.replayShowsCut = unshown
			h.held = false
			h.entry(h.lookup(meta.RootInode, "f"))
			fh := h.open(ino).Fh
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.held = true
			waits := h.write(ino, fh, size, []byte("a")) // Its poll of the purge entry is on its way.
			polls := h.reads
			h.reads = nil
			if len(polls) != 1 || h.replied(waits) {
				t.Fatalf("a write past the cut sent %d reads and is answered %t, want one of the purge entry and no answer", len(polls), h.replied(waits))
			}
			u := h.resend(call)
			// To the record's answer, after which the call reads the attributes and the purge entry at once.
			for n := h.m.node(ino); n.busy == nil || n.busy.step != stepReread; {
				if len(h.openers) > 0 {
					tok := h.openers[0].Token
					h.openers = h.openers[1:]
					h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
					h.serve()
				} else if !h.step() {
					t.Fatal("the resent call asks for no record")
				}
			}
			if len(h.reads) != 2 {
				t.Fatalf("%d reads after the record's answer, want the attributes and the purge entry", len(h.reads))
			}
			entry := h.reads[1]
			h.reads = h.reads[:1]
			h.answerRead(entry)
			h.serve()
			h.purgeNow(ino)
			h.answerRead(polls[0])
			h.serve()
			w := h.write(ino, fh, size, []byte("abc"))
			for len(h.chunks) > 0 {
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(c)
				h.serve()
			}
			h.ok(w)
			a := h.attr(ino)
			a.Mode, a.Ctime = a.Mode^0o100, meta.Ctime(&a, 0)
			h.setAttr(ino, a) // Another node's chmod.
			for h.step() {
			}
			h.held = false
			h.ok(u)
			h.ok(waits)
			if got := h.read(ino, fh, size, 64); string(got) != "abc" {
				t.Errorf("the node reads %q of the \"abc\" it wrote", got)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if got := h.attr(ino).Size; got != size+3 {
				t.Errorf("the file holds %d bytes of the %d synced", got, size+3)
			}
		})
	}
}
