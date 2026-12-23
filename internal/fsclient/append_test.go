package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const pieceLen = 4096

// pieces are the WRITEs the kernel sends at once for one O_APPEND|O_DIRECT call of data at off, the
// size it holds.
func pieces(ino, fh, off uint64, data []byte) []fuseproto.Request {
	var rs []fuseproto.Request
	for i := 0; i < len(data); i += pieceLen {
		rs = append(rs, fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off + uint64(i), Size: pieceLen, Data: data[i : i+pieceLen], Flags: openAppend | 0o40000})
	}
	return rs
}

// finishHeld answers all that is in hand, the last sent first with reverse, until nothing is.
func (h *mount) finishHeld(reverse bool) {
	h.t.Helper()
	at := func(n int) int {
		if reverse {
			return n - 1
		}
		return 0
	}
	for range 200 {
		switch {
		case len(h.reads) > 0:
			i := at(len(h.reads))
			rd := h.reads[i]
			h.reads = slices.Delete(h.reads, i, i+1)
			h.answerRead(rd)
		case len(h.chunks) > 0:
			i := at(len(h.chunks))
			c := h.chunks[i]
			h.chunks = slices.Delete(h.chunks, i, i+1)
			h.answerChunk(c)
		case len(h.sent) > 0:
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		default:
			return
		}
		h.serve()
	}
	h.t.Fatalf("%d requests stuck", h.m.Pending())
}

// The WRITEs of one large append under the file's lock lie as the kernel cut them, past the end
// another node's append left, whatever order they arrive and are answered in, buffered or not,
// across a chunk's end, and when each waits for the attributes. The next call, whose first WRITE finds
// the attributes held, arrives as the kernel queues it and follows them.
func TestTheWritesOfOneAppendLieInItsOrder(t *testing.T) {
	const parts = 5
	call := func(n uint64) []byte { return words(n, 0, parts*pieceLen) }
	for _, wb := range []int{0, 1 << 20} {
		for _, start := range []uint64{8, core.ChunkSize - 2*pieceLen - 8} {
			for _, order := range [][]int{{0, 1, 2, 3, 4}, {4, 3, 2, 1, 0}, {2, 0, 4, 1, 3}} {
				for _, reverse := range []bool{false, true} {
					h := newMount(t, Config{Grants: granted(0, 1<<10), WriteBack: wb})
					ino, fh := h.create(meta.RootInode, "log")
					b := otherNode(h)
					bfh := b.open(ino).Fh
					b.ok(b.write(ino, bfh, start-8, words(9, 0, 8)))
					b.ok(b.datasync(ino, bfh))
					// The lock's grant makes the first call read the attributes; the kernel's size is stale.
					h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
					for n := range uint64(2) {
						h.held = true
						rs := pieces(ino, fh, n*parts*pieceLen, call(n+1))
						if n == 1 {
							order = []int{0, 1, 2, 3, 4}
						}
						var us []uint64
						for _, i := range order {
							us = append(us, h.send(rs[i]))
						}
						h.finishHeld(reverse)
						h.held = false
						for _, u := range us {
							h.ok(u)
						}
					}
					h.ok(h.datasync(ino, fh))
					end := start + 2*parts*pieceLen
					if a := h.attr(ino); a.Size != end || !bytes.Equal(h.data[ino][start:end], append(call(1), call(2)...)) {
						t.Fatalf("buffer %d, from %d, arrival %v, answered in reverse %t: size %d, want %d, or bytes out of place", wb, start, order, reverse, a.Size, end)
					}
				}
			}
		}
	}
}

// A WRITE that arrives after a later one of its call was placed at the end fails, rather than land on
// the append before it. No kernel sends one so.
func TestAWriteOfAnAppendOutOfTurnFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	before := words(1, 0, pieceLen)
	h.ok(h.send(pieces(ino, fh, 0, before)[0]))
	h.held = true
	rs := pieces(ino, fh, pieceLen, words(2, 0, 2*pieceLen))
	second := h.send(rs[1])
	h.errno(h.send(rs[0]), EIO)
	h.finishHeld(false)
	h.ok(second)
	if !bytes.Equal(h.data[ino][:pieceLen], before) {
		t.Error("the append before it was written over")
	}
}

// One WRITE of an append that finds no space fails alone: the others stay where the kernel cut them,
// which then sets the size back to the one before the call, and the next append follows that.
func TestAWriteOfAnAppendThatFailsMovesNoOther(t *testing.T) {
	for fails := range 3 {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(pieces(ino, fh, 0, words(1, 0, pieceLen))[0]))
		data := words(2, 0, 3*pieceLen)
		h.held = true
		var us []uint64
		for _, r := range pieces(ino, fh, pieceLen, data) {
			us = append(us, h.send(r))
		}
		c := h.chunks[fails]
		h.chunks = slices.Delete(h.chunks, fails, fails+1)
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
		h.serve()
		h.finishHeld(false)
		h.held = false
		for i, u := range us {
			if i == fails {
				h.errno(u, ENOSPC)
				continue
			}
			h.ok(u)
			at := (i + 1) * pieceLen
			if !bytes.Equal(h.data[ino][at:at+pieceLen], data[i*pieceLen:(i+1)*pieceLen]) {
				t.Errorf("part %d is not at %d after part %d failed", i, at, fails)
			}
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: pieceLen}}))
		h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
		h.ok(h.send(pieces(ino, fh, pieceLen, words(3, 0, pieceLen))[0]))
		h.ok(h.datasync(ino, fh))
		if a := h.attr(ino); a.Size != 2*pieceLen || !bytes.Equal(h.data[ino][:a.Size], append(words(1, 0, pieceLen), words(3, 0, pieceLen)...)) {
			t.Errorf("part %d failed: size %d after the next append, or bytes out of place", fails, a.Size)
		}
	}
}

// A daemon that stops with any of an append's WRITEs answered and the rest in hand leaves a successor
// that puts each of the rest where its first send went: no part twice, none in another's place. Those
// answered whose size no sync committed read as zeros, and the next sync says they are lost.
func TestAnAppendCutByARestartLandsOnce(t *testing.T) {
	const parts = 4
	data := words(2, 0, parts*pieceLen)
	for landed := range parts + 1 {
		for _, committed := range []bool{false, true} {
			h := newMount(t, Config{})
			h.peers = []*mount{h}
			ino, fh := h.create(meta.RootInode, "log")
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			h.ok(h.send(pieces(ino, fh, 0, words(1, 0, pieceLen))[0]))
			h.ok(h.datasync(ino, fh))
			h.held = true
			rs := pieces(ino, fh, pieceLen, data)
			for i := range rs {
				rs[i].Unique = h.send(rs[i])
			}
			for range landed {
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(c)
				h.serve()
			}
			h.held = false
			if committed {
				h.ok(h.datasync(ino, fh))
			}
			h.chunks = nil
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			for _, r := range rs[landed:] {
				h.ok(h.resend(r))
			}
			want := bytes.Clone(data)
			if lost := landed > 0 && !committed; lost {
				h.errno(h.datasync(ino, fh), EIO)
				clear(want[:landed*pieceLen])
			}
			h.ok(h.datasync(ino, fh))
			end := (parts + 1) * pieceLen
			if landed == parts && !committed {
				end = pieceLen
			}
			if a := h.attr(ino); a.Size != uint64(end) || !bytes.Equal(h.data[ino][pieceLen:end], want[:end-pieceLen]) {
				t.Errorf("%d of %d parts answered, committed %t: size %d, want %d, or bytes out of place", landed, parts, committed, a.Size, end)
			}
		}
	}
}

// The state lists an append in hand until its reply is written, and one answered in its own pass never.
func TestTheStateListsAnAppendInHand(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	g := &Mount{m: h.m}
	var states [][]Append
	flush := func(want ...int) {
		t.Helper()
		states = nil
		g.Flush(&h.ctx, &MountOutput{}, nil, func() { states = append(states, g.Appends(nil)) }, nil)
		if len(states) != len(want) {
			t.Fatalf("states %v written, want %d", states, len(want))
		}
		for i, n := range want {
			if len(states[i]) != n {
				t.Fatalf("state %d lists %v, want %d", i, states[i], n)
			}
		}
	}
	h.m.changed = false
	r := pieces(ino, fh, 0, words(1, 0, pieceLen))[0]
	h.held = true
	u := h.send(r)
	flush(1)
	flush()
	h.finishHeld(false)
	h.ok(u)
	flush(1)
	flush(0)
	if len(h.m.appends) != 0 {
		t.Fatalf("%v kept", h.m.appends)
	}
}

// A mount hands its successor each append in hand with its place, before it has a session of its own
// and while the resent WRITE waits for the lease too: the state lists one before its first reply can
// go out, the successor puts the resent WRITE back there, and once it is answered the mount lists it
// no more and writes its state again.
func TestAppendsInHandAreHandedToEachSuccessor(t *testing.T) {
	ctx, out := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}, &MountOutput{}
	want := []Append{{Unique: 12, Offset: 5 * pieceLen}}
	var saved []Append
	flush := func(g *Mount) {
		g.Flush(ctx, &MountOutput{}, nil, func() { saved = g.Appends(nil) }, func([]byte) {})
	}
	handsOn := func(when string, got []Append) {
		if !slices.Equal(got, want) {
			t.Fatalf("%s the mount hands on %+v, want %+v", when, got, want)
		}
	}
	resume := func(as []Append) *Mount {
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
		g.Resume(9, 2, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 0x102}}, nil, 0)
		g.ResumeAppends(as)
		return g
	}
	g := resume(want)
	handsOn("with no session yet", g.Appends(nil))
	r := pieces(0x102, 3, 0, words(1, 0, pieceLen))[0]
	r.Unique = want[0].Unique | fuseproto.UniqueResend
	if err := g.Request(ctx, 0, fuseproto.AppendRequest(nil, &r), out); err != nil {
		t.Fatal(err)
	}
	g.SetSession(ctx, 9, meta.SessionLease, out)
	flush(g)
	handsOn("with its WRITE waiting", g.Appends(nil))
	mapMount(ctx, g, out)
	tbl := runTable()
	g.SetTable(ctx, &tbl, nil, out)
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{9}, Incs: []uint64{2}})
	g.Settled()
	g.SetSession(ctx, 9, meta.SessionLease, out)
	i := slices.IndexFunc(g.m.ops, func(o *op) bool { return o.req.Unique == r.Unique })
	if i < 0 || g.m.ops[i].req.Offset != want[0].Offset {
		t.Fatalf("append %d is not in hand at %d", want[0].Unique, want[0].Offset)
	}
	g.m.changed = true
	flush(g)
	handsOn("in its state", saved)

	g = resume(saved)
	g.SetSession(ctx, 9, meta.SessionLease, out)
	flush(g)
	if len(g.Appends(nil)) != 0 || !g.m.changed {
		t.Fatalf("with no append in hand the mount hands on %+v, its state to write %t", g.Appends(nil), g.m.changed)
	}
	flush(g)
	if len(saved) != 0 {
		t.Fatalf("the state still lists %+v", saved)
	}
}
