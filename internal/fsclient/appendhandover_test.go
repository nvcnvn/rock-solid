package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type rig struct {
	t   *testing.T
	h   *mount
	k   *sim.Mount
	ino uint64
	now core.Tick
}

func newRig(t *testing.T, p plants, kern sim.Kernel) *rig {
	r := &rig{t: t, h: newMount(t, Config{})}
	r.h.m.plant = p
	r.ino, _ = r.h.create(meta.RootInode, "f")
	r.k = kern.Mount(func() core.Tick { return r.now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 64))
	r.h.kernel(r.k, -1)
	return r
}

// stored is another node's change under the lock: the file is n records, those past its end appended.
func (r *rig) stored(n int) {
	h, d := r.h, r.h.data[r.ino]
	if n*rec < len(d) {
		h.cutElsewhere(r.ino, uint64(n*rec))
		h.purgeEnds(r.ino)
		h.data[r.ino] = d[:n*rec]
		return
	}
	h.data[r.ino] = append(d, words(uint64(n), int64(len(d)), n*rec-len(d))...)
	a := h.attr(r.ino)
	a.Size, a.Mtime = uint64(n*rec), a.Mtime+1e9
	h.setAttr(r.ino, a)
}

func (r *rig) settle() {
	for range 4 {
		r.h.kernel(r.k, -1)
		r.h.serve()
		r.h.deliver(r.k)
	}
}

// The lock goes away and comes back after an append the daemon moved and nobody asked for attributes since: the holder
// reads what the other node appended meanwhile. No process without the lock takes part.
func TestALockHolderReadsWhatCameAfterItsAppendWentAstray(t *testing.T) {
	for _, p := range []plants{{}} {
		r := newRig(t, p, sim.Linux6_12a)
		r.stored(1)
		a := r.k.Process(1)
		a.Open("f", 0o2002)
		r.settle()
		a.Read(0, rec)
		r.settle()
		r.stored(2)
		a.Lock(true)
		r.settle()
		a.Append(words(9, 2*rec, rec))
		r.settle()
		a.Lock(false)
		r.settle()
		r.stored(int(r.h.attr(r.ino).Size)/rec + 1)
		r.now += 2_000_000
		a.Lock(true)
		r.settle()
		a.Read(0, 8*rec)
		r.settle()
		if want := r.h.data[r.ino]; a.Busy() || !bytes.Equal(a.Data, want) {
			t.Errorf("lockKeepsKernelSize %v: busy %v, the holder read %d bytes of %d", p.lockKeepsKernelSize, a.Busy(), len(a.Data), len(want))
		}
	}
}

// As above, the file cut to nothing by the holder after its append (ftruncate asks for no attributes), and one record
// appended by the other node. The kernel's size went down, the mount's count of it did not.
func TestALockHolderReadsItsAppendAfterAnEarlierOneAstrayWasCut(t *testing.T) {
	for _, p := range []plants{{}} {
		r := newRig(t, p, sim.Linux6_12a)
		r.stored(3)
		a := r.k.Process(1)
		a.Open("f", 0o2002)
		r.settle()
		a.Read(0, rec)
		r.settle()
		r.stored(4)
		a.Lock(true)
		r.settle()
		a.Append(words(9, 4*rec, rec))
		r.settle()
		a.Truncate(0)
		r.settle()
		a.Lock(false)
		r.settle()
		r.h.purgeEnds(r.ino)
		r.h.data[r.ino] = nil
		r.settle()
		r.stored(1)
		r.now += 2_000_000
		a.Lock(true)
		r.settle()
		own := words(8, rec, rec)
		want := append(bytes.Clone(r.h.data[r.ino]), own...)
		a.Append(own)
		r.settle()
		a.Read(0, 8*rec)
		r.settle()
		if a.Busy() || !bytes.Equal(a.Data, want) {
			t.Errorf("lockKeepsKernelSize %v: busy %v, the holder read %d bytes of %d", p.lockKeepsKernelSize, a.Busy(), len(a.Data), len(want))
		}
	}
}

// A holder that appends back to back, one append within each page drop, leaves another process's stat unanswered for as
// long as it goes on.
func TestAStatBesideAStreamOfAppendsIsAnswered(t *testing.T) {
	for _, p := range []plants{{}} {
		r := newRig(t, p, sim.Linux6_12a)
		r.stored(1)
		a, o := r.k.Process(1), r.k.Process(2)
		a.Open("f", 0o2002)
		o.Open("f", 0)
		r.settle()
		a.Read(0, rec)
		r.settle()
		r.stored(2)
		a.Lock(true)
		r.settle()
		a.Append(words(9, 2*rec, rec))
		r.settle()
		r.h.keepDrops = true
		o.Stat()
		r.settle()
		rounds, drops := 0, 0
		for rounds < 200 && len(r.h.drops) > 0 {
			rounds++
			a.Append(words(9, 2*rec, rec)) // While the holder makes the drop.
			r.settle()
			if a.Busy() {
				t.Fatal("the append waits")
			}
			ds := r.h.drops
			r.h.drops = nil
			for _, d := range ds {
				drops++
				if err := r.k.Drop(d.AppendDrop(nil), func() {}); err != nil {
					t.Fatal(err)
				}
				r.h.m.DropDone(&r.h.ctx, d.Token, DropSized, &r.h.out)
			}
			r.settle()
		}
		if t.Logf("lockKeepsKernelSize %v: %d appends, %d drops", p.lockKeepsKernelSize, rounds, drops); rounds >= 200 {
			t.Errorf("lockKeepsKernelSize %v: the stat is unanswered after %d appends", p.lockKeepsKernelSize, rounds)
		}
	}
}
