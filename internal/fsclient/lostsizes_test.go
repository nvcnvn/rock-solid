package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A process writes four bytes under the file's exclusive fcntl lock, with write-back on, and
// unlocks; the release commit's buffered flush is refused for space. The commit fails, so the
// lock lets go all the same but the node must give up its claim on the size the lost write
// reached: another node's append under the lock lands at the committed size 0, not past four
// zeros the lost write never stored. With the flush accepted, both appends stay.
func TestALockReleaseWhoseFlushFailsGivesUpItsClaimOnTheSize(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush refused=%v", refused), func(t *testing.T) {
			h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
			ino, fh := h.create(meta.RootInode, "log")
			b := otherNode(h)
			bfh := b.open(ino).Fh
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			h.ok(h.write(ino, fh, 0, []byte("aaaa")))
			h.held = true
			u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
			h.held = false
			if len(h.chunks) != 1 {
				t.Fatalf("the unlock's commit sent %d chunk writes, want the flush of the write", len(h.chunks))
			}
			c := h.chunks[0]
			h.chunks = nil
			if refused {
				h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
			} else {
				h.answerChunk(c)
			}
			h.serve()
			h.ok(u)
			b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
			b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 2, Data: []byte("bb"), Flags: openAppend}))
			b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
			b.settle()
			b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
			b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
			want := "aaaabb"
			if refused {
				want = "bb"
			}
			if got := b.read(ino, bfh, 0, 64); string(got) != want {
				t.Fatalf("after the release the next holder reads %q at size %d, want %q", got, b.getattrSize(ino), want)
			}
			told := fuseproto.Errno(0)
			if refused {
				told = ENOSPC
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, fh), told)
		})
	}
}

// A file has 128 bytes acknowledged and landed, 64 of them committed, when a close of the writer
// buffers 64 more at offset 256 and its release's flush is refused for want of space. A program
// that only reads keeps the file open, and the daemon crashes before the refusal is answered. The
// successor takes over the kept buffer and the reader's handle, and when its flush of the closed
// writer's buffer is refused the file must end at the 64 committed bytes, as its state does not say which
// others landed, and not grow to the 320 the lost write reached. Either way the loss is counted, as no writer
// is left to hear of it.
func TestARefusedFlushAfterARestartWithOnlyAReaderOpenRaisesNoSize(t *testing.T) {
	for _, restart := range []bool{false, true} {
		h := newMount(t, Config{Kept: newArea(t, 16<<20, 16)})
		ino, fh := flushed(h)
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
		h.openAs(ino, rdonly)
		h.ok(h.write(ino, fh, 256, words(3, 256, 64)))
		a := h.m.cfg.Kept.(*area)
		h.held = true
		h.ok(h.release(ino, fh))
		st := a.stateNow()
		if restart {
			h.held = false
			h.noRoom = func(c ChunkCall) bool { return c.Granted }
			h.takeOver(st, st.session)
		} else {
			h.flushRefused()
		}
		want := uint64(128)
		if restart {
			want = 64
		}
		if got := h.attr(ino).Size; got != want {
			t.Errorf("restart %v: after the refused flush of the closed writer's buffer the file is %d bytes, want %d", restart, got, want)
		}
		h.wantLost(ino)
	}
}
