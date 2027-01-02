package meta

import (
	"errors"
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// onEvent hands host i the event, or its ask while it has no log, which makes the host once it
// may start.
func (r *hostRun) onEvent(i int, ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if i >= len(r.asks) || r.asks[i] == nil {
		r.hs[i].OnEvent(ctx, ev, out)
		return
	}
	a := r.asks[i]
	a.OnEvent(ctx, ev, out)
	if ok, _ := a.Done(); ok {
		h, err := a.Format(ctx, r.config(i), r.lc, r.geo, out)
		if err != nil {
			r.t.Fatal(err)
		}
		r.hs[i], r.asks[i], r.h = h, nil, r.hs[0]
	}
}

// lose loses host i's log, as a wiped disk or a missing file does: it stops, and a fresh disk asks
// its peers under the new log ID log before it makes a log; ask0 starts the ask.
func (r *hostRun) lose(i int, log uint64) {
	r.work = slices.DeleteFunc(r.work, func(w hostWork) bool { return w.at == i || w.from == i })
	if r.hs[i] != nil {
		r.hs[i].Close()
		r.hs[i] = nil
	}
	r.disks[i] = sim.NewDisk(r.geo.DiskBlocks())
	for len(r.asks) < len(r.hs) {
		r.asks = append(r.asks, nil)
	}
	var voters []uint32
	for k := range r.hs {
		voters = append(voters, voterNode(uint64(k)+1).Node)
	}
	r.asks[i] = NewCtlAsk(hostGroup, voterNode(uint64(i)+1).Node, log, voters)
}

// ask0 fires host i's ask timer and runs what follows, and the next round an interval later.
func (r *hostRun) ask0(i int) {
	r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
		r.onEvent(i, ctx, &core.Event{Kind: core.EvTimer, Timer: AskTimer}, out)
	})
	r.drain()
	r.run(AskInterval)
}

// leading runs the group until a host leads, and returns it, or -1.
func (r *hostRun) leading() int {
	for range 500 {
		r.run(raftshard.TickInterval)
		for i, h := range r.hs {
			if h != nil && h.Err() == nil && h.Shard() != nil && h.Shard().Raft().Leader() == uint64(i)+1 {
				return i
			}
		}
	}
	return -1
}

// TestCtlNewClusterVotersAllStart: three voters with no log, as a new cluster's, answer each
// other, and each starts once two rounds in a row agree on which hold none; all start, and elect a
// leader.
func TestCtlNewClusterVotersAllStart(t *testing.T) {
	r := newHostGroup(t, 3)
	for i := range 3 {
		r.lose(i, uint64(i)+11)
	}
	for i := range 3 {
		r.ask0(i)
	}
	r.run(3 * AskInterval)
	if slices.Contains(r.hs, nil) {
		t.Fatalf("a new cluster's voters did not all start: %v", r.hs)
	}
	if l := r.leading(); l < 0 {
		t.Fatal("a new cluster's voters elected no leader")
	}
	for i, h := range r.hs {
		if got := h.Log().Superblock().LogID; got != uint64(i)+11 {
			t.Fatalf("voter %d started on log %d, not the one it asked under", i, got)
		}
	}
}

// TestCtlVoterOnANewLogAfterItVotedRefuses is #93: a voter that voted, whose log is then lost,
// asks under a new log; its peers heard it, and replay their records once restarted, so it refuses
// to start, and keeps refusing on a later ask.
func TestCtlVoterOnANewLogAfterItVotedRefuses(t *testing.T) {
	r := newHostGroup(t, 3)
	l := r.leading()
	if a := r.txnAt(l, 1, "v"); a == nil || a.Err != nil {
		t.Fatalf("the leader answered %+v", a)
	}
	v := (l + 1) % 3
	r.restart(l)
	r.restart((l + 2) % 3)
	for log := range uint64(2) {
		r.lose(v, 21+log)
		r.ask0(v)
		if r.hs[v] != nil {
			t.Fatalf("a voter that voted started on new log %d", 21+log)
		}
		if _, err := r.asks[v].Done(); !errors.Is(err, ErrVoterFenced) {
			t.Fatalf("ask %d of a voter that voted, on a new log: %v", log, err)
		}
	}
}

// TestCtlVoterThatNeverRanStartsOnANewLog: a voter its peers never heard from starts on a new
// log while they lead, and catches up; once another voter is fenced, a voter with no log starts
// no more.
func TestCtlVoterThatNeverRanStartsOnANewLog(t *testing.T) {
	r := newHostGroup(t, 4)
	r.down[3] = true
	l := r.leading()
	if a := r.txnAt(l, 1, "v"); a == nil || a.Err != nil {
		t.Fatalf("the leader answered %+v", a)
	}
	r.lose(3, 31)
	r.down[3] = false
	r.ask0(3)
	if r.hs[3] == nil {
		t.Fatalf("a voter that never ran did not start: waiting on %v", r.asks[3].Waiting(nil))
	}
	r.run(200 * raftshard.TickInterval)
	got, _ := r.hs[3].Shard().Applied()
	if want, _ := r.hs[l].Shard().Applied(); got != want {
		t.Fatalf("the new voter applied to %d, the leader %d", got, want)
	}
	f := (l + 1) % 3
	r.lose(f, 32)
	r.ask0(f)
	if _, err := r.asks[f].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("a voter that ran, on a new log: %v", err)
	}
	r.lose(3, 33)
	r.ask0(3)
	r.run(10 * AskInterval)
	if r.hs[3] != nil {
		t.Fatal("a voter with no log started while another is fenced")
	}
}

// TestCtlVoterRecordedOnlyByALostLogStaysDown: of five voters, X's messages reached only L; both
// lose their logs and ask together. No peer holding a log heard X, but one heard L, which answers
// with no log, so X waits: L's lost records may have held X's vote. Fenced, L still answers asks
// with no log, so X names it rather than counting it silent.
func TestCtlVoterRecordedOnlyByALostLogStaysDown(t *testing.T) {
	r := newHostGroup(t, 5)
	x, lost := 4, 3
	r.pass = func(w *hostWork) bool { return w.from != x && w.at != x || w.from == x && w.at == lost }
	r.leading()
	r.run(40 * raftshard.TickInterval)
	if !slices.ContainsFunc(r.hs[lost].recs.peers, func(p peerLog) bool { return p.node == voterNode(uint64(x)+1).Node && p.heard }) {
		t.Fatal("L never heard X")
	}
	r.pass = nil
	r.lose(x, 41)
	r.lose(lost, 42)
	r.ask0(x)
	r.ask0(lost)
	r.run(10 * AskInterval)
	if r.hs[x] != nil || r.hs[lost] != nil {
		t.Fatalf("X or L started: %v", r.hs)
	}
	if _, err := r.asks[lost].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("L, which ran, on a new log: %v", err)
	}
	if ok, err := r.asks[x].Done(); ok || err != nil || r.hs[x] != nil {
		t.Fatalf("X started or gave up (%v, %v); it should wait", ok, err)
	}
	if w := r.asks[x].Waiting(nil); !slices.Equal(w, []uint32{voterNode(uint64(lost) + 1).Node}) {
		t.Fatalf("X waits on %v, not L", w)
	}
	if s, n := r.asks[x].Silent(nil), r.asks[x].Named(nil); len(s) != 0 || len(n) != 1 {
		t.Fatalf("X counts L silent (%v) or not named (%v): a fenced voter answers with no log", s, n)
	}
}

// TestCtlVoterOnANewLogWaitsForEveryPeer: a voter that never ran waits while a peer does not
// answer, and starts once it does.
func TestCtlVoterOnANewLogWaitsForEveryPeer(t *testing.T) {
	r := newHostGroup(t, 4)
	r.down[3] = true
	l := r.leading()
	silent := (l + 1) % 3
	r.lose(3, 51)
	r.down[3], r.down[silent] = false, true
	r.ask0(3)
	r.run(10 * AskInterval)
	if r.hs[3] != nil {
		t.Fatal("a voter on a new log started without a peer's answer")
	}
	if w := r.asks[3].Waiting(nil); !slices.Equal(w, []uint32{voterNode(uint64(silent) + 1).Node}) {
		t.Fatalf("it waits on %v", w)
	}
	r.down[silent] = false
	r.run(2 * AskInterval)
	if r.hs[3] == nil {
		t.Fatal("it did not start once every peer answered")
	}
}

// TestCtlVoterDropsAMessageOfAnotherLog: a frame from a voter under a log other than the one its
// peer recorded, as a lost log's late one, is dropped and counted; under the recorded one the
// same frame is taken.
func TestCtlVoterDropsAMessageOfAnotherLog(t *testing.T) {
	r := newHostGroup(t, 3)
	l := r.leading()
	from := (l + 1) % 3
	term := r.hs[l].Shard().Raft().Term()
	m := groupMsg(t, 99, raftpb.Message{Type: raftpb.MsgHeartbeat, From: uint64(from) + 1, To: uint64(l) + 1, Term: term + 5})
	r.recvAt(l, voterNode(uint64(from)+1), m)
	if got := r.hs[l].Shard().Raft().Term(); got != term || r.hs[l].recs.Foreign != 1 {
		t.Fatalf("a frame of another log moved the term to %d, counted %d", got, r.hs[l].recs.Foreign)
	}
	m = groupMsg(t, uint64(from)+1, raftpb.Message{Type: raftpb.MsgHeartbeat, From: uint64(from) + 1, To: uint64(l) + 1, Term: term + 5})
	r.recvAt(l, voterNode(uint64(from)+1), m)
	if got := r.hs[l].Shard().Raft().Term(); got != term+5 {
		t.Fatalf("a frame of the recorded log left the term at %d", got)
	}
}

// TestCtlVoterRecordsNoFrameUntagged: a frame from a voter it holds no record of, carrying the
// group's ID where the sender's log ID would be, as a voter on a binary that tags no frames sends,
// is dropped and counted, not recorded as that voter's log.
func TestCtlVoterRecordsNoFrameUntagged(t *testing.T) {
	r := newHostGroup(t, 4)
	r.down[3] = true
	l := r.leading()
	term := r.hs[l].Shard().Raft().Term()
	m := groupMsg(t, hostGroup, raftpb.Message{Type: raftpb.MsgHeartbeat, From: 4, To: uint64(l) + 1, Term: term + 5})
	r.recvAt(l, voterNode(4), m)
	recorded := slices.ContainsFunc(r.hs[l].recs.peers, func(p peerLog) bool { return p.node == voterNode(4).Node && p.heard })
	if recorded || r.hs[l].recs.Foreign != 1 {
		t.Fatalf("an untagged frame was recorded (%v), counted %d", recorded, r.hs[l].recs.Foreign)
	}
}

// A replica that stops leading drops its Control: a heartbeat of a later term deposes the lone
// voter, and a fetch then gets the leader it knows instead of an answer.
func TestADeposedLeaderDropsItsControl(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	// A voter's first frame under a log only records it.
	for range 2 {
		r.recv(core.NodeID{Node: 7}, groupMsg(t, 77, raftpb.Message{Type: raftpb.MsgHeartbeat, From: 2, To: 1, Term: r.h.shard.Raft().Term() + 1}))
	}
	if r.h.Control() != nil {
		t.Fatal("a deposed leader kept its Control")
	}
	r.sent = r.sent[:0]
	var m core.Msg
	if err := EncodeSessionFetch(r.pool, hostGroup, 1, &m); err != nil {
		t.Fatal(err)
	}
	r.recv(hostNode, m)
	if len(r.sent) != 1 || r.sent[0].Peer != hostNode {
		t.Fatalf("a fetch at a deposed leader answered %+v", r.sent)
	}
	if _, _, _, err := DecodeLeader(r.pool, &r.sent[0].Msg); err != nil {
		t.Fatalf("a fetch at a deposed leader got no leader: %v", err)
	}
}

// TestAVoterThatSkipsTheAskAfterItVotedElectsTwoLeaders plants neg-lost-log-rejoins: a leads a
// term on a and b, loses its log and starts at once on a new one, as -format did; c, which slept
// through that term, then wins the same term on its own vote and a's.
func TestAVoterThatSkipsTheAskAfterItVotedElectsTwoLeaders(t *testing.T) {
	r := newHostGroup(t, 3)
	r.down[2] = true
	a := r.leading()
	term := r.hs[a].Shard().Raft().Term()
	r.lose(a, 61)
	r.asks[a].plant.lostLogRejoins = true
	r.ask0(a)
	if r.hs[a] == nil {
		t.Fatal("the planted voter did not start")
	}
	r.paused[a], r.down[1-a], r.down[2] = true, true, false
	for range 500 {
		r.run(raftshard.TickInterval)
		if raft := r.hs[2].Shard().Raft(); raft.Leader() == 3 {
			if raft.Term() != term {
				t.Fatalf("c won term %d, not a's term %d", raft.Term(), term)
			}
			return
		}
	}
	t.Fatal("c never led")
}

// TestCtlVoterRecordsOutliveTheLogsCompaction: a voter's records of its peers are written again
// as its log compacts, so its replay floor moves past them, and a voter it heard is refused after
// it restarts.
func TestCtlVoterRecordsOutliveTheLogsCompaction(t *testing.T) {
	lc := ctlLogConfig()
	lc.MaxReplayBytes = 64 << 10
	r := newHostGroupOnDisks(t, 3, lc, smallDisk, 0, nil)
	l := r.leading()
	cut := r.hs[l].disk.Log.DurableLSN()
	val := make([]byte, 1000)
	for k := uint64(1); r.hs[l].disk.Log.ReplayFloor() <= cut; k++ {
		if k == 2000 {
			t.Fatalf("the replay floor stayed at %d, behind the records at %d", r.hs[l].disk.Log.ReplayFloor(), cut)
		}
		r.ask(l, k, &Txn{Ops: []Op{Put(attr(1, 2, k), val)}})
	}
	v := (l + 1) % 3
	r.restart(l)
	if !slices.ContainsFunc(r.hs[l].recs.peers, func(p peerLog) bool { return p.node == voterNode(uint64(v)+1).Node && p.heard }) {
		t.Fatalf("the restarted leader's records lost voter %d: %+v", v, r.hs[l].recs.peers)
	}
	r.lose(v, 71)
	r.ask0(v)
	if _, err := r.asks[v].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("a voter heard before the compaction, on a new log: %v", err)
	}
}

// TestCtlVoterStartsNotOnAnAnswerTakenBeforeAPeerHeardANoLogVoter: of five voters, X and L talk
// only to each other while M, D and E lead. X loses its log and asks; M answers, having heard
// neither. Only then does M hear L, and L loses its log and answers X with none, while X's later
// asks to M are lost. X must not start on M's answer from before M heard L: it waits for a round
// whose logged answers all came after L's answer with none (ci-ask-rounds-5).
func TestCtlVoterStartsNotOnAnAnswerTakenBeforeAPeerHeardANoLogVoter(t *testing.T) {
	if answerBeforeANoLogVoter(t, false) {
		t.Fatal("X started while M, holding a log, recorded L, which holds none: M's answer predates its record of L")
	}
}

// TestAVoterOnItsNewestAnswersStartsOnOneTakenBeforeAPeerHeardANoLogVoter is neg-ask-newest's
// plant: a voter that keeps each voter's newest answer starts on M's answer from before it heard L.
func TestAVoterOnItsNewestAnswersStartsOnOneTakenBeforeAPeerHeardANoLogVoter(t *testing.T) {
	if !answerBeforeANoLogVoter(t, true) {
		t.Fatal("a voter keeping its newest answers did not start on M's stale answer")
	}
}

// answerBeforeANoLogVoter runs the five voters of the B1 case, X keeping its newest answers if
// newest, and reports whether X started while M, holding a log, recorded L, which holds none.
func answerBeforeANoLogVoter(t *testing.T, newest bool) bool {
	r := newHostGroup(t, 5)
	m, x, l := 0, 4, 3
	var links [5][5]bool
	link := func(a, b int, on bool) { links[a][b], links[b][a] = on, on }
	for a := range 5 {
		for b := range 5 {
			links[a][b] = a < l == (b < l)
		}
	}
	r.pass = func(w *hostWork) bool { return links[w.from][w.at] }
	if r.leading() < 0 {
		t.Fatal("M, D and E elected no leader")
	}
	r.run(40 * raftshard.TickInterval)
	r.lose(x, 81)
	r.asks[x].plant.newestAnswers = newest
	link(x, l, false)
	for i := range l {
		link(x, i, true)
	}
	r.ask0(x)
	if w := r.asks[x].Waiting(nil); !slices.Equal(w, []uint32{voterNode(uint64(l) + 1).Node}) {
		t.Fatalf("X waits on %v, not on L alone", w)
	}
	link(x, m, false)
	link(l, m, true)
	r.run(100 * raftshard.TickInterval)
	heardL := func() bool {
		return slices.ContainsFunc(r.hs[m].recs.peers, func(p peerLog) bool {
			return p.node == voterNode(uint64(l)+1).Node && p.heard && p.durableIn(&r.hs[m].recs)
		})
	}
	if !heardL() {
		t.Fatal("M never heard L")
	}
	r.lose(l, 82)
	link(l, m, false)
	link(x, l, true)
	r.ask0(l)
	r.run(3 * AskInterval)
	return r.hs[x] != nil && heardL() && r.hs[l] == nil
}
