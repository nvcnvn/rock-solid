package fsclient

import (
	"bytes"
	"slices"
	"testing"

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
	ino, fh := flushed(h)
	h.held = true
	h.quit()
	if got := h.m.owing(nil); len(got) != 0 || h.m.Pending() != 0 {
		t.Fatalf("a stop with nothing owed waits for %#x, %d requests", got, h.m.Pending())
	}
	h.held = false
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
