package fsclient

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// interleaving is one UNLINK, RMDIR or RENAME of f while another node saves over f, moves it away and back or
// takes it, and while each of its Txns' answers may be lost: to a change of leader, a daemon's restart or a
// lost session. A copy of a Txn sent before may reach the shard at any time, also long after the call was answered.
type interleaving struct {
	h, o *mount
	r    fuseproto.Request
	rng  *rand.Rand
	log  []string
	// late are copies of the call's Txns still under way; done the Txns of it that did its work.
	late   []meta.Txn
	done   int
	made   int
	dir    bool
	seen   map[string]int
	copies int
}

// Which Txns of the call may reach the shard a second time later: none; one whose send was not answered, as one
// a dead daemon left in a socket; or also one whose answer came, once the mount sent the call's Txns more than once.
// A Txn sent once and answered was read once: the router sends again unasked only what a node refused unproposed.
const (
	copiesNone = iota
	copiesUnanswered
	copiesAll
)

func (x *interleaving) note(f string, a ...any) { x.log = append(x.log, fmt.Sprintf(f, a...)) }

// put applies t, one of the call's, and counts it when it did the call's work.
func (x *interleaving) put(what string, t *meta.Txn) meta.Result {
	r := x.h.apply(t)
	x.note("%s: failed check %d, replayed %v", what, r.FailedCheck, r.Replayed)
	if r.FailedCheck < 0 && !r.Replayed {
		x.done++
	}
	return r
}

// other is one call of the other node.
func (x *interleaving) other() {
	root, f, o := uint64(meta.RootInode), string(x.r.Name), x.o
	x.made++
	n := fmt.Sprint("n", x.made)
	mk := func(dir bool) {
		if dir {
			o.mkdir(root, n)
		} else {
			o.create(root, n)
		}
	}
	var u uint64
	what := x.rng.IntN(8)
	switch what {
	case 0, 1, 2:
		mk(x.dir)
		u = o.rename(root, n, root, f)
	case 3:
		u = o.rename(root, f, root, "away")
	case 4:
		u = o.rename(root, "away", root, f)
	case 5:
		u = o.rename(root, f, root, "old"+n)
		mk(!x.dir)
		o.rename(root, n, root, f)
	case 6:
		u = o.unlink(f)
	case 7:
		mk(x.dir)
		u = o.rename(root, n, root, "g")
	}
	errno, _ := o.reply(u)
	x.note("other %d: %d", what, errno)
	o.replies = nil
}

// after is what follows the call's answer: the mount's next change in the directory, from which on its shard
// has dropped the call's record, the other node's calls, and only then the copies still under way, those that
// step left there: of a Txn whose answer was lost, or of a call whose Txns the mount sent more than once.
func (x *interleaving) after() {
	x.h.create(meta.RootInode, "after")
	for range len(x.late) {
		x.other()
	}
	for i := range x.late {
		var r meta.Result
		err := x.h.s.Apply(&x.late[i], &r)
		x.note("a copy after the answer: failed check %d, replayed %v, %v", r.FailedCheck, r.Replayed, err)
		if errors.Is(err, meta.ErrForgotten) {
			x.seen["forgotten"]++
		} else if err != nil {
			x.h.t.Fatal(err)
		} else if r.FailedCheck < 0 && !r.Replayed {
			x.done++
		}
	}
}

// answered is the call's errno, if it is out.
func (x *interleaving) answered() (int32, bool) {
	for _, u := range []uint64{x.r.Unique, x.r.Unique | fuseproto.UniqueResend} {
		if x.h.replied(u) {
			e, _ := x.h.reply(u)
			return e, true
		}
	}
	return 0, false
}

func (x *interleaving) again(lost bool) {
	h := x.h
	h.reads, h.sent = nil, nil
	if lost {
		h.restartLost(x.r.Unique)
	} else {
		// The memfd hands on under which session a request was first sent.
		first := h.m.firstSent
		h.restart()
		h.m.firstSent = first
	}
	h.resend(x.r)
}

func (x *interleaving) step() {
	h := x.h
	switch k := x.rng.IntN(20); {
	case k < 6 && x.made < 12:
		x.other()
		return
	case k == 6 && len(x.late) > 0:
		i := x.rng.IntN(len(x.late))
		x.put("a late copy", &x.late[i])
		return
	case k == 7:
		x.note("restart")
		x.seen["restarts"]++
		x.again(false)
		return
	case k == 8:
		x.note("session lost")
		x.seen["sessions"]++
		x.again(true)
		return
	}
	if len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
		return
	}
	if len(h.sent) == 0 {
		h.t.Fatalf("nothing in flight and no answer: %v", x.log)
	}
	s := h.sent[0]
	h.sent = h.sent[1:]
	copied := cloneTxn(s.Txn)
	k := x.rng.IntN(8)
	o := h.m.waits[s.Token].o
	twice := o.copied || o.req.Unique&fuseproto.UniqueResend != 0
	if k >= 4 && x.copies >= copiesUnanswered || twice && x.copies == copiesAll {
		x.late = append(x.late, copied)
	}
	switch {
	case k < 4:
		r := x.put("answered", s.Txn)
		h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	case k == 4:
		x.put("applied, answer lost with the leader", s.Txn)
		x.seen["lost"]++
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	case k == 5:
		x.note("dropped")
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	case k == 6:
		x.put("applied, answer lost with the daemon", s.Txn)
		x.seen["lost"]++
		x.again(false)
		return
	default:
		x.put("applied, answer lost with the session", s.Txn)
		x.seen["lost"]++
		x.again(true)
		return
	}
	h.serve()
}

// A call does its work once at most, whatever is lost and whenever its name is replaced, and answers 0 exactly
// when it did: neither a restart nor a lost session does it again on the name's next file.
func TestACallOnANameIsDoneOnceInEveryInterleaving(t *testing.T) { interleave(t, copiesNone) }

// The same with a copy of an unanswered Txn arriving late, while the call is in hand.
func TestACallOnANameIsDoneOnceWithACopyOfAnUnansweredTxn(t *testing.T) {
	interleave(t, copiesUnanswered)
}

// The same with a copy of an answered Txn too, where the mount sent more than one.
func TestACallOnANameIsDoneOnceWithACopyOfAnyTxn(t *testing.T) { interleave(t, copiesAll) }

func interleave(t *testing.T, copies int) {
	seen := map[string]int{}
	bad := 0
	seeds.Run(t, 1, 500, func(seed uint64) {
		rng := rand.New(rand.NewPCG(sim.Salted(seed), 476))
		h := newMount(t, Config{CaseIndex: rng.IntN(4) == 0})
		root := uint64(meta.RootInode)
		x := &interleaving{h: h, rng: rng, seen: seen, copies: copies}
		x.r = fuseproto.Request{NodeID: root, Name: []byte("f")}
		switch rng.IntN(4) {
		case 0:
			x.r.Opcode = fuseproto.OpUnlink
		case 1:
			x.r.Opcode, x.dir = fuseproto.OpRmdir, true
		case 2:
			x.r.Opcode, x.r.NewDir, x.r.NewName = fuseproto.OpRename, root, []byte("g")
		case 3:
			x.r.Opcode, x.r.NewDir, x.r.NewName, x.dir = fuseproto.OpRename, root, []byte("g"), true
		}
		x.o = h.another()
		if x.dir {
			x.o.mkdir(root, "f")
		} else {
			x.o.create(root, "f")
		}
		if rng.IntN(2) == 0 {
			h.lookup(root, "f")
		}
		h.held = true
		x.r.Unique = h.send(x.r)
		var errno int32
		for n := 0; ; n++ {
			var ok bool
			if errno, ok = x.answered(); ok {
				break
			}
			if n > 2000 {
				t.Fatalf("seed %d: no answer: %v", seed, x.log)
			}
			x.step()
		}
		seen[fmt.Sprintf("opcode %d errno %d", x.r.Opcode, errno)]++
		if x.done > 1 || (errno == 0) != (x.done == 1) {
			if bad++; bad <= 3 {
				t.Logf("seed %d: opcode %d answered %d, its work done %d times:\n%q", seed, x.r.Opcode, errno, x.done, x.log)
			}
		}
		h.held = false
		h.countsHold(nil)
		x.done = 0
		if x.after(); x.done > 0 || h.m.forgottenCalls > 0 {
			t.Errorf("seed %d: opcode %d answered %d, then a copy did its work %d times; %d calls taken for late copies:\n%q", seed, x.r.Opcode, errno, x.done, h.m.forgottenCalls, x.log)
		}
	})
	if copies == copiesAll && seen["forgotten"] == 0 && seeds.Default() {
		t.Error("no late copy came after its record was dropped")
	}
	t.Logf("%v", seen)
	if bad > 0 {
		t.Errorf("%d calls answered other than what they did", bad)
	}
}
