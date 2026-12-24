package fsclient

import (
	"bytes"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A synced WRITE past the end that reports a loss is a failed call to the kernel. Through a direct handle one
// by io_uring ends in fuse_do_truncate too (fuse_direct_write_iter calls fuse_direct_IO for any call that is not a
// synchronous kiocb, v6.18), whether or not the file is open with O_DIRECT. That truncate names the size the kernel
// held, and its caller can't be told. State in: a loss, a handle opened after it, and another node's bytes past the
// size this kernel holds, written and fsynced. State out: that node's bytes.
func TestReviewAReportedLossCutsNoOtherNodesSyncedBytes(t *testing.T) {
	for name, flags := range map[string]uint32{"O_DSYNC": 0, "O_DSYNC and O_DIRECT": direct} {
		h, ino, _ := losing(t)
		h.ctx.Now = 1
		h.crash()
		o := h.openAs(ino, rdwr|openDsync|flags)
		if o.Flags&fuseproto.OpenDirectIO == 0 {
			t.Fatal("setup: the handle is not direct")
		}
		b := otherNode(h)
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, 8192, words(9, 0, 4096)))
		b.ok(b.datasync(ino, bfh))

		h.errno(h.syncedAt(ino, o.Fh, 4096, words(2, 4096, 4096), flags), EIO)
		errno, size := h.cut(ino, o.Fh, 3, CallUnknown)
		if size != 12288 || !bytes.Equal(h.data[ino][8192:12288], words(9, 0, 4096)) {
			t.Errorf("%s: the kernel's truncate answered %d and left %d bytes; another node fsynced 12288", name, errno, size)
		}
	}
}

// Beside no other node the page says that the bytes of the write that reported a loss are stored all the same.
func TestReviewTheWriteThatReportsALossIsStored(t *testing.T) {
	for name, flags := range map[string]uint32{"O_DSYNC": 0, "O_DSYNC and O_DIRECT": direct} {
		h, ino, _ := losing(t)
		h.ctx.Now = 1
		h.crash()
		o := h.openAs(ino, rdwr|openDsync|flags)
		h.errno(h.syncedAt(ino, o.Fh, 3, []byte("record"), flags), EIO)
		if errno, size := h.cut(ino, o.Fh, 3, CallUnknown); size != 9 {
			t.Errorf("%s: the kernel's truncate answered %d and left %d bytes, want 9", name, errno, size)
		}
	}
}

// A crash at each step of a synced WRITE whose successor keeps what the index names (docs/design/kept-buffers.md): the
// kernel sends the WRITE again, it succeeds, the file holds it once, and nobody hears of a loss.
func TestReviewAKeptEntryOfAnUnansweredSyncedWriteIsHarmless(t *testing.T) {
	for _, app := range []bool{false, true} {
		for _, plain := range []bool{false, true} {
			for _, keep := range []bool{false, true} {
				if plain && !keep {
					continue // the plain write is lost, and the append then settles a gap no purge ends here
				}
				for at := range 40 {
					h := newMount(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20})
					ino, fh := h.create(meta.RootInode, "f")
					h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
					h.ok(h.write(ino, fh, 0, []byte("aaaa")))
					h.ok(h.datasync(ino, fh))
					want := "aaaabbbb"
					if plain {
						h.ok(h.write(ino, fh, 4, []byte("cccc")))
						want = "aaaaccccbbbb"
					}
					off, fl := uint64(len(want)-4), uint32(0)
					if app {
						fl = openAppend
					}
					h.held = true
					r := dsyncReq(ino, fh, off, []byte("bbbb"), fl)
					r.Unique = h.send(r)
					steps, answered := 0, false
					for ; steps < at; steps++ {
						switch {
						case len(h.chunks) > 0:
							c := h.chunks[0]
							h.chunks = h.chunks[1:]
							h.answerChunk(c)
						case len(h.reads) > 0:
							rd := h.reads[0]
							h.reads = h.reads[1:]
							h.answerRead(rd)
						case len(h.sent) > 0:
							s := h.sent[0]
							h.sent = h.sent[1:]
							h.answerTxn(s)
						default:
							answered = true
						}
						if answered {
							break
						}
						h.serve()
					}
					h.held, h.chunks, h.reads, h.sent = false, nil, nil, nil
					if n := h.m.nodes[ino]; n.wb.buf != core.NoBuf {
						n.wb.base = n.wb.kept // what the entry names: a flush whose answer the crash took goes again
					}
					h.keptSuccessor(ino, keep)
					if !answered {
						errno, _ := h.reply(h.resend(r))
						if errno != 0 {
							t.Errorf("append %t, beside a plain write %t, kept %t, crash at step %d: the WRITE sent again answered %d", app, plain, keep, at, errno)
						}
					}
					if keep || !plain {
						h.ok(h.datasync(ino, fh))
						if a := h.attr(ino); string(h.data[ino][:a.Size]) != want {
							t.Errorf("append %t, beside a plain write %t, kept %t, crash at step %d: the file holds %q, want %q", app, plain, keep, at, h.data[ino][:a.Size], want)
						}
					}
					if answered {
						break
					}
				}
			}
		}
	}
}

// The commit a mount starts itself, a release's or a lock's, carries no replay record either, so an answer that says
// nothing of whether it applied must not send it again under a session the mount took since.
func TestReviewAnOwnCommitOfAnEndedSessionIsNotSentAgain(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("abcd")))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: rdwr})
	h.landChunks()
	for len(h.reads) > 0 && len(h.sent) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	if len(h.sent) != 1 {
		t.Fatalf("setup: %d Txns", len(h.sent))
	}
	s := h.sent[0]
	h.sent = nil
	h.m.SetSession(9, &h.out)
	h.serve()
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	h.serve()
	if len(h.sent) != 0 {
		t.Errorf("a commit of session 7 was sent again under session 9: %+v", h.sent[0].Txn.Ops)
	}
}

// What a synced call costs in chunk writes and Txns, beside the same call without the flag and an fdatasync.
func TestReviewCosts(t *testing.T) {
	run := func(parts, size int, off uint64, sync, fsync bool) (chunks, txns int) {
		h := newMount(t, Config{Grants: granted(0, 4096), WriteBack: 16 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 64<<10)))
		h.ok(h.datasync(ino, fh))
		h.held = true
		t0 := len(h.txns)
		var us []uint64
		for i := range parts {
			r := dsyncReq(ino, fh, off+uint64(i*size), make([]byte, size), 0)
			if !sync {
				r.Flags &^= openDsync
			}
			us = append(us, h.send(r))
		}
		pump := func() {
			for i := 0; i < 500 && h.m.Pending() > 0; i++ {
				for len(h.chunks) > 0 {
					c := h.chunks[0]
					h.chunks = h.chunks[1:]
					if !c.Read {
						chunks++
					}
					h.answerChunk(c)
					h.serve()
				}
				h.settle()
			}
		}
		pump()
		for _, u := range us {
			h.ok(u)
		}
		if fsync {
			u := h.datasync(ino, fh)
			pump()
			h.ok(u)
		}
		return chunks, len(h.txns) - t0
	}
	for _, c := range []struct {
		name        string
		parts, size int
		off         uint64
	}{{"4 KiB inside", 1, 4096, 0}, {"4 KiB past end", 1, 4096, 64 << 10}, {"8 x 128 KiB past end", 8, 128 << 10, 64 << 10}, {"8 x 1 MiB past end", 8, 1 << 20, 64 << 10}, {"16 x 4 KiB inside", 16, 4096, 0}} {
		pc, pt := run(c.parts, c.size, c.off, false, true)
		sc, st := run(c.parts, c.size, c.off, true, true)
		uc, ut := run(c.parts, c.size, c.off, true, false)
		t.Logf("%s: plain and fdatasync %d chunk writes %d Txns; synced and its FSYNC %d, %d; synced alone %d, %d", c.name, pc, pt, sc, st, uc, ut)
	}
}
