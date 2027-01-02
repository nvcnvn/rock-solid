package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A mount whose kernel nobody can ask for the attributes has it raise its size to the stored one before the lock is granted, by a store of
// the last byte as it is stored. It does so too where the mount knows no size, as after its restart. It leaves a size that went down, and grants the lock all the same.
func TestAGrantNobodyCanAskTheKernelForRaisesItsSize(t *testing.T) {
	for _, c := range []struct {
		name          string
		p             plants
		before, after int
		forgotten     bool
		want          int
	}{{"grown", plants{}, 1, 3, false, 3}, {"grown, a zero stored", plants{lockZeroStored: true}, 1, 3, false, 3}, {"cut", plants{}, 3, 1, false, 3}, {"of a mount that knows no size", plants{}, 1, 3, true, 3}, {"as it was", plants{}, 2, 2, false, 2}} {
		r := newRig(t, c.p, sim.Linux6_12a)
		r.h.unasked = true
		r.stored(c.before)
		a := r.k.Process(1)
		a.Open("f", 0o2002)
		r.settle()
		a.Read(0, rec)
		r.settle()
		if c.after != c.before {
			r.stored(c.after)
			r.h.data[r.ino][c.after*rec-1] = 0xee
		}
		if c.forgotten {
			r.h.m.nodes[r.ino].attr.Mode = 0
		}
		var raised []Drop
		r.h.onRaise = func(d Drop) { raised = append(raised, d) }
		a.Lock(true)
		r.settle()
		if a.Busy() || a.Errno != 0 {
			t.Fatalf("%s: the lock is busy %v, errno %d", c.name, a.Busy(), a.Errno)
		}
		if got := r.k.Size(r.ino); got != uint64(c.want*rec) {
			t.Errorf("%s: the kernel's size is %d, not %d", c.name, got, c.want*rec)
		}
		if c.want <= c.before {
			if len(raised) != 0 {
				t.Errorf("%s: raised by %+v", c.name, raised)
			}
			continue
		}
		if len(raised) != 1 || raised[0].Last != 0xee != c.p.lockZeroStored {
			t.Errorf("%s: raised by %+v, where the last byte is 0xee", c.name, raised)
		}
	}
}

// A grant has the kernel ask for the attributes until it takes an answer: one it discards, as its attributes changed since the request left,
// leaves it the size from before another node's append.
func TestAGrantAsksUntilTheKernelTakesTheSize(t *testing.T) {
	for _, p := range []plants{{}, {lockAsksOnce: true}} {
		r := newRig(t, p, sim.Linux6_12a)
		r.stored(1)
		a := r.k.Process(1)
		a.Open("f", 0o2002)
		r.settle()
		r.stored(2)
		r.h.keepDrops = true
		a.Lock(true)
		r.h.kernel(r.k, -1)
		r.h.grant(r.k, r.h.drops[0])
		r.h.drops = nil
		r.h.kernel(r.k, 1)
		asked, ok := r.k.Read()
		if !ok {
			t.Fatal("the kernel asks for no attributes")
		}
		if err := r.k.Write(fuseproto.AppendInvalInode(nil, r.ino, -1, 0)); err != nil {
			t.Fatal(err)
		}
		r.h.frame(r.k, asked)
		r.h.keepDrops = false
		r.settle()
		r.h.deliver(r.k)
		if a.Busy() {
			t.Fatal("the lock waits")
		}
		if got := r.k.Size(r.ino); got != 2*rec != p.lockAsksOnce {
			t.Errorf("lockAsksOnce %v: the kernel's size is %d as the lock is granted", p.lockAsksOnce, got)
		}
	}
}

// A lock whose session ends while the mount reads the file's last byte, or its attributes, for the kernel fails.
func TestALockWhoseSessionEndsWhileTheSizeIsRaisedFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.keepDrops = true
	u := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
	h.held = true
	h.m.DropDone(&h.ctx, h.drops[0].Token, DropUnsized, &h.out)
	h.serve()
	h.m.SetSession(9, &h.out)
	h.held = false
	h.settle()
	h.errno(u, EIO)
}

// A handover costs one read of the attributes more only for a holder that neither reads nor appends: the grant's serves the first append.
func TestAGrantsAttributesServeTheFirstAppend(t *testing.T) {
	r := newRig(t, plants{}, sim.Linux6_12a)
	r.stored(1)
	a := r.k.Process(1)
	a.Open("f", 0o2002)
	r.settle()
	r.stored(2)
	a.Lock(true)
	r.settle()
	n := r.h.m.nodes[r.ino]
	if n.appendFetch || n.refetch {
		t.Fatalf("after the grant the append reads the attributes again %v, a READ %v", n.appendFetch, n.refetch)
	}
	a.Append(words(9, 2*rec, rec))
	r.settle()
	if got := r.h.attr(r.ino).Size; a.Busy() || got < 2*rec || r.k.Size(r.ino) != 3*rec {
		t.Errorf("the append left the stored size %d, the kernel's %d", got, r.k.Size(r.ino))
	}
}

// TestARaiseAfterARestartUndoesNoOwnersWrite has an owner that held its lock through a daemon restart write or truncate under it while
// another owner's grant, the first since, waits: the kernel is asked to store nothing from before that change.
func TestARaiseAfterARestartUndoesNoOwnersWrite(t *testing.T) {
	for _, op := range []string{"write", "truncate"} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "db")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 63, fuseproto.LockWrite, false)))
		h.successor(h.m.Handles(nil), h.m.Locks(nil))
		h.settle()
		h.keepDrops = true
		second := h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1000, 1000, fuseproto.LockWrite, false))
		h.settle()
		h.m.DropDone(&h.ctx, h.drops[0].Token, DropUnsized, &h.out)
		h.serve()
		h.settle()
		last, size := byte(0xee), uint64(64)
		if op == "write" {
			h.ok(h.write(ino, fh, 63, []byte{last}))
		} else {
			size = 8
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
		}
		for _, d := range h.drops[1:] {
			if d.Size != size || op == "write" && d.Last != last {
				t.Errorf("%s: the kernel is asked to store size %d, last byte %#x, from before the owner's change", op, d.Size, d.Last)
			}
		}
		if len(h.drops) == 1 && !h.replied(second) {
			t.Errorf("%s: the second owner has no lock, and nothing is under way for it", op)
		}
	}
}
