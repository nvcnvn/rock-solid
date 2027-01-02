package fsclient

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// kept is the entries of a that count for state st, by place, as the reader of an area gives them to a successor.
func (a *area) kept(st *keptState) []Entry {
	es := slices.DeleteFunc(slices.Collect(maps.Values(a.entries)), func(e Entry) bool { return a.gens[e.Index] != st.gen || !a.whole(&e) })
	slices.SortFunc(es, func(x, y Entry) int { return cmp.Compare(x.Index, y.Index) })
	return es
}

// takeOver replaces h's daemon by one that takes state st and the entries of its area, as Mount.take does, under session, st's
// or, once that ended, another.
func (h *mount) takeOver(st *keptState, session uint64) {
	h.t.Helper()
	a := h.m.cfg.Kept.(*area)
	if a.rose != nil {
		a.rose()
	}
	h.reads, h.sent, h.chunks, h.openers, h.out, a.late = nil, nil, nil, nil, Output{}, nil
	inc := h.m.inc + 2
	es := a.kept(st)
	for i, e := range a.entries {
		if a.gens[i] != st.gen {
			delete(a.entries, e.Index)
		}
	}
	h.m.cfg.Grants = granted(0, 64)
	for _, e := range es {
		for _, s := range e.Spans {
			h.m.cfg.Grants.Adopt(0, blocks(s.Base, s.Hi))
		}
	}
	h.m.cfg.Session = session
	p := h.m.plant
	h.m = New(h.m.cfg)
	h.m.plant, a.m, a.gen = p, h.m, st.gen
	h.m.left = meta.SessionLease
	h.m.nextFh, h.m.lockVal, h.m.inc, h.m.incAt = inc<<40, []byte{byte(inc)}, inc, inc
	h.m.adoptAppends(st.appends)
	hs, ended := slices.Clone(st.handles), session != st.session
	for i := range hs {
		hs[i].Fenced = hs[i].Fenced || ended
	}
	drop := h.m.adoptKept(hs, es, ended, &h.out)
	h.m.adoptUnreported(st.unreported)
	if ended {
		h.m.leave(st.locks)
	} else {
		h.m.adoptLocks(st.locks, &h.out)
	}
	h.m.dropKept(drop, ended)
	h.serve()
}

// crash ends the daemon in the middle of whatever it does.
type crash struct{}

// crashes ends h's daemon at each of at, the number of the point counted from the crash before. took is the entries
// its successors took, covered how many of them named a size alone that the store had already.
type crashes struct {
	h       *mount
	a       *area
	at      []int
	n       int
	took    []Entry
	covered int
}

func crashAt(h *mount, at ...int) *crashes {
	a := h.m.cfg.Kept.(*area)
	a.current()
	h.m.changed = false
	a.state = a.stateNow()
	c := &crashes{h: h, a: a, at: at}
	h.point, a.point = c.point, c.point
	return c
}

func (c *crashes) point() {
	if len(c.at) == 0 {
		return
	}
	if c.n == c.at[0] {
		c.at, c.n = c.at[1:], 0
		panic(crash{})
	}
	c.n++
}

// lives runs f and reports whether the daemon outlived it.
func (c *crashes) lives(f func()) (lives bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crash); !ok {
				panic(r)
			}
			if c.a.fell != nil {
				c.a.fell()
			}
		}
	}()
	f()
	return true
}

// call has a process make call r, through however many daemons it takes, the kernel sending it again to each until one
// answers, and returns the answer.
func (c *crashes) call(r fuseproto.Request) []byte {
	h := c.h
	h.t.Helper()
	h.unique += 2
	r.Unique = h.unique
	for first := true; ; first = false {
		if !first {
			r.Unique |= fuseproto.UniqueResend
		}
		h.now++
		if !c.lives(func() { h.m.Request(&h.ctx, h.now, &r, &h.out); h.serve() }) {
			c.next()
		} else if h.answered(r.Unique) || c.land() {
			break
		}
		if h.answered(r.Unique) {
			break
		}
	}
	return h.ok(r.Unique)
}

// next has a successor take over, or as many as it takes until one lives.
func (c *crashes) next() {
	for down := true; down; {
		for _, e := range c.a.kept(c.a.state) {
			c.took = append(c.took, e)
			if !e.Holds() && e.End <= c.h.attr(e.Ino).Size {
				c.covered++
			}
		}
		down = !c.lives(func() { c.h.takeOver(c.a.state, c.a.state.session) })
	}
}

// land has slow disks take the writes they were sent, those sent meanwhile too, and reports whether one daemon outlived it.
func (c *crashes) land() bool {
	h, lived := c.h, true
	for len(h.chunks) > 0 {
		w := h.chunks[0]
		h.chunks = h.chunks[1:]
		if !c.lives(func() { h.answerChunk(w); h.serve() }) {
			lived = false
			c.next()
		}
	}
	return lived
}

// file is a file two handles are open on and what it is to hold; mtime is the stored one at the last fsync, and dirty says
// that it was written since.
type file struct {
	c       *crashes
	ino     uint64
	fhs     [2]uint64
	want    []byte
	stamp   byte
	appends bool
	mtime   int64
	dirty   bool
}

func (f *file) write(off, n int) {
	f.c.h.t.Helper()
	f.stamp++
	data := bytes.Repeat([]byte{f.stamp}, n)
	r := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: f.ino, Fh: f.fhs[0], Offset: uint64(off), Size: uint32(n), Data: data}
	if f.appends {
		off = len(f.want)
		r.Offset, r.Flags = 0, openAppend // what the kernel of a node that heard of no write holds
	}
	f.c.call(r)
	f.dirty = true
	f.want = append(f.want, make([]byte, max(0, off+n-len(f.want)))...)
	copy(f.want[off:], data)
}

func (f *file) sync(fh int) {
	f.c.h.t.Helper()
	f.c.call(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: f.ino, Fh: f.fhs[fh]})
	a := f.c.h.attr(f.ino)
	if f.dirty && a.Mtime <= f.mtime {
		f.c.h.t.Fatalf("crashes %v to come: an fsync of writes left the mtime where it was, so another node keeps its old pages", f.c.at)
	}
	f.mtime, f.dirty = a.Mtime, false
}

// check wants every read and the size through each handle, and what an fsync leaves in the store, to be the
// file's.
func (f *file) check(when string) {
	h := f.c.h
	h.t.Helper()
	for i, fh := range f.fhs {
		got := f.c.call(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: f.ino, Fh: fh, Size: uint32(len(f.want) + 100)})
		if !bytes.Equal(got, f.want) {
			h.t.Fatalf("%s: handle %d reads %d bytes, want %d", when, i, len(got), len(f.want))
		}
		end := f.c.call(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: f.ino, Fh: fh, Offset: uint64(len(f.want) - 1), OpFlags: fuseproto.SeekHole})
		if !bytes.Equal(end, fuseproto.AppendLseek(nil, 0, uint64(len(f.want)))[fuseproto.OutHeaderSize:]) {
			h.t.Fatalf("%s: handle %d has its end at %x, want %d", when, i, end, len(f.want))
		}
	}
	f.sync(1)
	f.sync(0)
	if a := h.attr(f.ino); a.Size != uint64(len(f.want)) || !bytes.Equal(h.data[f.ino][:a.Size], f.want) {
		h.t.Fatalf("%s: after an fsync the store has %d bytes, want %d", when, a.Size, len(f.want))
	}
	if len(f.c.a.entries) != 0 {
		h.t.Fatalf("%s: after an fsync the area holds %+v", when, f.c.a.entries)
	}
	if _, buffered, _ := h.m.cfg.Grants.Granted(0); buffered != 0 || h.m.wbBytes != 0 {
		h.t.Fatalf("%s: after an fsync %d blocks and %d bytes count as buffered", when, buffered, h.m.wbBytes)
	}
	if ls := h.m.Unreported(nil); len(ls) != 0 || h.m.lostFiles != 0 {
		h.t.Fatalf("%s: a loss is noted: %+v", when, ls)
	}
}

func keptConfig(t testing.TB) Config {
	return Config{Grants: granted(0, 64), WriteBack: 1 << 20, Kept: newArea(t, 16<<20, 16)}
}

// keptFile is a file of n synced bytes in a mount that keeps its buffers.
func keptFile(t testing.TB, n int, at ...int) *file { return keptFileIn(t, keptConfig(t), n, at...) }

func keptFileIn(t testing.TB, cfg Config, n int, at ...int) *file {
	h := newMount(t, cfg)
	ino, fh := h.create(meta.RootInode, "f")
	f := &file{ino: ino, fhs: [2]uint64{fh, h.openAs(ino, rdwr).Fh}, want: bytes.Repeat([]byte{'.'}, n)}
	h.ok(h.write(ino, fh, 0, f.want))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	f.c, f.mtime = crashAt(h, at...), h.attr(ino).Mtime
	return f
}

// Whichever step of a write, a flush or a commit a daemon dies at, its successor's reads, size and fsyncs are those of
// a daemon that never died: state in, a synced file with two handles; events, writes that are buffered, join, overwrite
// and grow the buffer, lie apart from it and are sent through, fsyncs, or appends under a lock, with a crash before one store, state write,
// answer or call, or between a call and its answer; state out, the same bytes and size through both handles, every
// call answered 0, the store right after an fsync and no entry left.
func TestASuccessorGoesOnWithItsPredecessorsBuffer(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(f *file)
	}{
		{"inside the size", func(f *file) { f.write(100, 200); f.write(250, 100); f.sync(1); f.write(0, 10) }},
		{"past the size", func(f *file) { f.write(5000, 200); f.write(5100, 5000); f.sync(0); f.write(10000, 300) }},
		{"apart", func(f *file) { f.write(100, 200); f.write(4500, 1500); f.write(50, 20) }},
		{"sent through", func(f *file) {
			f.write(5000, 100)
			f.c.h.m.cfg.WriteBack = 0
			f.write(5050, 100)
			f.write(20, 20)
			f.sync(1)
		}},
		{"appended under a lock", func(f *file) {
			f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false))
			f.appends = true
			f.write(0, 200)
			f.write(0, 5000)
			f.sync(0)
			f.write(0, 10)
		}},
	} {
		var bytesKept, sizeKept, covered, points int
		for k := 0; ; k++ {
			f := keptFile(t, 5000, k)
			tc.run(f)
			f.check(fmt.Sprintf("%s, crash %d", tc.name, k))
			if len(f.c.at) != 0 {
				points = k
				break
			}
			for _, e := range f.c.took {
				if e.Holds() {
					bytesKept++
				} else {
					sizeKept++
				}
			}
			covered += f.c.covered
		}
		if points < 20 || bytesKept == 0 || tc.name != "inside the size" && (sizeKept == 0 || covered == 0) {
			t.Errorf("%s: of %d crashes, %d left bytes, %d a size alone, %d one the store had", tc.name, points, bytesKept, sizeKept, covered)
		}
	}
}
