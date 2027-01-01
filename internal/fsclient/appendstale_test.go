package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const rec = 64

// refused is a read beside the holder's, and the append refused for want of space.
const refused = "a read after the append failed"

// appendedAstray has the holder of a file's lock append once another node moved the file's end, by an append or, with cut, a
// truncate, and read the file back beside a process that takes no lock, and returns what it read and what it is to read. That
// process asks for the attributes as the lock is taken, so the kernel discards the answer, keeps the old size and reads the
// page; the holder's append goes into the page at that size. beside is what comes before the
// holder's read, which reads nothing if the kernel would not ask for attributes first.
func appendedAstray(t *testing.T, p plants, cut bool, beside string) (got, want []byte) {
	cfg := Config{}
	if beside == refused {
		cfg.Size = 2 * rec
	}
	h := newMount(t, cfg)
	h.m.plant = p
	ino, _ := h.create(meta.RootInode, "f")
	var now core.Tick
	k := sim.Linux7_3.Mount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 64))
	h.kernel(k, -1)
	stored := func(n int) {
		h.data[ino] = append(h.data[ino], words(uint64(n), int64(len(h.data[ino])), n*rec-len(h.data[ino]))...)
		a := h.attr(ino)
		a.Size, a.Mtime = uint64(n*rec), a.Mtime+1e9
		h.setAttr(ino, a)
	}
	serve := func() {
		t.Helper()
		var asked [][]byte
		for fr, ok := k.Read(); ok; fr, ok = k.Read() {
			asked = append(asked, fr)
		}
		for _, fr := range asked {
			h.frame(k, fr)
		}
	}
	first := 1
	if cut {
		first = 3
	}
	stored(first)
	holder, other, third := k.Process(1), k.Process(2), k.Process(3)
	holder.Open("f", 0o2002)
	other.Open("f", 2)
	third.Open("f", 0)
	h.kernel(k, -1)
	holder.Read(0, rec)
	h.kernel(k, -1)

	if cut {
		h.cutElsewhere(ino, rec)
		h.purgeEnds(ino)
		h.data[ino] = h.data[ino][:rec]
	} else {
		stored(2)
	}
	now += 2_000_000
	other.Read(0, rec)
	asked, ok := k.Read()
	if !ok {
		t.Fatal("the reader asked for no attributes")
	}
	holder.Lock(true)
	h.kernel(k, -1)
	h.frame(k, asked)
	h.kernel(k, -1)
	size := int(h.attr(ino).Size)
	own := words(9, int64(size), rec)
	want = append(bytes.Clone(h.data[ino][:size]), own...)
	if beside == refused {
		want = want[:size]
	}
	holder.Append(own)
	h.kernel(k, -1)
	if holder.Busy() || other.Busy() {
		t.Fatalf("the append is busy %v, the read %v", holder.Busy(), other.Busy())
	}

	switch beside {
	case "a read", refused:
		other.Read(0, rec)
	case "two reads and a slow drop":
		h.keepDrops = true
		other.Read(0, rec)
		third.Read(0, rec)
	case "an open":
		k.Process(4).Open("f", 0)
		h.kernel(k, -1)
		if !cut && k.Trusts(ino) { // The open's LOOKUP may have yet to drop the page, which sim.Mount does at once.
			return nil, want
		}
	}
	holder.Read(0, 8*rec)
	serve()
	for range 3 {
		for _, d := range h.drops {
			if err := k.Drop(d.AppendDrop(nil), func() {}); err != nil {
				t.Fatal(err)
			}
			h.m.DropDone(&h.ctx, d.Token, &h.out)
		}
		h.drops = nil
		h.serve()
		h.deliver(k)
		h.kernel(k, -1)
	}
	if holder.Busy() || other.Busy() || third.Busy() {
		t.Fatalf("reads are left in hand: %v, %v, %v", holder.Busy(), other.Busy(), third.Busy())
	}
	return holder.Data, want
}

// A process that appends under a file's lock reads the file as it is stored, other nodes' appends and its own each in its
// place, whatever processes without the lock do beside it: the kernel put its append in the page at a size it held from
// before another node moved the end (issue #714).
func TestAnAppendUnderALockReadsBackInItsPlace(t *testing.T) {
	for _, beside := range []string{"nothing", "a read", "two reads and a slow drop", "an open", refused} {
		for _, cut := range []bool{false, true} {
			if cut && beside == refused {
				continue // The cut made room.
			}
			if got, want := appendedAstray(t, plants{}, cut, beside); !bytes.Equal(got, want) {
				t.Errorf("beside %s, the end cut %v: the holder read\n%x, not\n%x", beside, cut, got, want)
			}
		}
	}
	for _, c := range []struct {
		name, beside string
		p            plants
	}{
		{"straysKept", "a read", plants{straysKept: true}},
		{"straysShort", "a read", plants{straysShort: true}},
		{"straysAnswered", "two reads and a slow drop", plants{straysAnswered: true}},
		{"straysTimed", "an open", plants{straysTimed: true}},
	} {
		if got, want := appendedAstray(t, c.p, false, c.beside); bytes.Equal(got, want) {
			t.Errorf("%s went unseen", c.name)
		}
	}
}
