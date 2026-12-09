package meta

import (
	"fmt"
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
	r.pass = func(w *hostWork) bool { return w.at < len(r.hs) }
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

// dropFollower runs A, B and C, with D on a fourth host, until a leader has a Control, and returns
// it, a follower and the plan that swaps D in for that follower.
func dropFollower(t *testing.T) (r *hostRun, l, dropped int, plan []uint64) {
	r = newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	l = r.controlled()
	dropped = (l + 1) % 3
	for i := range 3 {
		if i != dropped {
			plan = append(plan, uint64(i)+1)
		}
	}
	return r, l, dropped, append(plan, 4)
}

// TestCtlDeletedVoterIsCommittedDeletedThoughItsNoticeIsLost: every KindDeleted the dropped voter
// sends is lost; its node then restarts it, and the network heals. The group still commits it
// deleted: until it does, every ask a voter it recorded runs waits on its answer for good. Once
// restarted, it sends nothing but its notices and rounds.
func TestCtlDeletedVoterIsCommittedDeletedThoughItsNoticeIsLost(t *testing.T) {
	r, l, dropped, plan := dropFollower(t)
	lost := 0
	r.pass = func(w *hostWork) bool {
		if in := w.a.Msg.Inline(); w.from == dropped && len(in) > kindAt && in[kindAt] == KindDeleted {
			lost++
			return false
		}
		return true
	}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.hs[dropped].del.durable && lost > 1 {
			break
		}
	}
	if !r.hs[dropped].del.durable || r.deleted(dropped) || lost == 0 {
		t.Fatalf("the dropped voter's deletion durable %v, stopped %v, its notices lost %d", r.hs[dropped].del.durable, r.deleted(dropped), lost)
	}
	r.pass = func(w *hostWork) bool {
		if _, kind, _, ok := Peek(&w.a.Msg); w.from == dropped && (!ok || kind != KindDeleted && kind != KindHolds) {
			t.Errorf("the restarted deleted voter sent kind %#x", kind)
		}
		return true
	}
	r.restart(dropped)
	if !r.committedDeleted(voterNode(uint64(dropped)+1).Node, plan) {
		t.Fatal("the group never committed the dropped voter deleted once its notices were lost")
	}
}

// TestADeletedVoterThatReachesNoPeerStops: the dropped voter's deletion is durable and every
// notice it sends is lost; restarted with every peer out of reach, as once each was replaced, it
// hears no answer and stops with ErrDeleted rather than run for good.
func TestADeletedVoterThatReachesNoPeerStops(t *testing.T) {
	r, l, dropped, plan := dropFollower(t)
	r.pass = func(w *hostWork) bool {
		in := w.a.Msg.Inline()
		return w.from != dropped || len(in) <= kindAt || in[kindAt] != KindDeleted
	}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.hs[dropped].del.durable {
			break
		}
	}
	if !r.hs[dropped].del.durable || r.deleted(dropped) {
		t.Fatalf("the dropped voter's deletion durable %v, stopped %v", r.hs[dropped].del.durable, r.deleted(dropped))
	}
	r.pass = func(w *hostWork) bool { return w.from != dropped && w.at != dropped }
	r.restart(dropped)
	for range 2 * deletedUnheard / StepInterval {
		if r.run(StepInterval); r.hs[dropped].Err() != nil {
			break
		}
	}
	if !r.deleted(dropped) {
		t.Fatalf("the deleted voter that reaches no peer stopped with %v", r.hs[dropped].Err())
	}
}

// TestCtlDeletedVoterResendsALostNoticeUntilCommitted: the dropped voter's first KindDeleted
// notices are lost while it runs; once the network heals, with no restart, its resends get it
// committed deleted and it stops.
func TestCtlDeletedVoterResendsALostNoticeUntilCommitted(t *testing.T) {
	r, l, dropped, plan := dropFollower(t)
	lost := 0
	r.pass = func(w *hostWork) bool {
		if in := w.a.Msg.Inline(); w.from == dropped && len(in) > kindAt && in[kindAt] == KindDeleted {
			lost++
			return false
		}
		return true
	}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.hs[dropped].del.durable && lost > 1 {
			break
		}
	}
	if !r.hs[dropped].del.durable || lost < 2 {
		t.Fatalf("the dropped voter's deletion durable %v, its notices lost %d", r.hs[dropped].del.durable, lost)
	}
	r.pass = nil
	if !r.committedDeleted(voterNode(uint64(dropped)+1).Node, plan) {
		t.Fatal("the group never committed the running dropped voter deleted once the network healed")
	}
	for range 50 {
		if r.run(StepInterval); r.deleted(dropped) {
			return
		}
	}
	t.Fatalf("the dropped voter, committed deleted, stopped with %v", r.hs[dropped].Err())
}

// TestCtlTwoRemovedVotersDoNotEachCountTheOtherAsTheirRecordsHolder: of four voters, C and D alone
// recorded node 199, and the plan keeps the leader and one follower and adds a fifth voter. D is cut
// off while the plan runs, so it learns its removal on a notice with the old configuration applied,
// which names C, as C's joint one names D. Each asks a round; each answers the other's while it
// still runs, the running voters' answers are delayed, D's round completes and D is deleted, then C's.
// C must not count D's answer, given before D's deletion, as holding 199: the model's Delete reads
// the running holders at once (RecordedElsewhere's Live(q)), and with both gone no running voter
// recorded 199, whose lost log could start again and vote twice in a term.
func TestCtlTwoRemovedVotersDoNotEachCountTheOtherAsTheirRecordsHolder(t *testing.T) {
	r := newHostGroupWith(t, 5, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3, 4}}
		r.fresh[4], r.leasing, r.failing = true, true, true
	})
	l := r.controlled()
	var others []int
	for i := range 4 {
		if i != l {
			others = append(others, i)
		}
	}
	c, d, e := others[0], others[1], others[2]
	r.recordOnly(c, 199)
	r.recordOnly(d, 199)
	kind := func(w *hostWork) byte {
		if in := w.a.Msg.Inline(); len(in) > kindAt {
			return in[kindAt]
		}
		return 0
	}
	var held []hostWork
	holding := true
	deletes := map[int]int{}
	r.pass = func(w *hostWork) bool {
		switch k := kind(w); {
		case k == KindDelete && (w.at == c || w.at == d):
			if r.down[d] {
				return false
			}
			deletes[w.at]++
			return deletes[w.at] == 1
		case holding && k == KindHoldsAnswer && w.from != c && w.from != d:
			held = append(held, *w)
			w.a.Msg.Buf = core.NoBuf
			return false
		}
		return true
	}
	r.down[d] = true
	m := ctlPlan(uint64(l)+1, uint64(e)+1, 5)
	m.Groups[0].LastID = 5
	if err := r.hs[l].Control().SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.applies(l, sorted([]uint64{uint64(l) + 1, uint64(e) + 1, 5})...) {
			break
		}
	}
	r.down[d] = false
	for range 600 {
		if r.run(StepInterval); r.hs[c].del.round > 0 && r.hs[d].del.round > 0 {
			break
		}
	}
	if r.hs[c].del.round == 0 || r.hs[d].del.round == 0 {
		t.Fatal("C and D never both asked a round")
	}
	holding = false
	release := func(to int) {
		var keep []hostWork
		for _, w := range held {
			if w.at == to {
				r.work = append(r.work, w)
			} else {
				keep = append(keep, w)
			}
		}
		held = keep
		r.drain()
	}
	release(d)
	release(c)
	r.run(StepInterval)
	if r.hs[c].deletion.Deleted && r.hs[d].deletion.Deleted {
		t.Fatal("C and D were both deleted, each counting the other's answer as holding 199, which no running voter recorded")
	}
}

// TestCtlADeletionOnePeerRecordedCommitsUnderTheNextLeader: the dropped voter's notices reach only
// the kept follower K, and none once K recorded one, whose reports from then never reach the
// leader; K restarts, and the leader is cut off
// before the group commits the deletion. The next leader's Control, which staged nothing, commits
// it from K's durable record: a leader's staged deletions live only in its memory.
func TestCtlADeletionOnePeerRecordedCommitsUnderTheNextLeader(t *testing.T) {
	r, l, dropped, plan := dropFollower(t)
	k, node := 3-l-dropped, voterNode(uint64(dropped)+1).Node
	recorded := false
	r.pass = func(w *hostWork) bool {
		in := w.a.Msg.Inline()
		if len(in) <= kindAt {
			return true
		}
		recorded = recorded || slices.Contains(r.hs[k].recs.deletedRecords(nil), node)
		return (w.from != dropped || in[kindAt] != KindDeleted || w.at == k && !recorded) && (w.from != k || in[kindAt] != KindNodeReport || w.at != l || !recorded)
	}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); slices.Contains(r.hs[k].recs.deletedRecords(nil), node) {
			break
		}
	}
	if !slices.Contains(r.hs[k].recs.deletedRecords(nil), node) || r.leader() != l {
		t.Fatalf("K recorded the deletion %v, the leader is host %d, not %d", r.hs[k].recs.deletedRecords(nil), r.leader(), l)
	}
	r.restart(k)
	r.down[l] = true
	for _, h := range r.hs {
		if ctl := h.Control(); ctl != nil && slices.Contains(ctl.Deleted(nil), node) {
			t.Fatal("the deletion committed before the leader was cut off")
		}
	}
	if !r.committedDeleted(node, []uint64{uint64(k) + 1, 4}) {
		t.Fatal("the next leader never committed the deletion only K recorded")
	}
}

// TestARemovedVoterNamesTheRecordsItWaitsOn: C, removed while it holds the only record of node
// 199, reports its round, the voters that answered it and the record no answer holds.
func TestARemovedVoterNamesTheRecordsItWaitsOn(t *testing.T) {
	r, deleted := deleteUnrecorded(t, false, false, false)
	if deleted {
		t.Fatal("C was deleted holding the only record of a voter")
	}
	for i, h := range r.hs {
		var d VoterDeletion
		if err := h.Deletion(&d); err != nil {
			t.Fatal(err)
		}
		if d.Removed {
			if d.Round == 0 || len(d.Answered) == 0 || !slices.Equal(d.Unheld, []uint32{199}) || d.Durable {
				t.Fatalf("C reports %+v", d)
			}
			var got []string
			r.hs[r.controlled()].Control().EachRemovedVoter(func(node uint32, id uint64, heard core.Tick, told bool) {
				got = append(got, fmt.Sprintf("%d/%d told %v heard %v", node, id, told, heard > 0))
			})
			if want := fmt.Sprintf("%d/%d told true heard true", voterNode(uint64(i)+1).Node, i+1); !slices.Equal(got, []string{want}) {
				t.Fatalf("the leader holds removed voters %v, want %s", got, want)
			}
			return
		}
	}
	t.Fatal("no host reports its removal")
}

// TestARemovedVoterWaitsOnItsAppliedFencesToo: a removed voter's applied state holds 103 fenced,
// which it never heard; it waits until an answer holds 103 too, here as fenced, not heard
// (Cleared(r) in RecordedElsewhere in models/voters).
func TestARemovedVoterWaitsOnItsAppliedFencesToo(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 3
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	for _, c := range []struct {
		answers []nodeAnswer
		want    []uint32
	}{
		{nil, []uint32{103}},
		{[]nodeAnswer{{node: 102, voterAnswer: voterAnswer{logged: true}}}, []uint32{103}},
		{[]nodeAnswer{{node: 102, voterAnswer: voterAnswer{logged: true, voterSets: voterSets{fenced: []uint32{103}}}}}, nil},
	} {
		h.del.answers = c.answers
		if got, err := h.unheld(nil); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("answers %+v: unheld %v, %v; want %v", c.answers, got, err, c.want)
		}
	}
}
