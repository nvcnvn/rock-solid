package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (h *mount) connectionGone() {
	h.m.connectionGone(&h.out)
	h.serve()
}

func (h *mount) quit() {
	h.m.quit(1, &h.out)
	h.serve()
}

// An unmount drops the RELEASEs the kernel had not sent, though it sent the WRITEs of the mappings
// before them. The mount commits each file all the same, buffered bytes too, and gives up its open:
// another node's next open reads what the process wrote last.
func TestAnEndedConnectionCommitsWhatItsOpenFilesAreOwed(t *testing.T) {
	for _, c := range []struct {
		name string
		back bool
		p    plants
	}{{"sent through", false, plants{}}, {"buffered", true, plants{}}, {"planted", false, plants{goneKeeps: true}}} {
		h := newMount(t, Config{})
		h.m.plant = c.p
		if c.back {
			h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 1024), 8<<20
		}
		other := otherNode(h)
		type file struct {
			ino uint64
			old int64
		}
		var files []file
		for i := range maxBackground + 2 {
			ino, fh := h.create(meta.RootInode, "f"+string(rune('0'+i)))
			h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
			h.ok(h.sync(fuseproto.OpFlush, ino, fh))
			files = append(files, file{ino, other.mtime(ino)})
			h.ok(h.write(ino, fh, uint64(i%2*64), words(2, int64(i%2*64), 64)))
		}
		h.regs = nil
		h.connectionGone()
		h.finish()
		missed := 0
		for i, f := range files {
			off := uint64(i % 2 * 64)
			if got := other.read(f.ino, other.open(f.ino).Fh, off, 64); other.mtime(f.ino) == f.old || !bytes.Equal(got, words(2, int64(off), 64)) {
				missed++
			}
		}
		if c.p.goneKeeps {
			if missed != len(files) {
				t.Errorf("%s: %d of %d files missed, want all", c.name, missed, len(files))
			}
			continue
		}
		if missed != 0 {
			t.Errorf("%s: another node misses the last writes of %d of %d files", c.name, missed, len(files))
		}
		if n := len(h.m.files); n != 0 || h.m.Pending() != 0 || len(h.m.owing(nil)) != 0 || len(h.regs) != len(files) {
			t.Errorf("%s: %d handles left, %d requests in hand, files %#x owed, %d of %d opens given up", c.name, n, h.m.Pending(), h.m.owing(nil), len(h.regs), len(files))
		}
		h.wantLost()
	}
}

// A WRITE in hand as the connection ends lands before its file's commit, which counts it.
func TestAWriteInHandAsTheConnectionEndsIsCommitted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.held = true
	h.write(ino, fh, 64, words(2, 64, 64))
	h.connectionGone()
	if len(h.regs) != 0 || h.m.handles[fh].unheld {
		t.Fatal("the handle was released with its WRITE in hand")
	}
	h.chunksLand()
	h.held = false
	h.finish()
	if a := otherNode(h).attr(ino); a.Size != 128 || len(h.m.files) != 0 {
		t.Fatalf("size %d after the unmount, not 128; %d handles left", a.Size, len(h.m.files))
	}
}

// The locks of an ended connection go, one a request was still waiting for included: no RELEASE or
// FLUSH comes to let them go.
func TestAnEndedConnectionLetsItsLocksGo(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, 9, fuseproto.LockWrite, false)))
	h.send(lk(fuseproto.OpSetlkw, ino, h.open(ino).Fh, 2, 0, wholeFile, fuseproto.LockWrite, true))
	h.connectionGone()
	h.finish()
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 4, 0, wholeFile, fuseproto.LockWrite, true)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	if n := h.m.Pending(); n != 0 {
		t.Errorf("%d requests in hand", n)
	}
}

// A daemon asked to stop commits the open files' writes, buffered ones too, and waits for no other:
// its successor finds no write lost. One with nothing owed waits for nothing.
func TestAStopCommitsTheWritesOfOpenFiles(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	flushed(h)
	h.held = true
	h.quit()
	if got := h.m.owing(nil); len(got) != 0 || h.m.Pending() != 0 {
		t.Fatalf("a stop with nothing owed waits for %#x, %d requests", got, h.m.Pending())
	}
	h = newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	if hs := h.m.Handles(nil); !hs[0].Lost {
		t.Fatal("the write was not buffered")
	}
	h.held = true
	h.quit()
	if got := h.m.owing(nil); !slices.Equal(got, []uint64{ino}) {
		t.Fatalf("the stop waits for %#x, not %#x", got, ino)
	}
	h.held = false
	h.finish()
	if hs := h.m.Handles(nil); len(h.m.owing(nil)) != 0 || hs[0].Lost || hs[0].Wrote {
		t.Fatalf("after the commit the stop waits for %#x and the successor adopts %+v", h.m.owing(nil), hs[0])
	}
	if a := otherNode(h).attr(ino); a.Size != 128 {
		t.Fatalf("size %d after the stop, not 128", a.Size)
	}
}

// A stop's commit that fails gives nothing up: the file is still open, so the successor commits it.
func TestAStopsFailedCommitLeavesTheClaimToTheSuccessor(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.held = true
	h.quit()
	h.refuse(meta.ErrHalted, false)
	h.held = false
	h.finish()
	if hs := h.m.Handles(nil); len(h.m.owing(nil)) != 0 || !hs[0].Wrote || hs[0].Lost {
		t.Fatalf("the stop waits for %#x and the successor adopts %+v", h.m.owing(nil), hs[0])
	}
}

// A stop behind a purge that never ends names the file it waits for, released or still open, before
// or after the connection ended.
func TestAStopBehindAStuckPurgeNamesItsFile(t *testing.T) {
	for _, gone := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := flushed(h)
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.truncatedElsewhere(ino)
		h.held = true
		if gone {
			h.connectionGone()
		}
		h.quit()
		h.settle()
		if got := h.m.owing(nil); !slices.Equal(got, []uint64{ino}) {
			t.Errorf("connection gone %v: the stop waits for %#x, not %#x", gone, got, ino)
		}
	}
}

// A stop whose connection ended with a mapping's last WRITE at the chunks, or at the raise before them,
// waits for it and then for its commit: the bytes land, but nobody else commits their size.
func TestAStopWaitsForAWriteInHandAsTheConnectionEnds(t *testing.T) {
	for _, off := range []uint64{64, 5 * core.ChunkSize} {
		h := newMount(t, Config{})
		ino, fh := flushed(h)
		h.held = true
		h.write(ino, fh, off, words(2, int64(off), 64))
		h.connectionGone()
		h.quit()
		for len(h.reads)+len(h.sent)+len(h.chunks) > 0 {
			if got := h.m.owing(nil); !slices.Equal(got, []uint64{ino}) && h.attr(ino).Size != off+64 {
				t.Fatalf("a WRITE at %d: before its commit the stop waits for %#x, not %#x", off, got, ino)
			}
			h.settleReads()
			for _, s := range h.takeSent() {
				h.answerTxn(s)
			}
			h.serve()
			h.chunksLand()
		}
		if got := h.m.owing(nil); len(got) != 0 || h.attr(ino).Size != off+64 {
			t.Errorf("a WRITE at %d: the stop ends waiting for %#x with size %d", off, got, h.attr(ino).Size)
		}
	}
}

// The bytes an unmount left in a file's buffer are counted once the disk refuses them.
func TestAFailedFlushAfterAnUnmountIsCounted(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.held = true
	h.connectionGone()
	h.flushRefused()
	if a := h.attr(ino); a.Size != 64 {
		t.Errorf("size %d after the unmount, not 64", a.Size)
	}
	h.wantLost(ino)
}

// A stop that comes after an unmount but before an adopting daemon has its session waits for what its
// predecessor's handles owe, and for no file of a fenced one or one with nothing owed.
func TestAStopBeforeTheFirstSessionWaitsForAnAdoptedCommit(t *testing.T) {
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 2)
	g.Resume(7, 2, fuseproto.Params{}, []Handle{{Fh: 1, Ino: 9, Unheld: true, Wrote: true}, {Fh: 2, Ino: 10, Lost: true},
		{Fh: 3, Ino: 10, Wrote: true}, {Fh: 4, Ino: 11}, {Fh: 5, Ino: 12, Fenced: true, Wrote: true}}, nil, 0)
	var out MountOutput
	h := newMount(t, Config{})
	g.Quit(&h.ctx, 1, &out)
	if got := g.Owing(nil); len(got) != 0 {
		t.Errorf("mounted, the stop waits for %#x, which a successor commits", got)
	}
	g.Gone(&h.ctx, &out)
	if got := g.Owing(nil); !slices.Equal(got, []uint64{9, 10}) {
		t.Errorf("unmounted, the stop waits for %#x, not the files 9 and 10", got)
	}
	g.SetSession(&h.ctx, 7, meta.SessionLease, &out)
	if got := g.Owing(nil); !slices.Equal(got, []uint64{9, 10}) {
		t.Errorf("under its session, before it serves, the stop waits for %#x, not the files 9 and 10", got)
	}
}

// A write answered while a stop waits for another file's commit is stored and committed by then: read after the stop, in hand
// before it, past the file's end or a copy's. So its next fsync succeeds at a successor of the same layout of the kept area and
// at one of another, which takes no buffer. One not answered by the stop is owed nothing there, and waits for the successor.
func TestAWriteAnsweredDuringAStopIsStored(t *testing.T) {
	const end = 3*edge + 200
	for _, c := range []struct {
		name   string
		off, n int
		copy   bool
	}{{"in place", 0, 50, false}, {"growing", end, 50, false}, {"filling a chunk", edge - 50, 50, false}, {"a copy", end, 50, true}} {
		for _, keep := range []bool{true, false} {
			for _, early := range []bool{true, false} {
				for _, plant := range []bool{false, true} {
					b := newBehind(t, 16<<20)
					b.m.plant.stopBuffers = plant
					b.slowDisks = false
					g, gfh := b.create(meta.RootInode, "g")
					b.ok(b.write(g, gfh, 0, []byte("g")))
					b.slowDisks = true
					data := bytes.Repeat([]byte{'b'}, c.n)
					write := func() uint64 {
						if !c.copy {
							return b.write(b.ino, b.fhs[0], uint64(c.off), data)
						}
						return b.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: b.ino, Fh: b.fhs[1], OutNodeID: b.ino, OutFh: b.fhs[0], OutOffset: uint64(c.off), Length: uint64(c.n)})
					}
					if c.copy {
						data = bytes.Repeat([]byte{'.'}, c.n)
					}
					var u uint64
					if early {
						b.held = true
						u = write()
						b.held = false
					}
					b.m.quit(b.now, &b.out)
					b.serve()
					if !early {
						u = write()
					}
					stored := func() bool {
						d := b.data[b.ino]
						return len(d) >= c.off+c.n && bytes.Equal(d[c.off:c.off+c.n], data) && b.attr(b.ino).Size >= uint64(c.off+c.n)
					}
					safe := !b.answered(u) || stored()
					for n := 0; n < len(b.chunks); {
						if uint64(b.chunks[n].File.Inode) == g {
							n++
							continue
						}
						b.one(n, false)
						safe = safe && (!b.answered(u) || stored())
					}
					what := c.name + map[bool]string{true: ", same layout", false: ", another"}[keep] + map[bool]string{true: ", in hand", false: ""}[early]
					if got := b.m.owing(nil); !slices.Equal(got, []uint64{g}) {
						t.Fatalf("%s: the stop waits for %#x, not %#x", what, got, g)
					}
					b.ok(u)
					if safe == plant && !early {
						t.Errorf("%s, planted %v: answered only once its bytes and size are stored: %v", what, plant, safe)
					}
					if plant {
						continue
					}
					b.land()
					b.slowDisks = false
					b.keptSuccessor(keep)
					b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))
					if !stored() {
						t.Errorf("%s: lost by the successor", what)
					}
				}
			}
		}
	}
}

// A write in hand as the daemon stops leaves no loss to tell, and one during a stop takes no earlier loss's report from the
// fsync it is owed to.
func TestAStopsWritesTellOfNoLoss(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.m.quit(b.now, &b.out)
	u := b.write(b.ino, b.fhs[0], 3*edge+200, []byte("more"))
	if b.answered(u) || len(b.chunks) != 1 {
		t.Fatalf("answered %v with %d chunk writes in flight", b.answered(u), len(b.chunks))
	}
	b.chunks, b.slowDisks = nil, false
	b.keptSuccessor(false)
	b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))

	b = newBehind(t, 16<<20)
	b.ok(b.put(edge-100, 100, 'a'))
	b.one(0, true)
	b.m.quit(b.now, &b.out)
	u = b.put(0, 50, 'b')
	b.lands()
	b.ok(u)
	b.errno(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]), ENOSPC)
}

// Nor does one that fails as the session ended take the report of what that session lost.
func TestAStopsWriteOfAnEndedSessionReportsNoLoss(t *testing.T) {
	h, ino, fh := losing(t)
	h.held = true
	h.quit()
	h.m.SetSession(9, &h.out)
	h.held = false
	for _, c := range h.chunks {
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusRefused, Buf: core.NoBuf}, &h.out)
	}
	h.serve()
	h.errno(h.write(ino, fh, 4096, words(2, 4096, 8)), EIO)
	h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
}

// Nor does one whose bytes landed and whose commit the session's end cut.
func TestAStopsWriteWhoseCommitMeetsTheSessionsEndReportsNoLoss(t *testing.T) {
	h, ino, fh := losing(t)
	h.noRoom = func(ChunkCall) bool { return true }
	h.quit()
	h.noRoom = nil
	h.held = true
	u := h.write(ino, fh, 4096, words(2, 4096, 8))
	for range 20 {
		if len(h.chunks) > 0 {
			c := h.chunks[0]
			h.chunks = h.chunks[1:]
			h.answerChunk(c)
		} else if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		}
		h.serve()
	}
	if h.answered(u) || len(h.sent) != 1 || len(h.data[ino]) != 4104 {
		t.Fatalf("answered %v, %d Txns sent, %d bytes stored: the write does not wait for its commit", h.answered(u), len(h.sent), len(h.data[ino]))
	}
	h.m.SetSession(9, &h.out)
	h.held = false
	s := h.sent[0]
	h.sent = nil
	h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrForgotten, &h.out)
	h.serve()
	h.errno(u, EIO)
	if !h.holdsLoss(ino) {
		t.Error("the failed write took the report of the loss before it")
	}
}

// A write of a stop that waited to raise the allocation is not buffered after it either: unanswered as the daemon ends, it is no
// loss to a successor that takes no buffer.
func TestAStopsWriteThatRaisedTheAllocationIsNotBuffered(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.m.quit(b.now, &b.out)
	u := b.write(b.ino, b.fhs[0], 3*edge+300, []byte("far"))
	if b.answered(u) || len(b.chunks) != 1 || b.chunks[0].Granted {
		t.Fatalf("answered %v, chunk calls %+v", b.answered(u), b.chunks)
	}
	b.chunks, b.slowDisks = nil, false
	b.keptSuccessor(false)
	b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))
}
