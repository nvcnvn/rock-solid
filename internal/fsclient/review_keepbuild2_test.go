package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func (f *file) resize(n int) {
	f.c.h.t.Helper()
	f.c.call(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: f.ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: f.fhs[0], Size: uint64(n)}})
	f.purged()
	f.dirty = true
	if n <= len(f.want) {
		f.want = f.want[:n:n]
	} else {
		f.want = append(f.want, make([]byte, n-len(f.want))...)
	}
}

// purged has the owner carry out the purge a truncate left, asking the node to drain first.
func (f *file) purged() {
	h := f.c.h
	key := h.m.key(nil, f.ino, meta.SlotPurge, nil)
	if len(h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1})) == 0 {
		return
	}
	ask := h.ask(f.ino)
	for !f.c.lives(func() { h.m.Drain(&h.ctx, ask, &h.out); h.serve() }) {
		for !f.c.lives(func() { h.takeOver(f.c.a.state, f.c.a.state.session) }) {
		}
	}
	h.punch(f.ino, key)
}

func (f *file) falloc(off, n int, flags uint32) {
	f.c.h.t.Helper()
	f.c.call(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: f.ino, Fh: f.fhs[0], Offset: uint64(off), Length: uint64(n), OpFlags: flags})
	f.dirty = true
	if flags&fuseproto.FallocKeepSize == 0 && off+n > len(f.want) {
		f.want = append(f.want, make([]byte, off+n-len(f.want))...)
	}
	if flags&(fuseproto.FallocPunchHole|fuseproto.FallocZeroRange) != 0 {
		clear(f.want[min(off, len(f.want)):min(off+n, len(f.want))])
	}
}

// reopen closes handle i and opens another in its place.
func (f *file) reopen(i int) {
	f.c.h.t.Helper()
	f.c.call(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f.ino, Fh: f.fhs[i]})
	f.c.call(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: f.ino, Fh: f.fhs[i], Flags: rdwr})
	o, err := fuseproto.DecodeOpen(f.c.call(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: f.ino, Flags: rdwr}))
	if err != nil {
		f.c.h.t.Fatal(err)
	}
	f.fhs[i], f.dirty = o.Fh, false
}

// Review: the calls TestASuccessorGoesOnWithItsPredecessorsBuffer leaves out, over a kept buffer, with one crash at each step and with two.
func TestReviewOtherCallsOverAKeptBuffer(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(f *file)
	}{
		{"a truncate that cuts the kept bytes", func(f *file) { f.write(5000, 4000); f.resize(6000); f.write(7000, 100) }},
		{"a truncate inside the size", func(f *file) { f.write(5000, 4000); f.resize(1000); f.write(1000, 50) }},
		{"a truncate that grows", func(f *file) { f.write(5000, 400); f.resize(9000); f.write(8990, 100) }},
		{"a punch", func(f *file) {
			f.write(4000, 4000)
			f.falloc(4096, 2000, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
			f.write(5000, 10)
		}},
		{"a zeroed range past the end", func(f *file) { f.write(5000, 400); f.falloc(5100, 5000, fuseproto.FallocZeroRange); f.write(5200, 10) }},
		{"an allocation past the end", func(f *file) { f.write(5000, 400); f.falloc(0, 9000, 0); f.write(8000, 10) }},
		{"a close", func(f *file) { f.write(5000, 400); f.reopen(0); f.write(5100, 1000); f.reopen(1); f.write(10, 10) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			points := 0
			for first, more := 0, true; more; first++ {
				step := 1
				if testing.Short() {
					step = 7
				}
				for second := 0; ; second += step {
					f := keptFile(t, 5000, first, second)
					tc.run(f)
					if d := f.c.h.data[f.ino]; len(d) < len(f.want) {
						f.c.h.data[f.ino] = append(bytes.Clone(d), make([]byte, len(f.want)-len(d))...) // holes read as zeros
					}
					f.check(fmt.Sprintf("%s, crashes %d and %d", tc.name, first, second))
					points++
					if left := len(f.c.at); left > 0 {
						more = left == 1
						break
					}
				}
			}
			t.Logf("%d pairs", points)
		})
	}
}

// Review: a release before this one says nothing but Lost. A daemon that writes a state naming a generation before its first session
// passes that on without Untold, and the next successor takes it for a write kept and flushed.
func TestReviewALossOfAnOlderStateOutlivesTwoSuccessors(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: newArea(t, 16<<20, 16)}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 1, Ino: 5, Lost: true}}, nil, 0)
	hs := g.Handles(nil)
	a := newArea(t, 16<<20, 16)
	g = NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	g.Resume(7, 11, fuseproto.Params{}, hs, nil, 0)
	g.ResumeKept(1, nil)
	g.SetGrants(&meta.GrantClient{}, 1<<20)
	g.SetSession(ctx, 7, meta.SessionLease, &MountOutput{})
	if g.m.handles[1].lost == 0 {
		t.Error("the handle's loss is dropped in silence")
	}
}

// Review: the append of TestAKeptAppendOutlivesAnUndoingWhoseCallerCantBeTold, but fsynced before the crash, so that no entry holds how
// far it was moved: a daemon that lives on refuses the truncate, its successor cuts the synced append.
func TestReviewASyncedAppendOutlivesAnUndoingAfterARestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		h, ino, fh := sharedLog(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20, Size: 3*pieceLen + 100, Kept: newArea(t, 16<<20, 16)}, true)
		h.ok(h.datasync(ino, fh))
		if restart {
			h.keptSuccessor(true)
		}
		errno, _ := h.cutAlone(ino, fh, 2*pieceLen)
		t.Logf("restarted %t: the truncate answered %d", restart, errno)
		if size := h.attr(ino).Size; size != 3*pieceLen {
			t.Errorf("restarted %t: the truncate answered %d and cut the synced append: %d bytes", restart, errno, size)
		}
	}
}

// try is call for a request that may fail: it returns the errno of the answer.
func (c *crashes) try(r fuseproto.Request) int32 {
	h := c.h
	h.unique += 2
	r.Unique = h.unique
	for !c.lives(func() { h.now++; h.m.Request(&h.ctx, h.now, &r, &h.out); h.serve() }) {
		for !c.lives(func() { h.takeOver(c.a.state, c.a.state.session) }) {
		}
		if h.answered(r.Unique&^fuseproto.UniqueResend) || h.answered(r.Unique) {
			break
		}
		r.Unique |= fuseproto.UniqueResend
	}
	if u := r.Unique &^ fuseproto.UniqueResend; h.answered(u) {
		r.Unique = u
	}
	errno, _ := h.reply(r.Unique)
	return errno
}

// Review: the disks refuse a kept write's flush, once or until an fsync answered, with a crash at each step and a second at each of what
// follows: an fsync answers 0 only with the bytes stored, each handle is told once, and no more once it was.
func TestReviewARefusedFlushIsToldOnceWhicheverStepADaemonDiesAt(t *testing.T) {
	for _, always := range []bool{false, true} {
		told, stored := 0, 0
		for first, more := 0, true; more; first++ {
			for second := 0; ; second++ {
				name := fmt.Sprintf("always %t, crashes %d and %d", always, first, second)
				f := keptFile(t, 5000, first, second)
				h := f.c.h
				refusals := 0
				h.noRoom = func(c ChunkCall) bool {
					if !c.Granted || !always && refusals > 0 {
						return false
					}
					refusals++
					return true
				}
				f.write(4000, 2000)
				sync := func(i int) int32 {
					return f.c.try(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: f.ino, Fh: f.fhs[i]})
				}
				e0 := sync(0)
				h.noRoom = nil
				has := h.attr(f.ino).Size == 6000 && len(h.data[f.ino]) >= 6000 && bytes.Equal(h.data[f.ino][:6000], f.want)
				if e0 == 0 && !has || always && e0 == 0 {
					t.Fatalf("%s: the fsync answered 0 and the store has %d bytes, the write in it: %t", name, h.attr(f.ino).Size, has)
				}
				left := len(f.c.at)
				e1 := sync(1)
				if e0 != 0 {
					told++
					if e1 == 0 {
						t.Errorf("%s: the other handle is not told", name)
					}
				} else {
					stored++
					if e1 != 0 {
						t.Errorf("%s: the other handle is told %d of a loss that did not happen", name, e1)
					}
				}
				for i := range f.fhs {
					if e := sync(i); e != 0 {
						t.Errorf("%s: handle %d is told %d again", name, i, e)
					}
					if e := f.c.try(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: f.ino, Fh: f.fhs[i], Size: 100}); e != 0 {
						t.Errorf("%s: a read through handle %d fails with %d after its fsync told", name, i, e)
					}
				}
				if t.Failed() {
					return
				}
				if left > 0 {
					more = left == 1
					break
				}
			}
		}
		t.Logf("always %t: told %d, stored %d", always, told, stored)
	}
}

// Review: appends of two nodes under the file's lock, each node's kernel told of no other's, with a crash of the first at every step.
func TestReviewAppendsOfTwoNodesUnderTheLockAcrossCrashes(t *testing.T) {
	for first, more := 0, true; more; first++ {
		for second := 0; ; second += 3 {
			f := keptFile(t, 5000, first, second)
			h := f.c.h
			other := otherNode(h)
			other.point = nil
			ofh := other.open(f.ino).Fh
			f.appends = true
			for i := range 2 {
				f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false))
				f.write(0, 300)
				f.write(0, 200)
				f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockUnlock, false))
				other.ok(other.send(lk(fuseproto.OpSetlk, f.ino, ofh, 9, 0, wholeFile, fuseproto.LockWrite, false)))
				data := bytes.Repeat([]byte{0xe0 + byte(i)}, 100)
				other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: f.ino, Fh: ofh, Size: 100, Data: data, Flags: openAppend}))
				other.ok(other.send(lk(fuseproto.OpSetlk, f.ino, ofh, 9, 0, wholeFile, fuseproto.LockUnlock, false)))
				f.want = append(f.want, data...)
			}
			f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false))
			f.dirty = false
			f.check(fmt.Sprintf("crashes %d and %d", first, second))
			if left := len(f.c.at); left > 0 {
				more = left == 1
				break
			}
		}
	}
}

// Review: which calls, their Txn stored and its answer lost under two daemons in a row, the third answers with an error though nothing was
// lost; the fix of 7e8daca4 covers a commit's.
func TestReviewEachCallResentAcrossTwoCrashesSucceeds(t *testing.T) {
	setattr := func(s fuseproto.Setattr) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: s}
	}
	for name, r := range map[string]fuseproto.Request{
		"flush":          {Opcode: fuseproto.OpFlush},
		"fsync":          {Opcode: fuseproto.OpFsync},
		"utimes":         setattr(fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: 9}),
		"chmod":          setattr(fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}),
		"chmod, utimes":  setattr(fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrMtime, Mode: 0o600, Mtime: 9}),
		"truncate":       setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 50}),
		"truncate up":    setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 5000}),
		"fallocate":      {Opcode: fuseproto.OpFallocate, Length: 9000},
		"fallocate keep": {Opcode: fuseproto.OpFallocate, Length: 9000, OpFlags: fuseproto.FallocKeepSize},
		"write far":      {Opcode: fuseproto.OpWrite, Offset: 9 << 20, Size: 10, Data: pattern(10)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, pattern(100)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ok(h.write(ino, fh, 0, pattern(10)))
			r.NodeID, r.Fh = ino, fh
			send := h.send
			for i := range 2 {
				h.held = true
				r.Unique = send(r) &^ fuseproto.UniqueResend
				landed := false
				for n := 0; !landed && n < 50; h.serve() {
					n++
					switch {
					case len(h.openers) > 0:
						h.answerNext()
					case len(h.reads) > 0:
						rd := h.reads[0]
						h.reads = h.reads[1:]
						h.answerRead(rd)
					case len(h.chunks) > 0:
						c := h.chunks[0]
						h.chunks = h.chunks[1:]
						h.answerChunk(c)
					case len(h.sent) > 0:
						s := h.sent[0]
						h.sent = h.sent[1:]
						if res := h.apply(s.Txn); res.Replayed {
							h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
						} else {
							landed = res.FailedCheck == -1
						}
					default:
						n = 50
					}
				}
				if !landed {
					t.Logf("daemon %d stores nothing anew", i)
				}
				h.held, h.openers, h.chunks = false, nil, nil
				h.successor(h.m.Handles(nil), h.m.Locks(nil))
				send = h.resend
			}
			errno, _ := h.reply(h.resend(r))
			if errno != 0 {
				t.Errorf("answered %d; the file is %d bytes, mode %o, mtime %d", errno, h.attr(ino).Size, h.attr(ino).Mode, h.attr(ino).Mtime)
			}
		})
	}
}

// Review: random calls on three files of a volume of 256 KiB, alone or three at once, with restarts of the daemon between them, its buffers
// kept or its files synced before: no call that fits is refused, and what the files hold never passes the volume's size.
func TestReviewAVolumesSizeHoldsAcrossRestarts(t *testing.T) {
	const size = 256 << 10
	refused, restarts := 0, 0
	for seed := range uint64(400) {
		r := rand.New(rand.NewPCG(seed, 9))
		cfg := Config{Size: size}
		kept, stale := seed%2 == 0, seed%4 > 1
		if kept {
			cfg = keptConfig(t)
			cfg.Size = size
		}
		h := newMount(t, cfg)
		h.ctx.Now = 1
		var inos, fhs, sizes [3]uint64
		for i := range inos {
			inos[i], fhs[i] = h.create(meta.RootInode, fmt.Sprint("f", i))
		}
		total := func() uint64 { return sizes[0] + sizes[1] + sizes[2] }
		one := func() (fuseproto.Request, int, uint64) {
			i, n := r.IntN(3), uint64(1+r.IntN(48<<10))
			q := fuseproto.Request{NodeID: inos[i], Fh: fhs[i]}
			var end uint64
			switch r.IntN(6) {
			case 0:
				end = uint64(r.IntN(100 << 10))
				q.Opcode, q.Setattr = fuseproto.OpSetattr, fuseproto.Setattr{Valid: handleSize, Fh: fhs[i], Size: end}
				return q, i, end
			case 1:
				q.Opcode, q.Length = fuseproto.OpFallocate, n
				end = max(sizes[i], n)
			case 2:
				j := (i + 1) % 3
				if n = min(n, sizes[j]); n == 0 {
					return one2(q, i, sizes[i])
				}
				q = fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: inos[j], Fh: fhs[j], OutNodeID: inos[i], OutFh: fhs[i], OutOffset: sizes[i] / 2, Length: n}
				end = max(sizes[i], sizes[i]/2+n)
			default:
				q.Opcode, q.Size, q.Data = fuseproto.OpWrite, uint32(n), pattern(int(n))
				q.Offset = min(sizes[i], uint64(r.IntN(100<<10)))
				end = max(sizes[i], q.Offset+n)
			}
			return q, i, end
		}
		for step := range 40 {
			switch r.IntN(4) {
			case 0:
				for i := range inos {
					if !kept || r.IntN(2) == 0 {
						h.ok(h.sync(fuseproto.OpFsync, inos[i], fhs[i]))
					}
				}
				restarts++
				if kept {
					h.keptSuccessor(true)
				} else {
					h.successor(h.m.Handles(nil), h.m.Locks(nil))
				}
			case 1:
				// Three appends at once, one to each file, before the daemon knows a thing.
				h.held = true
				var us [3]uint64
				n := uint64(1 + r.IntN(40<<10))
				for i := range us {
					us[i] = h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: inos[i], Fh: fhs[i], Offset: sizes[i], Size: uint32(n), Data: pattern(int(n))})
				}
				h.finish()
				short := false
				for i := range us {
					if errno, _ := h.reply(us[i]); errno == 0 {
						sizes[i] += n
					} else if errno != int32(ENOSPC) {
						t.Fatalf("seed %d, step %d: errno %d", seed, step, errno)
					} else {
						refused++
						short = true
					}
				}
				if short && !stale && total()+n <= size {
					t.Fatalf("seed %d, step %d: one of three writes of %d refused with %d of %d used", seed, step, n, total(), size)
				}
			default:
				q, i, end := one()
				errno, _ := h.reply(h.send(q))
				h.punch(inos[i], h.m.key(nil, inos[i], meta.SlotPurge, nil))
				fits := end <= sizes[i] || total()-sizes[i]+end <= size
				switch {
				case errno == 0:
					sizes[i] = end
				case errno == int32(ENOSPC):
					if refused++; fits && !stale {
						t.Fatalf("seed %d, step %d: %v to %d of a file of %d refused with %d of %d used", seed, step, q.Opcode, end, sizes[i], total(), size)
					}
				default:
					t.Fatalf("seed %d, step %d: %v fails with %d", seed, step, q.Opcode, errno)
				}
			}
			if total() > size {
				t.Fatalf("seed %d, step %d: %d bytes in a volume of %d", seed, step, total(), size)
			}
			// The usage may be StatfsCache old, so that a call after a truncate can be refused though it fits.
			if !stale || r.IntN(3) == 0 {
				h.ctx.Now += StatfsCache
			}
		}
	}
	t.Logf("%d calls refused, %d restarts", refused, restarts)
	if refused == 0 || restarts == 0 {
		t.Error("nothing tried")
	}
}

func one2(q fuseproto.Request, i int, end uint64) (fuseproto.Request, int, uint64) {
	q.Opcode, q.Length = fuseproto.OpFallocate, max(end, 1)
	return q, i, max(end, 1)
}

// Review: a file past the index's bound that got a place before the state could say so lost nothing: state in, a full index and a file with
// writes in none, as the last state says; events, the other file's fsync and one more write, whose entry holds both, and a crash before the next state;
// state out, both writes, and no loss told.
func TestReviewAFileThatGotAPlaceAfterTheLastStateLostNothing(t *testing.T) {
	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h := newMount(t, cfg)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	st := h.m.cfg.Kept.(*area).stateNow()
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	h.ok(h.write(g, gh, 100, pattern(50)))
	h.takeOver(st, st.session)
	h.ok(h.sync(fuseproto.OpFsync, g, gh))
	if a := h.attr(g); a.Size != 150 || !bytes.Equal(h.data[g][:150], append(pattern(100), pattern(50)...)) {
		t.Errorf("the file is %d bytes", a.Size)
	}
}

// Review: a handle of a session the mount left keeps no chunk of its file from being freed, so an entry of a file only such a one is open on is
// dropped and told, as one of a file no handle names.
func TestReviewAFencedHandleKeepsNoBuffer(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("synced")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 3, []byte("kept write")))
	st := h.m.cfg.Kept.(*area).stateNow()
	for i := range st.handles {
		st.handles[i].Fenced = true
	}
	h.takeOver(st, st.session)
	h.wantDropped("a fenced handle", ino, []byte("synced"))
}

// Review: while a handle is still to be told of an older loss, a file opened again is read around the page cache, by a successor that goes on with
// a kept write of it as by the daemon before: the pages that handle's reads left there may be from before the loss.
func TestReviewAnOpenBesideAnUntoldHandleIsDirectAfterACrashToo(t *testing.T) {
	for _, crash := range []bool{false, true} {
		h := newMount(t, keptConfig(t))
		ino, a := h.create(meta.RootInode, "f")
		b := h.openAs(ino, rdwr).Fh
		h.ok(h.write(ino, a, 0, pattern(64)))
		h.held = true
		u := h.sync(fuseproto.OpFsync, ino, b)
		h.held = false
		h.flushRefused()
		h.errno(u, ENOSPC)
		h.ok(h.write(ino, b, 0, pattern(64)))
		if crash {
			h.keptSuccessor(true)
		}
		if o := h.openAs(ino, rdwr); o.Flags&fuseproto.OpenDirectIO == 0 {
			t.Errorf("crash %t: the open answers flags %#x, not direct", crash, o.Flags)
		}
	}
}

// Review: the log names a dropped buffer's file once, and only if no process has it open to hear of the loss: state in, a kept write of a file that is
// open, or whose release the daemon had begun; the session ends, or the area can't give the bytes.
func TestReviewADroppedBufferIsLoggedOnceWhereNobodyHearsOfIt(t *testing.T) {
	for _, ended := range []bool{false, true} {
		for _, unheld := range []bool{false, true} {
			h := newMount(t, keptConfig(t))
			a := h.m.cfg.Kept.(*area)
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, []byte("synced")))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ok(h.write(ino, fh, 3, []byte("kept write")))
			st := a.stateNow()
			st.handles[0].Unheld = unheld
			session := st.session
			if ended {
				session = 9
			} else {
				e := a.entries[h.m.nodes[ino].entry.Index]
				a.BufPool.Free(e.Buf)
				a.entries[e.Index] = Entry{Index: e.Index, Ino: ino}
			}
			h.takeOver(st, session)
			want := 0
			if unheld {
				want = 1
			}
			if len(h.m.losses) != want {
				t.Errorf("ended %t, being released %t: the log names %+v, want %d", ended, unheld, h.m.losses, want)
			}
		}
	}
}

// Review: a file past the index's bound whose last handle is being released as its daemon dies lost its writes, which the log names, as nobody
// has it open to be told: state in, that handle and one write; state out, the loss counted and the next open's fsync failed.
func TestReviewAReleasedFilePastTheIndexIsNotLostInSilence(t *testing.T) {
	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h := newMount(t, cfg)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	h.held = true
	h.release(g, gh)
	st := h.m.cfg.Kept.(*area).stateNow()
	h.held = false
	h.takeOver(st, st.session)
	h.wantLost(g)
	h.errno(h.sync(fuseproto.OpFsync, g, h.openAs(g, rdwr).Fh), EIO)
}

// Review: a mount whose state lists no handle at all, only an entry, still drops and tells of what the entry holds.
func TestReviewAMountWithNoHandleDropsWhatWasKept(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	a := newArea(t, 16<<20, 16)
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	buf, err := a.Alloc(4096)
	if err != nil {
		t.Fatal(err)
	}
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.ResumeKept(1, []Entry{{Index: 1, Ino: 5, Buf: buf, Size: 4096, Hi: 100, End: 100, Ctime: 1}})
	grants := &meta.GrantClient{}
	g.SetGrants(grants, 1<<20)
	g.SetSession(ctx, 7, meta.SessionLease, &MountOutput{})
	if _, n, _ := grants.Granted(1); n != 0 || len(g.Unreported(nil)) != 1 || len(g.Losses(nil)) != 1 {
		t.Errorf("%d blocks count as buffered, the state's losses are %+v; did %v", n, g.Unreported(nil), a.log)
	}
}

// Review: a handle that turns O_DIRECT after its open (fcntl) is so in the state written before its first direct WRITE's answer.
func TestReviewAHandleThatTurnsDirectIsSoInTheNextState(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, core.BlockSize)))
	h.m.changed = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: core.BlockSize, Data: make([]byte, core.BlockSize), Flags: openDirect}))
	if hs := h.m.Handles(nil); !h.m.changed || !hs[0].ODirect {
		t.Errorf("changed %t, the handle %+v", h.m.changed, hs[0])
	}
}
