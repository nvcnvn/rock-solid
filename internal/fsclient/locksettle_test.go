package fsclient

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// refuse fails each Txn h holds with err, and each Read but polls too when reads, answering the
// Reads otherwise, until only polls are left. Past four failures it fails the test: a refused
// settle that starts again at once would fail forever.
func (h *mount) refuse(err error, reads bool) {
	h.t.Helper()
	n := 0
	for {
		if i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll }); i >= 0 {
			rd := h.reads[i]
			h.reads = slices.Delete(h.reads, i, i+1)
			if reads {
				h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
				n++
			} else {
				h.answerRead(rd)
			}
		} else if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.m.TxnDone(&h.ctx, s.Token, nil, err, &h.out)
			n++
		} else {
			return
		}
		if n > 4 {
			h.t.Fatalf("a refused settle went again at once, %d refusals", n)
		}
		h.serve()
	}
}

// settlePoll is the index of the polled Read of a settle of the session's key h holds, -1 if none.
func (h *mount) settlePoll() int {
	return slices.IndexFunc(h.reads, func(rd Read) bool {
		w, ok := h.m.waits[rd.Token]
		return rd.Poll && ok && w.o.req.Unique == 0 && w.o.req.LockOwner == 0
	})
}

func sessionKeys(h *mount, ino uint64) []meta.Key {
	return slices.DeleteFunc(lockKeys(h, ino), func(k meta.Key) bool { return k.Session != h.m.cfg.Session })
}

// A settle of the session's key whose Txn a halted group or a group that left the shard map
// refuses goes again, polling with a wait that doubles, until it lands: ended, it would leave the
// key held with no lock needing it and nothing to free it, and another node's lock of the file
// waiting on it until the session ended. A closed process's settle and a flock upgrade's both do.
func TestASettleRefusedByAnErrorThatClearsGoesAgain(t *testing.T) {
	for _, c := range []struct {
		name  string
		start func(h *mount, ino, fh uint64)
	}{
		{"close", func(h *mount, ino, fh uint64) {
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			h.held = true
			h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
		}},
		{"flock upgrade", func(h *mount, ino, fh uint64) {
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
			b := otherNode(h)
			b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{7, 8}})
			b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 2, 0, wholeFile, fuseproto.LockRead, true)))
			h.held = true
			h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true))
		}},
	} {
		for _, err := range []error{meta.ErrHalted, meta.ErrGroupGone} {
			t.Run(c.name+"/"+err.Error(), func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				c.start(h, ino, fh)
				for _, want := range []core.Tick{PurgePoll, 2 * PurgePoll} {
					h.refuse(err, false)
					i := h.settlePoll()
					if i < 0 {
						t.Fatalf("nothing settles the key again, keys %+v", sessionKeys(h, ino))
					}
					if got := max(PurgePoll, h.reads[i].After); got != want {
						t.Fatalf("the settle waits %d to go again, want %d", got, want)
					}
					if len(sessionKeys(h, ino)) == 0 {
						t.Fatal("the refused settle freed the key")
					}
					if !slices.ContainsFunc(h.m.ops, func(o *op) bool { return stepName(o) == "retry" }) {
						t.Fatal("no request in hand names the settle's retry")
					}
					rd := h.reads[i]
					h.reads = slices.Delete(h.reads, i, i+1)
					h.answerRead(rd)
					h.serve()
				}
				h.settle()
				for h.pollOnce() {
				}
				if ks := sessionKeys(h, ino); len(ks) != 0 {
					t.Fatalf("the settle that went again left keys %+v", ks)
				}
				if len(h.m.ops) != 0 {
					t.Fatalf("%d requests in hand", len(h.m.ops))
				}
			})
		}
	}
}

// A settle refused by an error that never clears, as of a request meta does not take, ends rather
// than go again, which would be refused the same forever; the mount's dump names the key it left,
// and the file's next lock and unlock on the mount frees it.
func TestASettleRefusedForGoodEndsAndTheDumpNamesItsKey(t *testing.T) {
	for _, reads := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.held = true
		flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
		h.refuse(meta.ErrMalformed, reads)
		h.held = false
		h.ok(flush)
		if h.settlePoll() >= 0 || len(h.m.ops) != 0 {
			t.Fatalf("reads %v: a settle refused for good goes again, %d requests in hand", reads, len(h.m.ops))
		}
		if len(sessionKeys(h, ino)) == 0 {
			t.Fatalf("reads %v: the refused settle freed the key", reads)
		}
		if d := string(h.m.Dump(nil)); !strings.Contains(d, "lock key no lock needs") || strings.Contains(d, "refused: "+meta.ErrMalformed.Error()) == reads {
			t.Fatalf("reads %v: the dump does not name the key left, with the Txn's refusal:\n%s", reads, d)
		}
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
		if ks := sessionKeys(h, ino); len(ks) != 0 {
			t.Fatalf("reads %v: the next lock and unlock left keys %+v", reads, ks)
		}
		if d := string(h.m.Dump(nil)); strings.Contains(d, "lock key no lock needs") {
			t.Fatalf("reads %v: the dump names a key no longer held:\n%s", reads, d)
		}
	}
}

// refusedSettle is a mount whose process 1 held a write lock of f and closed it, the close's
// unlock and the settle after it refused ErrHalted: the settle polls to go again. fh2 is a second
// open file of f, opened before.
func refusedSettle(t *testing.T) (h *mount, ino, fh, fh2 uint64) {
	h = newMount(t, Config{})
	ino, fh = h.create(meta.RootInode, "f")
	fh2 = h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	h.refuse(meta.ErrHalted, false)
	if h.settlePoll() < 0 {
		t.Fatal("no settle polls")
	}
	return h, ino, fh, fh2
}

func settles(h *mount) int {
	n := 0
	for _, o := range h.m.ops {
		if locking(o) && o.req.Unique == 0 && o.req.LockOwner == 0 {
			n++
		}
	}
	return n
}

// Status names a settle going again at step "retry" for as long as it goes again: a newer session
// table, which the node takes whenever any session starts or is fenced, does not hide it.
func TestASettleGoingAgainStaysNamedAfterANewSessionTable(t *testing.T) {
	h, _, _, _ := refusedSettle(t)
	named := func() bool {
		return slices.ContainsFunc(h.m.ops, func(o *op) bool { return stepName(o) == "retry" })
	}
	if !named() {
		t.Fatal("no request in hand names the retry")
	}
	h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7}})
	if !named() {
		var steps []string
		for _, o := range h.m.ops {
			steps = append(steps, stepName(o))
		}
		t.Fatalf("after a newer session table the settle going again is named %q, not \"retry\"", steps)
	}
}

// Another process of the mount takes the lock between the refusal and the retry: the retry keeps
// the key its lock needs.
func TestASettleGoingAgainKeepsTheKeyAnotherProcessTook(t *testing.T) {
	h, ino, _, fh2 := refusedSettle(t)
	u := h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	h.ok(u)
	for h.pollOnce() {
	}
	if len(sessionKeys(h, ino)) == 0 {
		t.Fatal("the retried settle freed the key process 2's lock needs")
	}
	if settles(h) != 0 {
		t.Fatalf("%d settles in hand", settles(h))
	}
	u = h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockUnlock, false))
	h.settle()
	h.ok(u)
	if ks := sessionKeys(h, ino); len(ks) != 0 {
		t.Fatalf("keys %+v left after process 2's unlock", ks)
	}
}

// The mount moves to a new session between the refusal and the retry, and a process takes the
// lock under it: the retry, now of the new session, keeps that key.
func TestASettleGoingAgainAfterANewSessionKeepsItsKey(t *testing.T) {
	for _, relock := range []bool{false, true} {
		h, ino, _, _ := refusedSettle(t)
		h.m.SetSession(9, &h.out)
		h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{9}})
		h.serve()
		if relock {
			h.held = false
			fh3 := h.open(ino).Fh
			h.held = true
			u := h.send(lk(fuseproto.OpSetlk, ino, fh3, 3, 0, wholeFile, fuseproto.LockWrite, false))
			h.settle()
			h.ok(u)
		}
		for h.pollOnce() {
		}
		if settles(h) != 0 {
			t.Fatalf("relock %v: %d settles in hand", relock, settles(h))
		}
		got := slices.ContainsFunc(lockKeys(h, ino), func(k meta.Key) bool { return k.Session == 9 })
		if got != relock {
			t.Fatalf("relock %v: session 9 holds a key %v, keys %+v", relock, got, lockKeys(h, ino))
		}
	}
}

// The file is closed and unlinked between the refusal and the retry: the retry ends.
func TestASettleGoingAgainOfAnUnlinkedFileEnds(t *testing.T) {
	h, ino, fh, fh2 := refusedSettle(t)
	h.held = false
	for _, f := range []uint64{fh, fh2} {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: f}))
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.held = true
	for h.pollOnce() {
	}
	if settles(h) != 0 {
		t.Fatalf("%d settles in hand", settles(h))
	}
	if ks := sessionKeys(h, ino); len(ks) != 0 {
		t.Fatalf("keys %+v left", ks)
	}
}

// The daemon restarts while its settle goes again: the successor adopts the file's key from the
// state and settles it, and the predecessor's late unlock, which checks its own value, frees
// nothing the successor's process took since.
func TestASuccessorSettlesTheKeyARetryingPredecessorLeft(t *testing.T) {
	h, ino, _, _ := refusedSettle(t)
	i := h.settlePoll()
	rd := h.reads[i]
	h.reads = slices.Delete(h.reads, i, i+1)
	h.answerRead(rd)
	h.serve()
	for len(h.sent) == 0 && len(h.reads) > 0 && !h.reads[0].Poll {
		rd, h.reads = h.reads[0], h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	late := h.sent
	if len(late) == 0 {
		t.Fatal("the retry sent no Txn")
	}
	h.held = false
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.settle()
	if ks := sessionKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the successor left keys %+v", ks)
	}
	fh := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	for _, s := range late {
		h.apply(s.Txn)
	}
	if len(sessionKeys(h, ino)) == 0 {
		t.Fatal("the predecessor's late unlock freed the successor's key")
	}
}

// Each close of a locked file while the group stays halted needs a settle, and the one already
// waiting to go again covers it, as it works out the mode at its next try: one polls, not one per
// close.
func TestClosesDuringAnOutageShareOneSettleGoingAgain(t *testing.T) {
	h, ino, fh, _ := refusedSettle(t)
	for range 5 {
		u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
		h.refuse(meta.ErrHalted, false)
		h.ok(u)
		h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
		h.refuse(meta.ErrHalted, false)
	}
	if n := settles(h); n > 1 {
		t.Fatalf("%d settles of one file's key in hand, each polling", n)
	}
}

// A lock's own commit refused by an error that clears is no settle: it ends, the writes it carried
// lost, rather than poll the file's lock keys.
func TestARefusedOwnCommitOfALockDoesNotPoll(t *testing.T) {
	for _, err := range []error{meta.ErrHalted, meta.ErrGroupGone} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 0, []byte("abc")))
		h.held = true
		h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		commits := 0
		for len(h.sent) > 0 || len(h.reads) > 0 && !h.reads[0].Poll {
			if len(h.reads) > 0 && !h.reads[0].Poll {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			} else {
				s := h.sent[0]
				h.sent = h.sent[1:]
				if w := h.m.waits[s.Token]; ownCommit(w.o) {
					commits++
					h.m.TxnDone(&h.ctx, s.Token, nil, err, &h.out)
				} else {
					h.answerTxn(s)
				}
			}
			h.serve()
		}
		if commits == 0 {
			t.Fatalf("%v: no own commit was sent", err)
		}
		for _, o := range h.m.ops {
			if ownCommit(o) {
				t.Fatalf("%v: a refused own commit is still in hand at step %s", err, stepName(o))
			}
		}
	}
}

// The dump names a key left by a settle refused for good only: not a key a process's lock needs,
// nor one whose settle is going again.
func TestTheDumpNamesNoKeyALockNeedsOrASettleGoingAgainHolds(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	if d := string(h.m.Dump(nil)); strings.Contains(d, "lock key no lock needs") {
		t.Fatalf("the dump names a key a held lock needs:\n%s", d)
	}
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	h.refuse(meta.ErrHalted, false)
	if h.settlePoll() < 0 {
		t.Fatal("no settle goes again")
	}
	if d := string(h.m.Dump(nil)); strings.Contains(d, "lock key no lock needs") {
		t.Fatalf("the dump names a key whose settle is going again:\n%s", d)
	}
}
