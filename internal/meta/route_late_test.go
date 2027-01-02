package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A Read is in flight to node 0, leader of term 3, when the new owner of term 4 on node 1 asks
// the mount to re-register. The router takes node 1 as leader and sends the Read to it at once.
// Node 0, stopped rather than dead, resumes and answers the old copy NotLeader naming no leader in
// term 3. That older answer must not forget the leader of term 4: the next Read goes to node 1.
func TestALateNotLeaderFromAnOlderTermKeepsTheNewLeadersRoute(t *testing.T) {
	m := oneShard(0)
	r, err := NewRouter(&m, 1)
	if err != nil {
		t.Fatal(err)
	}
	var out RouterOutput
	ctx := core.Context{Now: 1}
	rd := Read{Start: attr(1, 2, 1), Limit: 1, Reg: RegReclaimed, Session: 7, Mount: 1, Term: 3}
	r.Led(&ctx, dataGroup, 3, 0, &out)
	if err := r.Read(&ctx, &rd, 1, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	r.Led(&ctx, dataGroup, 4, 1, &out)
	if len(out.Sends) != 1 || out.Sends[0].Node != 1 {
		t.Fatalf("after the new leader's ask the router sent %+v, want the Read on node 1", out.Sends)
	}
	out.Reset()
	out.Reset()
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 1, Err: NotLeader{Group: dataGroup, Term: 3}}, &out)
	out.Reset()
	next := Read{Start: attr(1, 2, 1), Limit: 1}
	if err := r.Read(&ctx, &next, 2, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Sends) != 1 || out.Sends[0].Node != 1 {
		t.Fatalf("after node 0's late NotLeader of term 3 the router sent a new Read %+v, want node 1, named by term 4's ask", out.Sends)
	}
}

// A Read is in flight to an old owner, which was too full to hold it and answers ErrBehind late.
// Meanwhile a new owner's ask has sent the Read there again and it answers. That answer must settle
// the Read; a late refusal of the old copy must not park the flight and drop the new answer.
func TestALateBehindFromAnOlderLeaderDoesNotDropTheNewLeadersReadAnswer(t *testing.T) {
	m := oneShard(0)
	r, err := NewRouter(&m, 1)
	if err != nil {
		t.Fatal(err)
	}
	var out RouterOutput
	ctx := core.Context{Now: 1}
	rd := Read{Start: attr(1, 2, 1), Limit: 1}
	r.Led(&ctx, dataGroup, 3, 1, &out)
	if err := r.Read(&ctx, &rd, 1, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	r.Led(&ctx, dataGroup, 4, 2, &out)
	if len(out.Sends) != 1 || out.Sends[0].Node != 2 {
		t.Fatalf("the new owner's ask sent the Read %+v", out.Sends)
	}
	out.Reset()
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 1, Err: ErrBehind}, &out)
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 1, Err: NotLeader{Group: dataGroup, Term: 3}}, &out)
	if len(out.Sends)+len(out.Reads) != 0 {
		t.Fatalf("a refusal of a held Read sent %+v and settled %+v", out.Sends, out.Reads)
	}
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 1}, &out)
	if len(out.Reads) != 1 || out.Reads[0].Token != 1 || out.Reads[0].Err != nil {
		t.Fatalf("the new owner's answer settled the Read as %+v", out.Reads)
	}
}

// The node the router takes for the leader answers that it hosts no replica, which names no term, or a Txn that
// it does not lead: the router forgets it and holds what it sent, rather than wait for another copy's answer.
func TestARefusalOfTheCachedLeaderItselfIsHeard(t *testing.T) {
	for _, tc := range []struct {
		name string
		term uint64
		read bool
	}{{"a read at a node with no replica", 0, true}, {"a txn in an older term", 3, false}} {
		m := oneShard(0)
		r, err := NewRouter(&m, 1)
		if err != nil {
			t.Fatal(err)
		}
		var out RouterOutput
		ctx := core.Context{Now: 1}
		r.Led(&ctx, dataGroup, 4, 1, &out)
		nl := NotLeader{Group: dataGroup, Term: tc.term}
		if tc.read {
			if err := r.Read(&ctx, &Read{Start: attr(1, 2, 1), Limit: 1}, 1, &out); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			r.ReadAnswer(&ctx, &ReadAnswer{Token: 1, Err: nl}, &out)
		} else {
			if err := r.Txn(&ctx, &Txn{Ops: []Op{Put(attr(1, 2, 1), nil)}}, 1, &out); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			r.Answer(&ctx, &Answer{Token: 1, Err: nl}, &out)
		}
		if len(out.Actions) != 1 || out.Actions[0].Kind != core.ActSetTimer {
			t.Errorf("%s: %+v, want it held for the election timer", tc.name, out)
		}
	}
}

// Two Reads of one shard go out on guesses, one to node 0 and one to node 1. Node 0 refuses the
// first in term 3 and then wins term 4; node 1, which knows that, refuses the second naming node 0
// in term 4, and its answer arrives first. Node 0's refusal is the answer to the only copy of the
// first Read there is: the router must send the Read again or hold it for the timer, never wait
// for an answer nobody owes.
func TestAnOlderRefusalOfAReadsOnlyCopyDoesNotStrandIt(t *testing.T) {
	m := oneShard(0)
	r, err := NewRouter(&m, 1)
	if err != nil {
		t.Fatal(err)
	}
	var out RouterOutput
	ctx := core.Context{Now: 1}
	a, b := Read{Start: attr(1, 2, 1), Limit: 1}, Read{Start: attr(1, 2, 1), Limit: 1}
	if err := r.Read(&ctx, &a, 1, &out); err != nil {
		t.Fatal(err)
	}
	if err := r.Read(&ctx, &b, 2, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Sends) != 2 || out.Sends[0].Node == out.Sends[1].Node {
		t.Fatalf("guesses: %+v", out.Sends)
	}
	first := out.Sends[0].Node
	out.Reset()
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 2, Err: NotLeader{Group: dataGroup, Leader: 1, Node: first, Term: 4}}, &out)
	out.Reset()
	r.ReadAnswer(&ctx, &ReadAnswer{Token: 1, Err: NotLeader{Group: dataGroup, Term: 3}}, &out)
	sent := len(out.Sends)
	ctx.Now += electionWait
	r.OnEvent(&ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, &out)
	for _, s := range out.Sends {
		if s.Token == 1 {
			return
		}
	}
	t.Fatalf("the Read is in flight to nobody: %d sends at once, %+v after the election wait", sent, out.Sends)
}
