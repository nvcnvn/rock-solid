package meta

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// fencedGroup runs the control-plane group of A, B and C with D, which no configuration names yet,
// on a fourth host, until its leader has a Control; then a follower C loses its log after it ran,
// and its ask is refused. It returns the run, the leader and C.
func fencedGroup(t *testing.T, noFence bool) (*hostRun, int, int) {
	r := newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	l := r.controlled()
	r.hs[l].Control().plant.noFence = noFence
	c := (l + 1) % 3
	r.lose(c, 41)
	r.ask0(c)
	if _, err := r.asks[c].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("a voter that ran, on a new log: %v", err)
	}
	return r, l, c
}

// fenceCommits runs the group until its leader's committed state holds node fenced.
func (r *hostRun) fenceCommits(l int, node uint32) bool {
	for range 100 {
		r.run(StepInterval)
		if ctl := r.hs[l].Control(); ctl != nil && slices.Contains(ctl.Fenced(nil), node) {
			return true
		}
	}
	return false
}

// TestCtlFencedVoterIsFencedAndANewVoterStarts: C's log is lost after it ran, and its ask is
// refused; the leader's Control, shown C's ask in its voters' reports, commits a fence of C. D, a
// voter with no log that no configuration names yet, then starts, though C's lost log is still
// recorded, while C, asking again, stays refused.
func TestCtlFencedVoterIsFencedAndANewVoterStarts(t *testing.T) {
	r, l, c := fencedGroup(t, false)
	if !r.fenceCommits(l, voterNode(uint64(c)+1).Node) {
		t.Fatal("the leader never committed a fence of the voter that lost its log")
	}
	r.lose(3, 42)
	r.ask0(3)
	r.run(4 * AskInterval)
	if r.hs[3] == nil {
		t.Fatalf("a voter with no log, after the fence, did not start: waiting on %v", r.asks[3].Waiting(nil))
	}
	r.lose(c, 43)
	r.ask0(c)
	r.run(4 * AskInterval)
	if _, err := r.asks[c].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("the fenced voter, asking again: %v", err)
	}
}

// askAnswered hands an ask of voter 1, among voters 1 to 3, a logged answer of round 1 from each
// of voters 2 and 3, the first's applied state holding sets, and reports the ask's verdict.
func askAnswered(t *testing.T, sets voterSets) (bool, error) {
	ctx := &core.Context{Pool: sim.NewPool(1<<20, 0)}
	a := NewCtlAsk(hostGroup, 1, 51, []uint32{1, 2, 3})
	for _, from := range []uint32{2, 3} {
		ans := voterAnswer{logged: true, round: 1, index: 1, members: []uint32{1, 2, 3}}
		if from == 2 {
			ans.voterSets = sets
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: from}}
		if err := encodeVoterAnswer(ctx.Pool, hostGroup, &ans, &ev.Msg); err != nil {
			t.Fatal(err)
		}
		a.OnEvent(ctx, &ev, &CtlHostOutput{})
	}
	return a.Done()
}

// TestCtlFencedVoterRefusesItself: a voter with no log that no answer names, but that a peer's
// applied state holds fenced, refuses itself for good, as it does one holding it deleted: once every
// voter that recorded it lost its log, nothing else keeps a fenced voter down, and answers count it
// as one with no log. One that neither holds is not refused.
func TestCtlFencedVoterRefusesItself(t *testing.T) {
	for _, c := range []struct {
		sets voterSets
		want error
	}{{voterSets{fenced: []uint32{1}}, ErrVoterFenced}, {voterSets{deleted: []uint32{1}}, ErrDeleted}, {voterSets{fenced: []uint32{4}}, nil}} {
		ok, err := askAnswered(t, c.sets)
		if !errors.Is(err, c.want) || ok && c.want != nil {
			t.Errorf("held %+v: started %v, %v; want %v", c.sets, ok, err, c.want)
		}
	}
}

// FuzzDecodeVoterSets: a voter-sets record decodes only as sorted sets, which encode back to it.
func FuzzDecodeVoterSets(f *testing.F) {
	f.Add(appendVoterSets(nil, &voterSets{fenced: []uint32{3}, deleted: []uint32{4, 5}}))
	f.Add(appendVoterSets(nil, &voterSets{fenced: []uint32{3}, addrs: []voterAddr{{node: 6, addr: "10.0.0.6:7000"}, {node: 7, addr: "[::1]:7000"}}}))
	f.Add(appendVoterSets(nil, &voterSets{deleted: []uint32{4}, removed: []Replica{{ID: 5, Node: 105}, {ID: 8, Node: 108}}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := decodeVoterSets(b)
		if err == nil && !bytes.Equal(appendVoterSets(nil, &s), b) {
			t.Fatalf("%x decodes to %+v, which encodes to %x", b, s, appendVoterSets(nil, &s))
		}
	})
}

// TestAControlThatNeverFencesWedgesEveryLaterStart plants neg-fence-wedge: the leader never
// fences C, whose log was lost after it ran, so D, a voter with no log, waits on C's lost log for
// good.
func TestAControlThatNeverFencesWedgesEveryLaterStart(t *testing.T) {
	r, l, c := fencedGroup(t, true)
	if r.fenceCommits(l, voterNode(uint64(c)+1).Node) {
		t.Fatal("the planted Control committed a fence")
	}
	r.lose(3, 42)
	r.ask0(3)
	r.run(20 * AskInterval)
	if r.hs[3] != nil || !slices.Contains(r.asks[3].Waiting(nil), voterNode(uint64(c)+1).Node) {
		t.Fatal("a voter with no log did not wait on the unfenced lost log")
	}
}

// TestAReportNamesOnlyDurableFences: a voter's report names a peer that asked it with no log after
// it heard that peer only once the record is durable. A crash forgets a record still in memory, the
// peer, which the restarted voter's records never heard, may then start, and a fence committed
// from the report would leave it running with a log while fenced, its records ignored by every ask.
func TestAReportNamesOnlyDurableFences(t *testing.T) {
	r := records{durable: 5, peers: []peerLog{{node: 2, heard: true, ver: 6}, {node: 3, heard: true}, {node: 4, heard: true, ver: 5}}}
	if got := r.fencedRecords(nil); !slices.Equal(got, []uint32{4}) {
		t.Fatalf("the report names fences %v; want only the durable one, [4]", got)
	}
}
