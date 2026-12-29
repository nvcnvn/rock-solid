package fsclient

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// othersFile is a mount and a file "f" of 3 bytes that another node made.
func othersFile(t *testing.T) (h *mount, ino uint64) {
	h = newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ = h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size = 3
	h.setAttr(ino, a)
	return h, ino
}

// cutThenKilled has the mount open othersFile's file with O_CREAT and O_TRUNC and returns the open and its
// cut, neither applied nor answered.
func cutThenKilled(t *testing.T) (h *mount, ino uint64, open fuseproto.Request, cut TxnSend) {
	h, ino = othersFile(t)
	open = truncOpen
	return h, ino, open, h.killedAt(&open, truncates(h, ino))
}

// killedAt sends r, whose unique it sets, and returns the first Txn after it that is reports true, neither
// applied nor answered.
func (h *mount) killedAt(r *fuseproto.Request, is func(*meta.Txn) bool) TxnSend {
	h.t.Helper()
	h.held = true
	r.Unique = h.send(*r)
	s := h.until(is)
	if s.Txn == nil {
		h.t.Fatalf("%v sent no such Txn", r.Opcode)
	}
	h.reads, h.sent, h.openers = nil, nil, nil
	return s
}

// The dead daemon cut the file. Beside the open the kernel sends its successor again, another process of
// the node writes and syncs "abc", then writes "def": both stay, as the cut came before them. Planted
// (replayCuts), the answer ends the claim of "def", which the next fsync leaves out of the file.
func TestAReplayedCutKeepsWhatAnotherProcessWroteSince(t *testing.T) {
	for i := range 8 {
		lost, inFlight, plant := i&1 != 0, i&2 != 0, i&4 != 0
		t.Run(fmt.Sprintf("the session is lost %t, def is written while the open asks for its record %t, planted %t", lost, inFlight, plant), func(t *testing.T) {
			h, ino, open, cut := cutThenKilled(t)
			h.apply(cut.Txn)
			h.purgeNow(ino)
			if lost {
				h.restartLost(open.Unique)
			} else {
				h.restart()
			}
			h.m.plant.replayCuts = plant
			u := h.resend(open)
			reads := h.reads
			h.reads, h.held = nil, false
			h.entry(h.lookup(meta.RootInode, "f"))
			fh := h.open(ino).Fh
			h.ok(h.write(ino, fh, 0, []byte("abc")))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			def := func() {
				h.held = false
				h.ok(h.write(ino, fh, 3, []byte("def")))
				h.held = true
			}
			if !inFlight {
				def()
			}
			h.reads, h.held = reads, true
			again := h.until(truncates(h, ino))
			if again.Txn == nil {
				t.Fatal("the resent open asks for no record")
			}
			if inFlight {
				def()
			}
			h.answerTxn(again)
			h.until(never)
			h.held = false
			if e := h.entry(u); e.NodeID != ino || e.Attr.Size != 6 && !plant {
				t.Fatalf("the open answered inode %#x of size %d, want %#x of size 6", e.NodeID, e.Attr.Size, ino)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			o := otherNode(h)
			o.entry(o.lookup(meta.RootInode, "f"))
			if got := o.read(ino, o.open(ino).Fh, 0, 64); (string(got) == "abcdef") == plant {
				t.Fatalf("another node reads %q", got)
			}
		})
	}
}

// The dead daemon's cut never landed, and its successor's own does, after another process of the node wrote
// "abc", but its answer is lost: the record it is then answered by is of that cut, whose purge takes "abc".
func TestACutOfTheSuccessorsOwnAnsweredByItsRecordEndsEarlierWrites(t *testing.T) {
	h, ino, open, _ := cutThenKilled(t)
	h.restart()
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.resend(open)
	h.recordAnswers(ino)
	h.held = false
	h.entry(u)
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.purgeNow(ino)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.attr(ino).Size; got != 0 {
		t.Fatalf("the file holds %d bytes, its cut purged them", got)
	}
}

// A call that sets a file's size is sent again to a daemon that has acknowledged a write past that size
// since, and its record answers it: the write stays. Linux lets no such write through beside a truncate, and
// only a mapping's beside a fallocate. A fallocate that finds the size set asks for no record, so there the
// dead daemon's Txn lands once the resent call read the file. Planted (replayCuts), the answer of a truncate ends the
// write's claim, and the fsync after it leaves the write out of the file.
func TestAReplayedResizeKeepsAWriteSince(t *testing.T) {
	anyTxn := func(*meta.Txn) bool { return true }
	for _, c := range []struct {
		name string
		call fuseproto.Request
		at   uint64
	}{
		{"truncate", fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 2}}, 2},
		{"truncate that extends", fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8}}, 8},
		{"fallocate", fuseproto.Request{Opcode: fuseproto.OpFallocate, Length: 5}, 4},
	} {
		for _, plant := range []bool{false, true} {
			if plant && c.call.Opcode == fuseproto.OpFallocate {
				continue // It cuts nothing, so no claim ends by its size, whoever's record answers.
			}
			t.Run(fmt.Sprintf("%s, planted %t", c.name, plant), func(t *testing.T) {
				h, ino := othersFile(t)
				call, late := c.call, c.call.Opcode == fuseproto.OpFallocate
				call.NodeID = ino
				first := h.killedAt(&call, anyTxn).Txn
				lands := func() {
					if r := h.apply(first); r.FailedCheck != -1 {
						t.Fatal(r)
					}
					h.purgeNow(ino)
				}
				if !late {
					lands()
				}
				h.restart()
				h.m.plant.replayCuts = plant
				h.held = false
				h.entry(h.lookup(meta.RootInode, "f"))
				fh := h.open(ino).Fh
				def := func() {
					h.held = false
					h.ok(h.write(ino, fh, c.at, []byte("def")))
					h.held = true
				}
				if late {
					h.ok(h.write(ino, fh, 3, []byte("x"))) // It learns that no purge is pending.
				} else {
					def()
				}
				h.held = true
				u := h.resend(call)
				again := h.until(anyTxn)
				if again.Txn == nil {
					t.Fatal("the resent call asks for no record")
				}
				if late {
					lands()
					def()
				}
				h.answerTxn(again)
				h.until(never)
				h.held = false
				h.ok(u)
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				o := otherNode(h)
				o.entry(o.lookup(meta.RootInode, "f"))
				got := o.read(ino, o.open(ino).Fh, c.at, 64)
				if kept := string(got) == "def"; kept == plant {
					t.Fatalf("another node reads %q from byte %d on, after an fsync of \"def\" there", got, c.at)
				}
			})
		}
	}
}

// An open with O_TRUNC cut another node's file, and its answer is on its way when a stat brings the daemon the
// new size. A write past that size is acknowledged only after the open is, whose answer would end its claim.
func TestAWriteBesideTheNodesOwnCutWaitsForItsAnswer(t *testing.T) {
	h, ino := othersFile(t)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 0, []byte("x")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.held = true
	u := h.send(truncOpen)
	cut := h.until(truncates(h, ino))
	if cut.Txn == nil {
		t.Fatal("the open sent no truncate")
	}
	r := h.apply(cut.Txn)
	h.purgeNow(ino)
	h.held = false
	if got := h.getattrSize(ino); got != 0 {
		t.Fatalf("the stat answers %d bytes, the cut left none", got)
	}
	w := h.write(ino, fh, 0, []byte("abc"))
	if h.replied(w) {
		t.Error("the write is answered before the open")
	}
	h.m.TxnDone(&h.ctx, cut.Token, &r, nil, &h.out)
	h.serve()
	h.ok(u)
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	if got := o.read(ino, o.open(ino).Fh, 0, 64); string(got) != "abc" {
		t.Errorf("another node reads %q", got)
	}
}

// ownCutAnsweredByRecord has a node's daemon die before its cut of "f" to 0 bytes landed. The successor
// acknowledges "abc" past the file's 3 bytes and serves the call sent again: its own cut lands with the answer
// lost, the record answers, and the call returns. No drain of the cut's purge has run yet.
func ownCutAnsweredByRecord(t *testing.T, open, plant bool) (h *mount, ino, fh uint64) {
	var call fuseproto.Request
	if open {
		h, ino, call, _ = cutThenKilled(t)
	} else {
		h, ino = othersFile(t)
		call = fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
		h.killedAt(&call, truncates(h, ino))
	}
	h.restart()
	h.m.plant.replayShowsCut = plant
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh = h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.resend(call)
	h.recordAnswers(ino)
	h.held = false
	h.ok(u)
	return h, ino, fh
}

// recordAnswers has the cut of ino on its way land with its answer lost, and its record answer the next send.
func (h *mount) recordAnswers(ino uint64) {
	h.t.Helper()
	cut := h.until(truncates(h, ino))
	if cut.Txn == nil {
		h.t.Fatal("the call sent no truncate")
	}
	if r := h.apply(cut.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
	h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
	h.until(never)
}

func eachCut(t *testing.T, f func(t *testing.T, open, plant bool)) {
	for i := range 4 {
		open, plant := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("open with O_TRUNC %t, planted %t", open, plant), func(t *testing.T) { f(t, open, plant) })
	}
}

// Once the call returned, a stat on its node says the size it set, and a read past it gives nothing. Planted
// (replayShowsCut), the stat says the size before the cut until the drain of its purge; the read looks at the
// purge entry itself (served).
func TestACutAnsweredByItsRecordIsSeenOnceItReturns(t *testing.T) {
	eachCut(t, func(t *testing.T, open, plant bool) {
		h, ino, fh := ownCutAnsweredByRecord(t, open, plant)
		if got := h.getattrSize(ino); (got != 0) != plant {
			t.Errorf("the call cut the file to 0 bytes and returned, and a stat says %d", got)
		}
		if got := h.read(ino, fh, 0, 64); len(got) != 0 {
			t.Errorf("the call cut the file to 0 bytes and returned, and a read gives %q", got)
		}
	})
}

// Once the call returned, a record appended under the file's lock is the file's first. Planted, it lands past
// the bytes the call cut.
func TestAnAppendAfterACutAnsweredByItsRecordStartsTheFile(t *testing.T) {
	eachCut(t, func(t *testing.T, open, plant bool) {
		h, ino, fh := ownCutAnsweredByRecord(t, open, plant)
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.held = true
		w := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 3, Data: []byte("new"), Flags: openAppend})
		steps := func() {
			for range 50 { // A read that polls the purge entry comes again until the purge ends.
				h.step()
			}
		}
		steps()
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		steps()
		h.purgeNow(ino)
		steps()
		h.held = false
		h.ok(w)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		o := otherNode(h)
		o.entry(o.lookup(meta.RootInode, "f"))
		if got := o.read(ino, o.open(ino).Fh, 0, 64); (string(got) == "new") == plant {
			t.Errorf("another node reads %q of a file cut to 0 bytes and appended \"new\"", got)
		}
	})
}

// A daemon that lives on truncates below its own acknowledged writes, and the truncate's answer is lost, so
// the record of its own Txn answers: the call returns with the claim of those writes ended, as with the
// first answer. The kernel sent the call once.
func TestATruncateSentOnceAndAnsweredByItsRecordEndsEarlierWrites(t *testing.T) {
	h, ino := othersFile(t)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}})
	h.recordAnswers(ino)
	h.held = false
	h.ok(u)
	if got := h.getattrSize(ino); got != 0 {
		t.Errorf("the call cut the file to 0 bytes and returned, and a stat says %d", got)
	}
}
