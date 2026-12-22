package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// closing is owner's close through fh, letting go of its lock of the kind.
func closing(ino, fh, owner uint64, flock bool) fuseproto.Request {
	if flock {
		return fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: owner, OpFlags: fuseproto.ReleaseFlockUnlock}
	}
	return fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: owner}
}

// takeSent takes the Txns h holds.
func (h *mount) takeSent() []TxnSend {
	s := h.sent
	h.sent = nil
	return s
}

// chunksLand answers every chunk write h holds.
func (h *mount) chunksLand() {
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
}

// A record a process appended under a lock it let go of is read and kept by the next holder on
// another node, though another process of its node was closing the locked file meanwhile: the
// close's release commits the file, and frees the key only with every write unlocked before it.
// The same holds of a record appended under a shared lock, beside others' shared locks.
func TestAReleaseCarriesTheWritesUnlockedWhileItCommitted(t *testing.T) {
	for i := range 8 {
		flock, back, typ := i&1 != 0, i&2 != 0, uint32(fuseproto.LockWrite)
		if i&4 != 0 {
			typ = fuseproto.LockRead
		}
		t.Run(fmt.Sprintf("flock=%v,writeback=%v,shared=%v", flock, back, i&4 != 0), func(t *testing.T) {
			h := newMount(t, Config{})
			if back {
				h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
			}
			ino, fh := h.create(meta.RootInode, "f")
			fh2 := h.open(ino).Fh
			other := otherNode(h)
			ofh := other.open(ino).Fh
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
			h.ok(h.write(ino, fh, 0, words(1, 0, 64)))

			// Process 1 closes: its release's commit is in flight.
			h.held = true
			h.send(closing(ino, fh, 1, flock))
			h.chunksLand()
			commit := h.takeSent()

			// Process 2 takes the lock, appends and unlocks, each call returning 0.
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, typ, flock)))
			w := h.write(ino, fh2, 64, words(2, 64, 64))
			h.chunksLand()
			h.ok(w)
			unlock := h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockUnlock, flock))
			for _, s := range commit {
				h.answerTxn(s)
				h.serve()
			}
			// What is in flight lands newest first until the key is free.
			for h.keys(ino, meta.InodeLock) > 0 && len(h.sent)+len(h.reads)+len(h.chunks) > 0 {
				if n := len(h.sent); n > 0 {
					s := h.sent[n-1]
					h.sent = h.sent[:n-1]
					h.answerTxn(s)
					h.serve()
				} else {
					h.step()
				}
			}
			h.ok(unlock)

			// Another node's process takes the lock and appends at the end it sees.
			other.ok(other.send(lk(fuseproto.OpSetlkw, ino, ofh, 3, 0, wholeFile, fuseproto.LockWrite, flock)))
			end := other.getattrSize(ino)
			other.ok(other.write(ino, ofh, end, words(3, int64(end), 64)))
			if got, want := h.data[ino][64:128], words(2, 64, 64); end != 128 || !bytes.Equal(got, want) {
				t.Errorf("the next holder saw %d bytes, not 128, and its append left %x where process 2's unlocked record %x was", end, got[:8], want[:8])
			}
		})
	}
}

// A successor frees the key of a release its predecessor left in flight only once the writes
// another process of the node let go of are committed: the next holder's kernel, which keeps its
// pages of the file while the mtime stands, reads them.
func TestASuccessorsSettleCarriesTheWritesItsPredecessorLeft(t *testing.T) {
	for _, flock := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		other := otherNode(h)
		ofh := other.open(ino).Fh
		pages := other.mtime(ino)

		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		h.held = true
		h.send(closing(ino, fh, 1, flock))
		h.held = false
		h.successor(h.m.Handles(nil), h.m.Locks(nil))

		other.ok(other.send(lk(fuseproto.OpSetlkw, ino, ofh, 3, 0, wholeFile, fuseproto.LockWrite, flock)))
		if other.mtime(ino) == pages {
			t.Errorf("flock %v: the next holder is shown the mtime its kernel keeps pages of, from before the last holder's write", flock)
		}
	}
}

// An unlock ends though another process of the node goes on writing the file under no lock: its
// writes are not the lock's to carry.
func TestAReleaseWaitsForNoWriterOutsideTheLock(t *testing.T) {
	for _, closes := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		fh2 := h.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.held = true
		if closes {
			h.send(closing(ino, fh, 1, false))
		} else {
			h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		}
		for i := 0; h.keys(ino, meta.InodeLock) > 0; i++ {
			if i == 8 {
				t.Fatalf("closes %v: the key is held after %d commits, each with a write of another process under no lock in it", closes, i)
			}
			w := h.write(ino, fh2, 128, words(uint64(i), 0, 8))
			h.chunksLand()
			h.ok(w)
			for _, s := range h.takeSent() {
				h.answerTxn(s)
				h.serve()
			}
		}
	}
}

// A lock, a write under it and an unlock cost three Txns: the key taken, the write's size
// and mtime committed, and the key freed. Without a write the commit is spared.
func TestALockHoldCostsItsKeyAndOneCommit(t *testing.T) {
	for _, flock := range []bool{false, true} {
		for _, writes := range []int{0, 1, 3} {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.txns = nil
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
			for i := range writes {
				h.ok(h.write(ino, fh, 0, words(uint64(i), 0, 64)))
			}
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, flock)))
			if got, want := len(h.txns), 2+min(writes, 1); got != want {
				t.Errorf("flock %v: a lock, %d writes and an unlock sent %d Txns, want %d", flock, writes, got, want)
			}
		}
	}
}

// A release whose commit fails loses the node's buffered writes with it: flushed after the key
// is free, they would land over the next holder's.
func TestALostReleaseLeavesNoBufferedWriteToFlushLater(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 256)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	fh2 := h.open(ino).Fh
	other := otherNode(h)
	ofh := other.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.write(ino, fh, 256, words(1, 256, 64)))
	h.truncatedElsewhere(ino)

	// Process 1 closes: its release's commit waits for the truncate's purge. Process 2 writes
	// under the lock meanwhile, and the commit fails.
	h.held = true
	h.send(closing(ino, fh, 1, true))
	for len(h.reads) == 0 || !h.reads[0].Poll {
		if !h.step() {
			t.Fatal("the release's commit waits for no purge")
		}
	}
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.write(ino, fh2, 64, words(2, 64, 64)))
	h.held = false
	for _, rd := range h.reads {
		h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
	}
	h.reads = nil
	h.serve()
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockUnlock, true)))

	other.ok(other.send(lk(fuseproto.OpSetlkw, ino, ofh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
	other.ok(other.write(ino, ofh, 64, words(3, 64, 64)))
	other.ok(other.send(lk(fuseproto.OpSetlk, ino, ofh, 3, 0, wholeFile, fuseproto.LockUnlock, true)))
	h.errno(h.sync(fuseproto.OpFsync, ino, fh2), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh2}))
	if got, want := h.data[ino][64:128], words(3, 64, 64); !bytes.Equal(got, want) {
		t.Fatalf("the next holder's write reads %x, not %x", got[:8], want[:8])
	}
}

// A flock upgrade drops its owner's shared lock at once, as Linux does, though another holder of
// the node then refuses it. A settle of the key that has been going again since its group halted
// still commits the writes made under the dropped lock before it lowers the key.
func TestARetriedSettleCarriesTheWritesOfAFlockDroppedToUpgrade(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2, fh3 := h.open(ino).Fh, h.open(ino).Fh
	end := uint64(0)
	append64 := func(fh uint64) {
		w := h.write(ino, fh, end, words(2, int64(end), 64))
		h.chunksLand()
		h.ok(w)
		end += 64
	}
	exclusive := func() bool {
		ks := lockKeys(h, ino)
		return len(ks) == 1 && ks[0].Mode == meta.LockFlock|meta.LockExclusive
	}
	// quiet answers all but polls, each Txn that would lower the key ErrHalted while halted.
	quiet := func(halted bool) {
		for {
			if i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll }); i >= 0 {
				rd := h.reads[i]
				h.reads = slices.Delete(h.reads, i, i+1)
				h.answerRead(rd)
			} else if len(h.sent) == 0 {
				return
			} else if s := h.sent[0]; halted && !slices.ContainsFunc(s.Txn.Ops, func(o meta.Op) bool { return bytes.Equal(o.Key, h.m.key(nil, ino, meta.InodeAttr, nil)) }) {
				h.sent = h.sent[1:]
				h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrHalted, &h.out)
			} else {
				h.sent = h.sent[1:]
				h.answerTxn(s)
			}
			h.serve()
			if !exclusive() {
				if got := h.attr(ino).Size; got != end {
					t.Fatalf("the key is lowered with %d bytes committed, not %d", got, end)
				}
			}
		}
	}
	poll := func(halted bool) {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
		quiet(halted)
	}

	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	append64(fh)
	h.held = true
	h.send(closing(ino, fh, 1, true))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockRead, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh3, 3, 0, wholeFile, fuseproto.LockRead, true)))
	append64(fh2)
	quiet(true)
	append64(fh2)
	poll(true)
	append64(fh2)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, true)), EAGAIN)
	poll(false)
	if exclusive() {
		t.Fatal("the key keeps a mode no process holds")
	}
}

// A flush keeps the buffer its chunk write names until that write completes, though a release's failed
// commit gives up the node's writes, or the mount takes another session, meanwhile: the chunk client may
// copy the bytes only on a later tick.
func TestAFlushInFlightKeepsItsBuffer(t *testing.T) {
	for _, by := range []string{"a lost release", "a new session"} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 256)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		fh2 := h.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
		h.ok(h.write(ino, fh, 256, words(1, 256, 64)))
		h.truncatedElsewhere(ino)
		h.held = true
		h.send(closing(ino, fh, 1, true))
		for len(h.reads) == 0 || !h.reads[0].Poll {
			if !h.step() {
				t.Fatal("the release's commit waits for no purge")
			}
		}
		h.ok(h.write(ino, fh2, 64, words(2, 64, 64)))
		h.sync(fuseproto.OpFsync, ino, fh2)
		if len(h.chunks) != 1 {
			t.Fatalf("%d chunk writes in flight, the fsync's flush wanted", len(h.chunks))
		}
		c := h.chunks[0]
		want := bytes.Clone(c.Data)
		if by == "a new session" {
			h.m.SetSession(9, &h.out)
		} else {
			for _, rd := range h.reads {
				if rd.Poll {
					h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
				}
			}
			h.reads = nil
		}
		h.serve()
		if !bytes.Equal(c.Data, want) {
			t.Errorf("%s: the chunk write in flight names bytes %x, not %x: its buffer was freed under it", by, c.Data[:8], want[:8])
		}
		h.chunks = nil
		h.answerChunk(c)
		if b := h.m.nodes[ino]; b != nil && b.wb.buf != core.NoBuf || h.m.wbBytes != 0 {
			t.Errorf("%s: the flush completed and the mount still counts %d buffered bytes", by, h.m.wbBytes)
		}
	}
}

// A release's commit reads the attributes again once refused. When the mount leaves its session
// meanwhile, the writes it carried are lost and their handles told, so it commits nothing under the
// new session: the times another node set since stay.
func TestACommitTheMountsFenceLeftNothingToCarryKeepsAnotherNodesMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.open(ino)
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	commit := h.takeSent()
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	other.ok(other.write(ino, ofh, 0, words(2, 0, 128)))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))
	h.answerTxn(commit[0])
	h.serve()
	if len(h.reads) == 0 {
		t.Fatal("the refused commit reads nothing again")
	}
	h.m.SetSession(9, &h.out)
	other.ok(other.send(utimes(ino, 5)))
	want := other.attr(ino).Mtime
	h.held = false
	h.settle()
	if got := other.attr(ino).Mtime; got != want {
		t.Errorf("the mtime is %d, another node set %d", got, want)
	}
}
