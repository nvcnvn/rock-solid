package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// TestAWriteMadeBetweenTheReadsAfterAResentCutStays with one step more: once the write past the cut is
// acknowledged, another node changes the file's mode, which moves its ctime past the one the write was sent
// under. The purge of the cut had ended before the write, so nothing cut it: it stays, and an fsync of it that
// returned 0 leaves a size that covers it. Linux lets no write through beside a truncate, but it does beside an
// open with O_TRUNC. That one asks for its record only if the file is not empty: another node wrote the file
// since the dead daemon's cut and cut it to 1 byte, and the entry the call reads is that cut's. Without the rule
// (replayShowsCut) the write stays.
func TestAWriteMadeBetweenTheReadsAfterAResentCutStaysThoughTheModeChanges(t *testing.T) {
	for i := range 4 {
		open, unshown, size := i&1 != 0, i&2 != 0, uint64(2)
		t.Run(fmt.Sprintf("open with O_TRUNC %t, without the rule %t", open, unshown), func(t *testing.T) {
			h, ino := othersFile(t)
			call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtimeNow, Size: size}}
			if open {
				call, size = truncOpen, 1
			}
			h.apply(h.killedAt(&call, truncates(h, ino)).Txn)
			if open {
				h.purgeNow(ino)
				a := h.beside(5)
				a.entry(a.lookup(meta.RootInode, "f"))
				afh := a.open(ino).Fh
				a.ok(a.write(ino, afh, 0, []byte("xyz")))
				a.ok(a.sync(fuseproto.OpFsync, ino, afh))
				a.resize(ino, size)
			}
			h.restart()
			h.m.plant.replayShowsCut = unshown
			h.held = false
			h.entry(h.lookup(meta.RootInode, "f"))
			fh := h.open(ino).Fh
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.held = true
			waits := h.write(ino, fh, size, []byte("a")) // Its poll of the purge entry is on its way.
			polls := h.reads
			h.reads = nil
			if len(polls) != 1 || h.replied(waits) {
				t.Fatalf("a write past the cut sent %d reads and is answered %t, want one of the purge entry and no answer", len(polls), h.replied(waits))
			}
			u := h.resend(call)
			// To the record's answer, after which the call reads what the cut left.
			for n := h.m.node(ino); n.busy == nil || n.busy.step != stepReread; {
				if len(h.openers) > 0 {
					tok := h.openers[0].Token
					h.openers = h.openers[1:]
					h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
					h.serve()
				} else if !h.step() {
					t.Fatal("the resent call asks for no record")
				}
			}
			for i, rd := range h.reads { // The entry's answer comes first, where the call asked for it.
				if bytes.Equal(rd.Start, h.m.key(nil, ino, meta.SlotPurge, nil)) {
					h.reads = slices.Delete(h.reads, i, i+1)
					h.answerRead(rd)
					h.serve()
					break
				}
			}
			h.purgeNow(ino)
			h.answerRead(polls[0])
			h.serve()
			w := h.write(ino, fh, size, []byte("abc"))
			for len(h.chunks) > 0 {
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(c)
				h.serve()
			}
			h.ok(w)
			a := h.attr(ino)
			a.Mode, a.Ctime = a.Mode^0o100, meta.Ctime(&a, 0)
			h.setAttr(ino, a) // Another node's chmod.
			for h.step() {
			}
			h.held = false
			h.ok(u)
			h.ok(waits)
			if got := h.read(ino, fh, size, 64); string(got) != "abc" {
				t.Errorf("the node reads %q of the \"abc\" it wrote", got)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if got := h.attr(ino).Size; got != size+3 {
				t.Errorf("the file holds %d bytes of the %d synced", got, size+3)
			}
		})
	}
}

// A fenced node held no lock, and its commit is on its way. Another node takes the file's lock, looks at the
// file, and only then does the commit reach the leader. late says which table that leader holds: one that still
// lists the session, which nothing the lock's holder named is newer than, or the one that fences it.
func TestAFencedWritersLateCommitUnderAnotherNodesLock(t *testing.T) {
	still := gone
	still.Version, still.Acked, still.Live, still.Incs = 1, 1, []uint64{7, 8, 9}, []uint64{1, 1, 1}
	for _, c := range []struct {
		name  string
		table chunkstore.SessionTable
		lands bool
	}{{"the leader has not heard of the fence", still, true}, {"it has", gone, false}} {
		t.Run(c.name, func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, false)
			b := sessionNode(h, 8, c.table)
			fh := b.open(ino).Fh
			b.ok(b.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
			if got := b.getattrSize(ino); got != 4 {
				t.Fatalf("the holder sees %d bytes, want 4", got)
			}
			if err := h.lateTo(commit, 7, 1, c.table, false); (err == nil) != c.lands {
				t.Errorf("the leader answers %v", err)
			}
			if got := h.attr(ino).Size; (got == 8) != c.lands {
				t.Errorf("under the other node's lock the file holds %d bytes", got)
			}
			if b.m.floor > c.table.Acked {
				t.Errorf("the lock names table %d, newer than the leader's", b.m.floor)
			}
		})
	}
}

// The daemon's own cut landed with its answer lost, after "abc" was acknowledged past it. Between any two answers
// of the call sent again the daemon dies, or another node takes the file's last name and its owner frees it, whose
// entry holds the cut's too. After a death the next daemon answers the call and the file has the size it set; with
// the file gone the call says so and a read never says that the file ends.
func TestAResentCutEndsWellWhateverComesBetweenItsReads(t *testing.T) {
	for _, open := range []bool{false, true} {
		for _, frees := range []bool{false, true} {
			t.Run(fmt.Sprintf("open with O_TRUNC %t, the file is freed %t", open, frees), func(t *testing.T) {
				steps := 0
				for at, more := 0, true; more; at++ {
					h, ino := othersFile(t)
					call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
					if open {
						call = truncOpen
					}
					h.killedAt(&call, truncates(h, ino))
					h.restart()
					h.held = false
					h.entry(h.lookup(meta.RootInode, "f"))
					fh := h.open(ino).Fh
					h.ok(h.write(ino, fh, 3, []byte("abc")))
					h.held = true
					u := h.resend(call)
					cut := h.until(truncates(h, ino))
					if cut.Txn == nil {
						t.Fatal("the call sent no truncate")
					}
					if r := h.apply(cut.Txn); r.FailedCheck != -1 {
						t.Fatal(r)
					}
					h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
					h.serve()
					more = false
					for i := 0; !h.replied(u); i++ {
						if i == at {
							more = true
							if frees {
								a, p := h.attr(ino), meta.Purge{}
								a.Nlink, a.Ctime = 0, meta.Ctime(&a, 0)
								h.setAttr(ino, a)
								p, pending := h.purgeOf(ino)
								if !pending {
									t.Fatal("the cut left no entry")
								}
								f := meta.FS{Volume: vol}
								if err := f.Free(ino, &a, &p); err != nil {
									t.Fatal(err)
								}
								if r := h.apply(&f.Txn); r.FailedCheck != -1 {
									t.Fatal(r)
								}
							} else {
								h.restart()
								h.reads, h.sent, h.openers = nil, nil, nil
								u = h.resend(call)
							}
						}
						if len(h.openers) > 0 {
							tok := h.openers[0].Token
							h.openers = h.openers[1:]
							h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
							h.serve()
						} else if !h.step() {
							t.Fatalf("event at step %d: the call is never answered", at)
						}
					}
					h.held = false
					steps++
					errno, _ := h.reply(u)
					switch {
					case !more, !frees:
						if errno != 0 {
							t.Errorf("event at step %d: errno %d", at, errno)
						}
						if got := h.getattrSize(ino); got != 0 {
							t.Errorf("event at step %d: a stat says %d bytes, the call cut the file to none", at, got)
						}
					case errno == 0:
					case errno != int32(ESTALE) && errno != int32(ENOENT):
						t.Errorf("freed at step %d: errno %d", at, errno)
					}
				}
				t.Logf("%d places", steps)
			})
		}
	}
}

// What recall.tla's CutSince, PurgedSince and PurgeFirst ask of the metadata: the commit of a fenced node, on its
// way since before a truncate to the size it compares, or a settle, is refused while the purge is pending and
// once it ended. The size alone would let it land.
func TestALateCommitIsRefusedOverACutAndASettle(t *testing.T) {
	for i := range 4 {
		settles, purged := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("a settle %t, its purge ended %t", settles, purged), func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, false)
			if settles {
				a, f := h.attr(ino), meta.FS{Volume: vol}
				if err := f.Settle(ino, &a, 0); err != nil {
					t.Fatal(err)
				}
				if r := h.apply(&f.Txn); r.FailedCheck != -1 {
					t.Fatal(r)
				}
			} else {
				b := sessionNode(h, 8, gone)
				b.entry(b.lookup(meta.RootInode, "log"))
				b.resize(ino, 2)
				b.purgeNow(ino)
				b.resize(ino, 4)
			}
			if _, pending := h.purgeOf(ino); purged {
				h.purgeNow(ino)
			} else if !pending && settles {
				t.Fatal("no purge is pending")
			}
			if got := h.attr(ino).Size; got != 4 {
				t.Fatalf("the file holds %d bytes, want the 4 the commit compares", got)
			}
			if r := h.apply(commit); r.FailedCheck == -1 {
				t.Errorf("the late commit lands, and the file holds %d bytes", h.attr(ino).Size)
			}
		})
	}
}

// A truncate below the node's own uncommitted writes and above the committed size leaves a purge entry. While its
// answer is on its way the node's session is fenced and it takes the next one, which drops those writes. A write
// past the truncate's size through a handle of the new session waits for the purge all the same, or the purge
// zeroes it: its fsync returned 0, so the file holds it. Seed 322167608790 of the truncate run closing silently
// found it, before the ten commits under review; with them the seed takes another path.
func TestAWriteWaitsForThePurgeOfATruncateThatOutlivedItsSession(t *testing.T) {
	for _, ends := range []bool{false, true} {
		t.Run(fmt.Sprintf("the session ends %t", ends), func(t *testing.T) {
			h, ino := othersFile(t)
			h.entry(h.lookup(meta.RootInode, "f"))
			fh := h.open(ino).Fh
			h.ok(h.write(ino, fh, 3, []byte("old456")))
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 6}})
			cut := h.until(truncates(h, ino))
			if cut.Txn == nil {
				t.Fatal("the truncate sent no Txn")
			}
			r := h.apply(cut.Txn)
			if _, pending := h.purgeOf(ino); r.FailedCheck != -1 || !pending {
				t.Fatalf("the truncate's Txn: %+v, a purge pending %t", r, pending)
			}
			if ends {
				h.m.SetSession(h.m.cfg.Session+1, &h.out)
				h.serve()
			}
			h.m.TxnDone(&h.ctx, cut.Token, &r, nil, &h.out)
			h.serve()
			h.held = false
			h.reply(u)
			fh = h.open(ino).Fh
			h.sync(fuseproto.OpFsync, ino, fh) // Hears of the loss of "old456".
			h.held = true
			w := h.write(ino, fh, 6, []byte("new"))
			for range 20 {
				h.step()
			}
			if h.replied(w) {
				t.Error("a write past the cut is acknowledged while the purge of the cut is pending")
			}
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			for range 20 {
				h.step()
			}
			h.purgeNow(ino)
			for range 20 {
				h.step()
			}
			h.held = false
			h.ok(w)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			o := otherNode(h)
			o.entry(o.lookup(meta.RootInode, "f"))
			if got := o.read(ino, o.open(ino).Fh, 6, 64); string(got) != "new" {
				t.Errorf("another node reads %q of the \"new\" that was synced", got)
			}
		})
	}
}
