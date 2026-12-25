package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// These bugs show in fewer than 1 in 10 of the mounts' runs, so each is planted in the case it needs.

// openAcross is an OPEN of f whose registration is answered after meanwhile, and whether that answer alone gave out a handle.
func openAcross(t *testing.T, p plants, meanwhile func(h *mount)) bool {
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	var regs []Read
	for len(regs) == 0 {
		reads := h.take()
		if len(reads) == 0 {
			t.Fatal("the OPEN registered nothing")
		}
		for _, rd := range reads {
			if rd.Reg != meta.RegNone {
				regs = append(regs, rd)
			} else {
				h.answerRead(rd)
			}
		}
		h.serve()
	}
	meanwhile(h)
	for _, rd := range regs {
		h.answerRead(rd)
	}
	h.serve()
	return len(h.m.handles) > 0
}

// An open that a new owner's ask to re-register met on its way gets no handle on the old owner's answer (purge's
// neg-handle-on-first-answer), and one registered under a session the mount left since gets none at all: the owner may free the file under either.
func TestAnOpenOvertakenByAReclaimOrASessionChangeGetsNoHandle(t *testing.T) {
	reclaim, leave := func(h *mount) { h.m.Reclaim(nil) }, func(h *mount) { h.m.SetSession(8, &Output{}) }
	if !openAcross(t, plants{}, func(*mount) {}) {
		t.Error("an open that nothing overtook has no handle")
	}
	for _, c := range []struct {
		name      string
		p         plants
		meanwhile func(h *mount)
	}{{"a reclaim", plants{handOutFirst: true}, reclaim}, {"a session change", plants{handOutStale: true}, leave}} {
		if openAcross(t, plants{}, c.meanwhile) {
			t.Errorf("%s: the old answer gave out a handle", c.name)
		}
		if !openAcross(t, c.p, c.meanwhile) {
			t.Errorf("%s: planted, the old answer gave out none", c.name)
		}
	}
}

// Attributes fetched before a later request for the file are fetched again: the kernel would drop the later, newer reply
// for them and serve an old size past another node's close.
func TestAttributesALaterRequestOvertookAreNotAnswered(t *testing.T) {
	for _, plant := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.staleKept = plant
		ino, _ := h.create(meta.RootInode, "f")
		h.held, h.replies = true, nil
		first := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		fetch := h.take()
		h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		for _, rd := range fetch {
			h.answerRead(rd)
		}
		h.serve()
		if got := h.replied(first); got != plant {
			t.Errorf("planted %v: the first GETATTR is answered with what it fetched before the second: %v", plant, got)
		}
	}
}

// The last close of a file with a flock frees its key.
func TestTheLastCloseOfAFlocksFileFreesItsKey(t *testing.T) {
	for _, p := range []plants{{}, {flockReleaseLost: true}} {
		h := newMount(t, Config{})
		h.m.plant = p
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: 3, OpFlags: fuseproto.ReleaseFlockUnlock}))
		if ks := lockKeys(h, ino); (len(ks) != 0) != p.flockReleaseLost {
			t.Errorf("plant %v: the close left keys %+v", p.flockReleaseLost, ks)
		}
	}
}

// A successor answers the downgrade of an adopted lock at once, its key still exclusive, and lowers the key once its node's table lists
// the daemon's incarnation.
func TestAKeyADowngradeLeftExclusiveIsLoweredOnceTheTableComes(t *testing.T) {
	for _, flock := range []bool{false, true} {
		for _, p := range []plants{{}, {settleLost: true}} {
			a := newMount(t, Config{})
			ino, fh := a.create(meta.RootInode, "f")
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
			restartUnlisted(a)
			a.m.plant = p
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, flock)))
			listInc(a)
			if n := a.m.Pending(); n != 0 {
				t.Fatalf("%d pending", n)
			}
			b := sessionNode(a, 8, incUnlisted)
			if e, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, flock))); (e == int32(EAGAIN)) != p.settleLost {
				t.Errorf("flock %v, plant %v: another session's shared lock is answered %d", flock, p.settleLost, e)
			}
		}
	}
}
