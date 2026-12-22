package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// touchedEveryRound answers h's sends round by round while another node writes inside the file and
// fsyncs it every round, so each of its commits moves only the times, until u is answered.
func touchedEveryRound(t *testing.T, h, b *mount, ino, bfh, u uint64, what string) {
	t.Helper()
	for round := 0; !h.replied(u); round++ {
		if round == 10 {
			t.Fatalf("%s is still unanswered after %d rounds", what, round)
		}
		rds, ss, cs := h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks = nil, nil, nil
		b.ok(b.write(ino, bfh, 0, []byte("b")))
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		for _, rd := range rds {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
	h.ok(u)
}

// A raise of alloc_end commits while another node fsyncs every round: its commit leaves the size and
// the allocation as they are, so it does not fail the raise's check (#274).
func TestARaiseCommitsWhileAnotherNodeFsyncsEveryRound(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	u := h.write(ino, fh, 3*core.ChunkSize, []byte("past"))
	touchedEveryRound(t, h, b, ino, bfh, u, "the write past the allocation")
	if a := h.attr(ino); a.AllocEnd < 4 || a.Mtime == 0 {
		t.Fatalf("attributes after the raise: %+v", a)
	}
}

// A raise that fills the file's hole commits while another node fsyncs every round: the stored
// value cannot shorten by field Updates, so the raise keeps a hole the value holds (#285).
func TestARaiseFillingTheHoleCommitsWhileAnotherNodeFsyncsEveryRound(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.write(ino, fh, 2*core.ChunkSize, []byte("far")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if a := h.attr(ino); a.HoleLo >= a.HoleHi {
		t.Fatalf("no hole to fill: %+v", a)
	}
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	u := h.write(ino, fh, 1*core.ChunkSize, []byte("fill"))
	touchedEveryRound(t, h, b, ino, bfh, u, "the write filling the hole")
	if a := h.attr(ino); !a.Holds(0, 2) {
		t.Fatalf("attributes after the fill do not hold chunks 0 to 2: %+v", a)
	}
}

// An fsync that extends the size commits while another node fsyncs every round (#274).
func TestAnExtendingFsyncCommitsWhileAnotherNodeFsyncsEveryRound(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 200, []byte("past")))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	u := h.sync(fuseproto.OpFsync, ino, fh)
	touchedEveryRound(t, h, b, ino, bfh, u, "the extending fsync")
	if a := h.attr(ino); a.Size != 204 {
		t.Fatalf("size after the extending fsync: %d, want 204", a.Size)
	}
}

// A chmod from a node whose clock trails another node's last write moves ctime,
// as stat shows it, past what it showed before (POSIX: chmod marks ctime for update).
func TestAChmodFromATrailingClockMovesTheShownCtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	b.open(ino)
	h.now = 50e9
	h.ok(h.write(ino, fh, 0, []byte("x")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	a := h.attr(ino)
	before := max(a.Ctime, a.Mtime)
	b.now = 10e9
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
	a = h.attr(ino)
	if a.Mode&0o777 != 0o600 {
		t.Fatalf("mode not set: %+v", a)
	}
	if after := max(a.Ctime, a.Mtime); after <= before {
		t.Fatalf("shown ctime %d after the chmod, %d before it: %+v", after, before, a)
	}
}

// A write that waited for its raise ends right whichever request waits for the file meanwhile and
// however it leaves: the file is let go of, every request is answered once, and an fsync after it
// answers 0 only with its bytes stored and their size committed.
func TestAWriteLeavesItsRaiseWithTheFileLetGoOfWhateverWaits(t *testing.T) {
	for _, back := range []bool{false, true} {
		for _, fill := range []bool{false, true} {
			for _, wait := range []string{"drain", "truncate", "session", "fsync", "drain and truncate"} {
				cfg := Config{}
				if back {
					cfg = Config{Grants: granted(0, 1<<20), WriteBack: 1 << 28}
				}
				h := newMount(t, cfg)
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				data := words(5, 0, 4096)
				off := uint64(core.ChunkSize)
				if fill {
					off = 2*core.ChunkSize - 4096
				}
				h.held = true
				w := h.write(ino, fh, off, data)
				if len(h.sent) != 1 {
					t.Fatalf("%d Txns", len(h.sent))
				}
				var others []uint64
				switch wait {
				case "drain":
					h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, Volume: vol, Inode: ino}, &h.out)
				case "truncate", "drain and truncate":
					if wait != "truncate" {
						h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, Volume: vol, Inode: ino}, &h.out)
					}
					others = append(others, h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 1 << 30}}))
				case "session":
					h.m.SetSession(9, &h.out)
				case "fsync":
					others = append(others, h.sync(fuseproto.OpFsync, ino, fh))
				}
				h.serve()
				for i := 0; h.step(); i++ {
					if i > 1000 {
						t.Fatal("no end")
					}
				}
				h.held = false
				name := wait
				answers := func(u uint64) (n int, e int32) {
					for _, b := range h.replies {
						if binary.LittleEndian.Uint64(b[8:]) == u {
							n, e = n+1, int32(binary.LittleEndian.Uint32(b[4:]))
						}
					}
					return
				}
				n, e := answers(w)
				if n != 1 || (e != 0) != (wait == "session") {
					t.Errorf("%s back %v fill %v: the write was answered %d times, last %d", name, back, fill, n, e)
				}
				for _, u := range others {
					if n, e := answers(u); n != 1 || e != 0 {
						t.Errorf("%s back %v fill %v: a waiter was answered %d times, last %d", name, back, fill, n, e)
					}
				}
				if nd := h.m.nodes[ino]; nd != nil && (nd.busy != nil || len(nd.queue) > 0 || nd.draining) || h.m.Pending() != 0 {
					t.Errorf("%s back %v fill %v: the file is still held, %d requests in hand", name, back, fill, h.m.Pending())
				}
				if wait == "session" {
					continue
				}
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				if a := h.attr(ino); a.Size < off+4096 || !bytes.Equal(h.data[ino][off:off+4096], data) {
					t.Errorf("%s back %v fill %v: size %d after the fsync, or other bytes stored", name, back, fill, a.Size)
				}
				if h.m.nodes[ino].wrote {
					t.Errorf("%s back %v fill %v: the write is still uncommitted after the fsync", name, back, fill)
				}
			}
		}
	}
}
