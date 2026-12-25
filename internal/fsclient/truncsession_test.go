package fsclient

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// cutOutlives has a node write "old456" at byte 3 of a file of size bytes, uncommitted, and call cut, a truncate of it to
// to bytes, which lands and leaves a purge. Before the answer comes by answered, the node's session ends if ends, which
// drops those writes. It returns what another node reads at to once a program of the node then wrote "new" there and
// synced it, the purge running as soon as the node lets it.
func cutOutlives(t *testing.T, p plants, size, to uint64, ends bool, cut fuseproto.Request, answered func(h *mount, cut fuseproto.Request, s TxnSend, r meta.Result) uint64) string {
	t.Helper()
	h := newMount(t, Config{})
	h.m.plant = p
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size = size
	h.setAttr(ino, a)
	if cut.Opcode == fuseproto.OpSetattr {
		cut.NodeID = ino
	}
	h.entry(h.lookup(meta.RootInode, "f")) // The kernel holds the inode over the end of the session.
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("old456")))
	h.held = true
	cut.Unique = h.send(cut)
	s := h.until(truncates(h, ino))
	if s.Txn == nil {
		t.Fatal("the call sent no truncate")
	}
	r := h.apply(s.Txn)
	if _, pending := h.purgeOf(ino); r.FailedCheck != -1 || !pending {
		t.Fatalf("the truncate's Txn: %+v, a purge pending %t", r, pending)
	}
	if ends {
		h.m.SetSession(h.m.cfg.Session+1, &h.out)
		h.serve()
	}
	u := answered(h, cut, s, r)
	h.until(never)
	h.held = false
	if errno, _ := h.reply(u); errno != 0 && (cut.Opcode != fuseproto.OpCreate || errno != int32(EIO)) {
		t.Fatalf("the truncate failed with errno %d", errno) // An open of a session that ended may.
	}
	h.entry(h.lookup(meta.RootInode, "f"))
	fh = h.open(ino).Fh
	h.sync(fuseproto.OpFsync, ino, fh) // Hears of the loss of "old456".
	h.held = true
	rest := func() {
		for range 20 {
			h.step()
		}
	}
	w := h.write(ino, fh, to, []byte("new"))
	rest()
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	rest()
	h.purgeNow(ino)
	rest()
	h.held = false
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	return string(o.read(ino, o.open(ino).Fh, to, 64))
}

func answeredOnce(h *mount, cut fuseproto.Request, s TxnSend, r meta.Result) uint64 {
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	return cut.Unique
}

var (
	cutTo6    = fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 6}}
	cutToHeld = fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 3}}
)

// A truncate below the node's own uncommitted writes, and no lower than the committed size, leaves a purge. The node's
// session ends while the answer is on its way, which drops those writes. A write at the truncate's size waits for the purge
// all the same, or the purge zeroes it: its fsync returned 0, so the file holds it (issue #556).
func TestAWriteWaitsForThePurgeOfATruncateThatOutlivedItsSession(t *testing.T) {
	lostOnce := func(h *mount, cut fuseproto.Request, s TxnSend, _ meta.Result) uint64 {
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		return cut.Unique
	}
	adopted := func(h *mount, cut fuseproto.Request, _ TxnSend, _ meta.Result) uint64 {
		h.reads, h.sent, h.openers = nil, nil, nil
		h.restart()
		return h.resend(cut)
	}
	adoptedLost := func(h *mount, cut fuseproto.Request, _ TxnSend, _ meta.Result) uint64 {
		h.reads, h.sent, h.openers = nil, nil, nil
		h.restartLost(cut.Unique)
		return h.resend(cut)
	}
	// Its Txn goes again and its record answers it, and the session ends before that answer comes.
	resent := func(h *mount, cut fuseproto.Request, s TxnSend, _ meta.Result) uint64 {
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		again := h.until(func(*meta.Txn) bool { return true })
		if again.Txn == nil {
			h.t.Fatal("the truncate does not go again")
		}
		r := h.apply(again.Txn)
		if !r.Replayed {
			h.t.Fatalf("the truncate sent again is answered %+v, not by its record", r)
		}
		h.m.SetSession(h.m.cfg.Session+1, &h.out)
		h.serve()
		h.m.TxnDone(&h.ctx, again.Token, &r, nil, &h.out)
		return cut.Unique
	}
	for _, call := range []struct {
		name     string
		size, to uint64
		cut      fuseproto.Request
	}{
		{"a truncate past the committed size", 3, 6, cutTo6},
		{"a truncate to the committed size", 3, 3, cutToHeld},
		{"an open with O_TRUNC", 0, 0, truncOpen},
	} {
		for _, c := range []struct {
			name     string
			ends     bool
			answered func(h *mount, cut fuseproto.Request, s TxnSend, r meta.Result) uint64
		}{
			{"answered in its session", false, answeredOnce},
			{"answered in the next", true, answeredOnce},
			{"sent again, answered in its session", false, lostOnce},
			{"sent again, answered in the next", false, resent},
			{"adopted", false, adopted},
			{"adopted in the next session", false, adoptedLost},
		} {
			t.Run(call.name+", "+c.name, func(t *testing.T) {
				if got := cutOutlives(t, plants{}, call.size, call.to, c.ends, call.cut, c.answered); got != "new" {
					t.Errorf("another node reads %q of the \"new\" that was synced", got)
				}
			})
		}
	}
}

// Planted cutAsShown, the purge zeroes the write.
func TestACutMarkedAsShownLosesTheNextWriteToThePurge(t *testing.T) {
	if got := cutOutlives(t, plants{cutAsShown: true}, 3, 6, true, cutTo6, answeredOnce); got == "new" {
		t.Error("the planted bug went unseen")
	}
}
