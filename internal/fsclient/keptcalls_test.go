package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// resize is a truncate(2) of f to n bytes, and the purge it leaves.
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

// The calls TestASuccessorGoesOnWithItsPredecessorsBuffer leaves out, over a kept buffer: state in, a synced file with two handles; events,
// a write that is buffered, then a truncate, a punch, a zeroed range, an allocation or a close, and a write over it, with a crash at each step and a
// second at every third of those that follow, a different third for each first; state out, what a daemon that never died leaves.
func TestEveryCallThatResizesAFileGoesOnOverItsKeptBuffer(t *testing.T) {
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
				for second := first % 3; ; second += 3 {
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

// The disks refuse a kept write's flush, once or until an fsync answered, with a crash at each step and a second at each of what
// follows: an fsync answers 0 only with the bytes stored, each handle is told once, and no more once it was.
func TestARefusedFlushIsToldOnceWhicheverStepADaemonDiesAt(t *testing.T) {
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

// Appends of two nodes in turn under the file's lock, each node's kernel told of none of the other's, all stay, each once and in
// order, with a crash of the first node's daemon at every step and a second at every third of what follows.
func TestAppendsOfTwoNodesUnderTheLockStayAcrossCrashes(t *testing.T) {
	for first, more := 0, true; more; first++ {
		for second := first % 3; ; second += 3 {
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

// The append of TestAKeptAppendOutlivesAnUndoingWhoseCallerCantBeTold, but synced before the crash, so that no entry holds how
// far it was moved: a daemon that lives on keeps it from the kernel's undoing of a failed direct write, and so does its successor.
func TestASyncedAppendOutlivesAnUndoingAfterARestart(t *testing.T) {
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

// A call whose Txn is stored and whose answer is lost under two daemons in a row is answered 0 by the third, as nothing was lost.
func TestEachCallResentAcrossTwoCrashesSucceeds(t *testing.T) {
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
