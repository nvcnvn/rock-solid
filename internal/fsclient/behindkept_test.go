package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A successor's first heartbeat reports the blocks of every buffer it took, for which the leader leaves room.
func TestASuccessorReportsTheBlocksOfEveryKeptBuffer(t *testing.T) {
	a := newArea(t, 16<<20, 16)
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	e := Entry{Index: 1, Ino: 5, End: 2*edge + 100, Ctime: 1}
	for i := range e.Spans {
		buf, err := a.Alloc(4096)
		if err != nil {
			t.Fatal(err)
		}
		at := uint64(i) * edge
		e.Spans[i] = Span{Buf: buf, Size: 4096, At: at, Base: at, Hi: at + 100}
	}
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.ResumeKept(1, []Entry{e})
	grants := &meta.GrantClient{}
	g.SetGrants(grants, 1<<20)
	if _, n, _ := grants.Granted(1); n != KeptSpans {
		t.Errorf("%d blocks count as buffered, want %d", n, KeptSpans)
	}
	live := a.BufPool.(interface{ Live() int }).Live
	// No handle is open on the file, so all is dropped and given back.
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	a.machine = func() *Machine { return g.m }
	g.SetSession(ctx, 7, meta.SessionLease, &MountOutput{})
	if _, n, _ := grants.Granted(1); n != 0 || live() != 0 {
		t.Errorf("once they are dropped %d blocks count as buffered and %d buffers stay", n, live())
	}
}

// A file the kernel forgot while its chunks were on their way is forgotten once they landed.
func TestAFileForgottenWithChunksInFlightGoesOnceTheyLanded(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.three(t)
	b.m.SetSession(99, &b.out)
	b.serve()
	for _, fh := range b.fhs {
		b.release(b.ino, fh)
	}
	b.m.forget(b.ino, 1<<30)
	b.lands()
	if b.m.nodes[b.ino] != nil {
		t.Error("the node stays")
	}
}

// A drain that waits for two chunks in flight names, asked again, one a disk has yet to answer.
func TestADrainNamesTheChunkInFlightThatNoDiskAnswered(t *testing.T) {
	for landed := range 2 {
		b := newBehind(t, 16<<20)
		b.ok(b.put(edge-100, 100, 'a'))
		b.ok(b.put(2*edge-100, 100, 'b'))
		a := &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: b.ino, Ctime: b.attr(b.ino).Ctime}
		b.m.Drain(&b.ctx, a, &b.out)
		b.serve()
		b.one(landed, false)
		b.regs = nil
		b.m.Drain(&b.ctx, a, &b.out)
		b.serve()
		if len(b.regs) != 1 || b.regs[0].Reg != meta.RegDraining || b.regs[0].Chunk != uint32(1-landed) {
			t.Errorf("chunk %d landed: asked again, the mount answers %+v, want that chunk %d is out", landed, b.regs, 1-landed)
		}
		b.lands()
	}
}

// A chunk no disk answers is as old as its flush, though others land beside it all the while.
func TestAStuckChunkIsTheOldestRequestThoughOthersLand(t *testing.T) {
	b := newBehind(t, 32<<20)
	b.ctx.Now = 1_000_000
	b.ok(b.put(edge-100, 100, 'a'))
	b.ctx.Now += 1_000_000
	b.ok(b.put(2*edge-100, 100, 'b'))
	for i := range 40 {
		b.ctx.Now += 1_000_000
		u := b.put((3-i%2)*edge-100, 100, 'c')
		b.one(1, false)
		b.ok(u)
	}
	if name, since := b.m.Oldest(); since != 1_000_000 {
		t.Errorf("the oldest request is %q since %d, want the first chunk's, since 1000000", name, since)
	}
	b.one(0, false)
	if name, since := b.m.Oldest(); since != b.ctx.Now {
		t.Errorf("once it landed the oldest is %q since %d, want the last chunk's, since %d", name, since, b.ctx.Now)
	}
}

// A stream whose chunks go out one at a time, as beside six files with a few unsynced bytes, is no older than the chunk on its way.
func TestAStreamOfOneChunkAtATimeIsNoStuckRequest(t *testing.T) {
	b := newBehind(t, 32<<20)
	b.slowDisks = false
	for i := range 6 {
		ino, fh := b.create(meta.RootInode, string(rune('1'+i)))
		b.ok(b.write(ino, fh, 0, []byte("x")))
		b.ok(b.sync(fuseproto.OpFsync, ino, fh))
		b.ok(b.write(ino, fh, 0, []byte("y")))
	}
	b.slowDisks = true
	b.ctx.Now = 1_000_000
	b.ok(b.put(edge-100, 100, 'a'))
	for i := range 40 {
		b.ctx.Now += 1_000_000
		u := b.put((2+i%2)*edge-100, 100, 'c')
		if b.answered(u) || len(b.chunks) != 1 {
			t.Fatalf("write %d: answered %v with %d chunks out, want it to wait for one", i, b.answered(u), len(b.chunks))
		}
		b.one(0, false)
		b.ok(u)
	}
	if name, since := b.m.Oldest(); since != b.ctx.Now {
		t.Errorf("with one chunk landed each second the oldest request is %q for %d s, want the chunk sent last", name, (b.ctx.Now-since)/1_000_000)
	}
}
