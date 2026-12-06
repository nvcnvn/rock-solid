package meta

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// committedDeleted runs the group until the Control of a host in who holds node deleted.
func (r *hostRun) committedDeleted(node uint32, who []uint64) bool {
	for range 200 {
		r.run(StepInterval)
		for _, id := range who {
			if ctl := r.hs[id-1].Control(); ctl != nil && slices.Contains(ctl.Deleted(nil), node) {
				return true
			}
		}
	}
	return false
}

// A dropped voter, follower or leader, tells the voters it knows that its deletion is durable,
// and the group commits it deleted, though a leader the plan drops deletes itself as it hands off.
func TestCtlDeletedVoterIsCommittedDeleted(t *testing.T) {
	for _, dropLeader := range []bool{false, true} {
		r, dropped, plan := ctlSwap(t, dropLeader)
		if !r.committedDeleted(voterNode(uint64(dropped)+1).Node, plan) {
			t.Fatalf("dropLeader %v: the group never committed the dropped voter deleted", dropLeader)
		}
	}
}

// recordOnly has host i durably record node acting on a message.
func (r *hostRun) recordOnly(i int, node uint32) {
	r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
		h := r.hs[i]
		p := h.recs.peer(node)
		p.log, p.heard, p.ver = 7, true, 0
		h.fail(h.writeRecords(ctx), out)
	})
	r.drain()
}

// deleteUnrecorded runs A, B and C, with D on a fourth host, until a leader has a Control; C, a
// follower, durably records node 199 acting on a message, the group commits 199 deleted when
// gone, and the plan swaps D in for C. It runs the group until C is deleted, or for 200 steps, and
// reports whether it was.
func deleteUnrecorded(t *testing.T, deleteOnPlan, waitOnDeleted, gone bool) (*hostRun, bool) {
	r := newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	l := r.controlled()
	c := (l + 1) % 3
	r.hs[c].plant.deleteOnPlan, r.hs[c].plant.waitOnDeleted = deleteOnPlan, waitOnDeleted
	r.recordOnly(c, 199)
	if gone {
		r.hs[l].Control().voterDeleted(199)
		if !r.committedDeleted(199, []uint64{uint64(l) + 1}) {
			t.Fatal("the leader never committed 199 deleted")
		}
	}
	plan := []uint64{uint64(l) + 1, uint64(3-l-c) + 1, 4}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		r.run(StepInterval)
		if r.deleted(c) {
			return r, true
		}
	}
	return r, false
}

// TestCtlRemovedVoterWaitsForItsRecordsElsewhere: C, dropped by the plan, durably recorded a voter
// that no other voter recorded; asking the voters it knows, it finds none holding the record, and is
// not deleted, as the voter's lost log could otherwise start again once C is gone. Once another
// voter records it too, C is deleted.
func TestCtlRemovedVoterWaitsForItsRecordsElsewhere(t *testing.T) {
	r, deleted := deleteUnrecorded(t, false, false, false)
	if deleted {
		t.Fatal("C was deleted holding the only record of a voter")
	}
	r.recordOnly(3, 199)
	for range 200 {
		r.run(StepInterval)
		if r.deleted(2) || r.deleted(1) || r.deleted(0) {
			return
		}
	}
	t.Fatal("C was never deleted once D held its record too")
}

// TestARemovedVoterDeletedOnThePlanAloneTakesTheOnlyRecord is the voters model's
// neg-delete-unrecorded: C, deleted on the plan alone, takes the only record of a voter with it.
func TestARemovedVoterDeletedOnThePlanAloneTakesTheOnlyRecord(t *testing.T) {
	if _, deleted := deleteUnrecorded(t, true, false, false); !deleted {
		t.Fatal("C, deleted on the plan alone, was not deleted")
	}
}

// TestCtlRemovedVoterSkipsRecordsOfDeletedVoters: C's only record is of a voter the group holds
// deleted, which never starts again, and C is deleted (DeletedStayDown in models/voters).
func TestCtlRemovedVoterSkipsRecordsOfDeletedVoters(t *testing.T) {
	if _, deleted := deleteUnrecorded(t, false, false, true); !deleted {
		t.Fatal("C, holding only a record of a deleted voter, was never deleted")
	}
}

// TestARemovedVoterWaitingOnADeletedVotersRecordWaitsForGood is the voters model's
// neg-delete-waits-on-deleted: C waits for another voter to hold its record of a deleted voter,
// which no voter that joined since heard, and is never deleted.
func TestARemovedVoterWaitingOnADeletedVotersRecordWaitsForGood(t *testing.T) {
	if _, deleted := deleteUnrecorded(t, false, true, true); deleted {
		t.Fatal("C, waiting on records of deleted voters too, was deleted")
	}
}

// removedUncounted runs A, B and C, with D on a fourth host that no configuration names, until a
// leader has a Control; the leader durably records node 199, which no configuration names either,
// and D, with no log, asks. It reports whether D started.
func removedUncounted(t *testing.T, removedClears bool) bool {
	r := newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	l := r.controlled()
	for i := range 3 {
		r.hs[i].plant.removedClears = removedClears
	}
	r.recordOnly(l, 199)
	r.lose(3, 61)
	r.ask0(3)
	r.run(4 * AskInterval)
	return r.hs[3] != nil
}

// TestCtlAnswerNamesAVoterNoConfigurationHolds: a voter's answer names every voter it recorded,
// those its applied configuration lacks too, and D waits on one: only a fence ends the hold.
func TestCtlAnswerNamesAVoterNoConfigurationHolds(t *testing.T) {
	if removedUncounted(t, false) {
		t.Fatal("D started though an answer named a voter it never heard from")
	}
}

// TestAnAnswerClearingRemovedVotersStartsAVoterOnTheirLostLogs is the voters model's
// neg-removed-uncounted: answers that leave out the voters their configuration lacks let D start
// without the answer of a voter only a removed configuration held, whose lost log may have voted.
func TestAnAnswerClearingRemovedVotersStartsAVoterOnTheirLostLogs(t *testing.T) {
	if !removedUncounted(t, true) {
		t.Fatal("D, with removed voters cleared, did not start")
	}
}
