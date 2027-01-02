package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A process without the lock asks for the attributes as the lock is taken. Its thread may store the size answered and cut the pages at it
// only once the lock's holder has appended, when the record is in the page and its WRITE not yet sent: the record is stored as written.
func TestAnAppendUnderALockIsNotCutByAnAnswerFromTheGrant(t *testing.T) {
	for _, p := range []plants{{}, {lockAnswersOthers: true}} {
		lost := 0
		for seed := range uint64(16) {
			r := newRig(t, p, sim.Linux6_12a)
			r.stored(1)
			a, b, c := r.k.Process(1), r.k.Process(2), r.k.Process(3)
			for _, q := range []*sim.Process{a, b, c} {
				q.Open("f", 0o2002)
				r.settle()
			}
			a.Read(0, rec)
			r.settle()
			r.stored(2)
			r.now += 2_000_000
			b.Read(0, rec)
			asked, ok := r.k.Read()
			if !ok {
				t.Fatal("the reader asked for no attributes")
			}
			r.k.Lag(core.NewRand(seed))
			r.h.keepDrops = true
			a.Lock(true)
			r.h.kernel(r.k, -1)
			r.h.frame(r.k, asked)
			r.h.keepDrops = false
			if r.settle(); a.Busy() {
				r.now += 20_000
				r.settle()
			}
			c.Read(0, rec)
			r.settle()
			a.Append(words(9, 2*rec, rec))
			r.now += 20_000
			r.settle()
			if a.Busy() || b.Busy() || c.Busy() {
				t.Fatalf("seed %d: busy %v %v %v", seed, a.Busy(), b.Busy(), c.Busy())
			}
			if got := r.h.data[r.ino]; len(got) != 3*rec || !bytes.Equal(got[2*rec:], words(9, 2*rec, rec)) {
				lost++
			}
		}
		if lost > 0 != p.lockAnswersOthers {
			t.Errorf("lockAnswersOthers %v: %d of 16 appends were not stored as written", p.lockAnswersOthers, lost)
		}
	}
}

// held is a mount whose lock request waits for its drop, and a stat that waits for the grant.
func held(t *testing.T) (h *mount, ino, lock, stat uint64) { return heldOf(t, newMount(t, Config{})) }

func heldOf(t *testing.T, m *mount) (h *mount, ino, lock, stat uint64) {
	h = m
	ino, fh := h.create(meta.RootInode, "db")
	h.keepDrops = true
	lock = h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
	h.settle()
	stat = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, PID: 7})
	h.settle()
	if answered(h, stat) || answered(h, lock) {
		t.Fatal("the stat or the lock did not wait")
	}
	return h, ino, lock, stat
}

// A request held for a grant goes on with the grant, with its failure as the session ends, and after grantHold where the grant never ends.
func TestAnAnswerHeldForAGrantGoesOn(t *testing.T) {
	for name, end := range map[string]func(h *mount){
		"granted": func(h *mount) { h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out) },
		"the session ended": func(h *mount) {
			h.m.SetSession(9, &h.out)
			h.serve()
			h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
		},
		"never granted": func(h *mount) {
			due := h.m.SyncDue()
			if due == 0 || due > h.ctx.Now+grantHold {
				t.Fatalf("the held answer is due at %d, now %d", due, h.ctx.Now)
			}
			h.ctx.Now = due
			h.m.SyncUnsynced(&h.ctx, &h.out)
		},
	} {
		h, _, _, stat := held(t)
		end(h)
		h.serve()
		h.settle()
		if !answered(h, stat) {
			t.Errorf("%s: the stat still waits", name)
		}
		if due := h.m.SyncDue(); due != 0 && due <= h.ctx.Now {
			t.Errorf("%s: the timer is due at %d, now %d", name, due, h.ctx.Now)
		}
	}
}

// Only root names itself a grant's thread, with a PID and for the grant in hand: one of another PID namespace has none, and its request would
// wait for the grant that waits for it, and one left from before the daemon's restart would have the grant's own thread wait behind it. Of the
// file's locks of both kinds, the second's thread waits for the first's grant.
func TestOneThreadAsksForAGrant(t *testing.T) {
	h, ino, _, _ := held(t)
	flock := h.send(lk(fuseproto.OpSetlkw, ino, h.open(ino).Fh, 2, 0, wholeFile, fuseproto.LockWrite, true))
	h.settle()
	if len(h.drops) != 2 {
		t.Fatalf("%d grants wait", len(h.drops))
	}
	first, other := h.drops[0].Token, h.drops[1].Token
	ask := func(token uint64, pid, uid uint32) uint64 {
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: meta.RootInode, PID: pid, UID: uid, Name: []byte(fuseproto.GrantXattr(ino, token))})
		h.settle()
		return u
	}
	h.errno(ask(first, 0, 0), EOPNOTSUPP)
	h.errno(ask(first, 50, 1000), EOPNOTSUPP)
	h.errno(ask(first+other, 49, 0), EOPNOTSUPP)
	h.errno(ask(first, 50, 0), ENODATA)
	h.errno(ask(first, 52, 0), EOPNOTSUPP)
	own := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, PID: 50})
	h.settle()
	if !answered(h, own) {
		t.Error("the grant's thread waits for its own grant")
	}
	second := ask(other, 51, 0)
	if answered(h, second) {
		t.Error("a second thread asks beside the first")
	}
	h.m.DropDone(&h.ctx, first, DropSized, &h.out)
	h.serve()
	h.settle()
	h.errno(second, ENODATA)
	h.m.DropDone(&h.ctx, other, DropSized, &h.out)
	h.serve()
	h.settle()
	h.ok(flock)
}

// Where the thread's requests carry no PID, the grant raises the kernel's size by a store.
func TestAGrantWhoseThreadHasNoPIDRaisesTheSize(t *testing.T) {
	r := newRig(t, plants{}, sim.Linux6_12a)
	r.stored(1)
	a := r.k.Process(1)
	a.Open("f", 0o2002)
	r.settle()
	r.stored(2)
	r.h.noPID = true
	raised := 0
	r.h.onRaise = func(Drop) { raised++ }
	a.Lock(true)
	r.settle()
	if a.Busy() || raised != 1 || r.k.Size(r.ino) != 2*rec {
		t.Errorf("busy %v, %d raises, the kernel's size %d", a.Busy(), raised, r.k.Size(r.ino))
	}
}

// The thread that asks for a grant opens the mount's root first, which may have the kernel ask for the root's attributes: a lock of the root
// holds none.
func TestALockOfTheRootHoldsNoAnswer(t *testing.T) {
	h := newMount(t, Config{})
	fh := h.open(meta.RootInode).Fh
	h.keepDrops = true
	lock := h.send(lk(fuseproto.OpSetlkw, meta.RootInode, fh, 1, 0, wholeFile, fuseproto.LockWrite, true))
	h.settle()
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: meta.RootInode, PID: 50})
	h.settle()
	if answered(h, lock) || !answered(h, stat) {
		t.Errorf("the lock is answered %v, the stat %v", answered(h, lock), answered(h, stat))
	}
}

// TestAnOvertakenGrantsHeldAnswersGoBesideAnotherFilesGrant has an unlock overtake a grant while another file's grant waits on a slow
// kernel: the first file's held answers do not wait for that one.
func TestAnOvertakenGrantsHeldAnswersGoBesideAnotherFilesGrant(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	other, otherFh := h.create(meta.RootInode, "other")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 7, 9, fuseproto.LockWrite, false)))
	h.successor(h.m.Handles(nil), h.m.Locks(nil)) // So the grant drops again, with a key for the unlock to delete.
	h.settle()
	h.keepDrops = true
	h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
	h.settle()
	drop := h.drops[0].Token
	h.send(lk(fuseproto.OpSetlkw, other, otherFh, 5, 0, 0, fuseproto.LockWrite, false))
	h.settle()
	h.ok(h.write(ino, fh, 0, words(1, 0, 8)))
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, PID: 7})
	h.settle()
	if answered(h, stat) {
		t.Fatal("the stat is answered while the grant waits")
	}
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	h.settle()
	h.ok(h.write(ino, fh, 8, words(1, 0, 8)))
	h.held = true
	h.m.DropDone(&h.ctx, drop, DropSized, &h.out)
	h.serve()
	h.held = false
	if due := h.m.SyncDue(); len(h.m.grantBehind) > 0 && due > h.ctx.Now+1 {
		t.Errorf("the stat is held for another %d us, with no grant of its file under way", due-h.ctx.Now)
	}
}
