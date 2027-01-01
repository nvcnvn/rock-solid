package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Another node writes a file and closes it. On this node a reader's GETATTR brings the new mtime and the kernel is yet to drop
// the old page; of two opens answered meanwhile the first is to drop it too, and is not done either, so the second drops it
// itself and reads the new bytes (issue #681). Told to keep the cache, as the attributes are the first one's, it reads the old.
func TestAnOpenKeepsNoPageAnEarlierOpenHasYetToDrop(t *testing.T) {
	for _, c := range []struct {
		plant plants
		want  []byte
	}{{plants{}, words(8, 0, 8)}, {plants{keepsAtAnswer: true}, words(1, 0, 8)}} {
		h, _, ino := pagedFile(t, 2)
		h.m.plant = c.plant
		k := sim.NewMount(func() core.Tick { return h.ctx.Now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
		h.kernel(k, -1)
		reader, first, second := k.Process(1), k.Process(2), k.Process(3)
		reader.Open("f", 2)
		h.kernel(k, -1)
		reader.Read(0, 8)
		h.kernel(k, -1)
		counterElsewhere(h, ino)
		h.ctx.Now += 2_000_000
		reader.Read(0, 8)
		first.OpenInode(ino, 2)
		second.OpenInode(ino, 2)
		var frames [][]byte
		for fr, ok := k.Read(); ok; fr, ok = k.Read() {
			frames = append(frames, fr)
		}
		if len(frames) != 3 {
			t.Fatalf("%d requests sent, not a GETATTR and two OPENs", len(frames))
		}
		for _, fr := range frames {
			h.frame(k, fr)
		}
		if !first.Busy() {
			t.Fatal("the first open returned before the kernel dropped the pages")
		}
		if second.Busy() == c.plant.keepsAtAnswer {
			t.Fatalf("planted %v: the second open is waiting for a drop of its own: %v", c.plant.keepsAtAnswer, second.Busy())
		}
		if !c.plant.keepsAtAnswer {
			h.kernel(k, -1)
		}
		second.Read(0, 8)
		h.kernel(k, -1)
		if !bytes.Equal(second.Data, c.want) {
			t.Errorf("planted %v: a read after an open after the other node's close returned %x, not %x", c.plant.keepsAtAnswer, second.Data, c.want)
		}
	}
}

// Once a request came through a handle whose open dropped the pages, an open that finds nothing changed keeps them, so a file
// nobody else writes is read from the network once.
func TestAnOpenKeepsThePagesOnceAnEarlierOpenIsKnownDone(t *testing.T) {
	h, k, ino := pagedFile(t, 2)
	p := k.Process(1)
	for range 4 {
		p.Open("f", 0)
		h.kernel(k, -1)
		p.Read(0, 8)
		h.kernel(k, -1)
		p.Close()
		h.kernel(k, -1)
	}
	if h.kreads != 1 {
		t.Errorf("%d READs for four opens in turn with no change between, not 1", h.kreads)
	}
	h.changedElsewhere(ino)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Error("an open after another node's change kept the cache")
	}
}

// A read in a handle opened before a lapse is held to a close made since, as an open then would be, but for one beside another
// reader's page drop, which is held to its handle's own open. The next read is held to the close again.
func TestOnlyAReadBesideAPageDropIsNotHeldToACloseSinceItsOpen(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	s := sim.New(1, sim.DefaultSettings())
	hist := sim.NewHistory(s, 16)
	k := sim.NewMount(func() core.Tick { return h.ctx.Now }, hist)
	h.kernel(k, -1)
	first, second := k.Process(1), k.Process(2)
	for _, p := range []*sim.Process{first, second} {
		p.Open("f", 0)
		h.kernel(k, -1)
		p.Read(0, 8)
		h.kernel(k, -1)
	}

	s.Advance(2_000_000)
	counterElsewhere(h, ino)
	h.ctx.Now += 2_000_000
	first.Read(0, 8)
	second.Read(0, 8)
	var frames [][]byte
	for fr, ok := k.Read(); ok; fr, ok = k.Read() {
		frames = append(frames, fr)
	}
	for _, fr := range frames {
		h.frame(k, fr)
	}
	beside := len(hist.Ops()) - 1
	if second.Busy() || !hist.BesideDrop(beside) || !bytes.Equal(second.Data, words(1, 0, 8)) {
		t.Fatalf("the second read is no read beside a drop: busy %v, read %x", second.Busy(), second.Data)
	}
	h.kernel(k, -1)
	second.Read(0, 8)
	h.kernel(k, -1)

	r := &fsRun{s: s, hist: hist, nodeOf: make([]int, 3), lapses: [4][][2]core.Tick{{{1_000_000, 0}}}}
	ops, at := r.reopened(hist.Ops())
	reopens := map[int]bool{}
	for i, op := range ops {
		if op.Input[0] == sim.FileOpen && at[i] != 0 && ops[i].Invoke >= 1_000_000 {
			reopens[at[i]] = true
		}
	}
	if reopens[beside] || !reopens[beside-1] || !reopens[beside+1] {
		t.Errorf("reads %v are held to an open since, not %d and %d alone", reopens, beside-1, beside+1)
	}
}
