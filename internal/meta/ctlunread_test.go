package meta

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"go.etcd.io/raft/v3/raftpb"
)

// failoverBudget is the longest a control plane may go without a leader at work, ops.Failover.
const failoverBudget = core.Tick(7_500_000)

// readsNoClass reads the record as a build from before a disk's entry held its class would: an entry
// that holds one is malformed to it.
func readsNoClass(st *State, term uint64) (*Control, error) {
	c, err := NewControl(st, term)
	if err != nil {
		return nil, err
	}
	for _, d := range c.disks {
		if d.Class != "" {
			return nil, ErrMalformed
		}
	}
	return c, nil
}

// unreadRun is a group of three voters, a leader among them running a Control.
func unreadRun(t *testing.T) (*hostRun, int) {
	t.Helper()
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing, r.failing = true, true })
	return r, r.working(failoverBudget)
}

// working runs the group until a voter that leads runs a Control, for at most d, and returns it.
func (r *hostRun) working(d core.Tick) int {
	r.t.Helper()
	for end := r.now + d; r.now < end; {
		r.run(raftshard.TickInterval)
		for i, h := range r.hs {
			if !r.down[i] && h.Control() != nil && h.Shard().Raft().Leader() == uint64(i)+1 {
				return i
			}
		}
	}
	for i, h := range r.hs {
		r.t.Logf("voter %d: down %v, leader %d, term %d, Control %v, %v", i+1, r.down[i], h.Shard().Raft().Leader(), h.Shard().Raft().Term(), h.Control() != nil, h.Err())
	}
	r.t.Fatalf("no voter leads with a Control after %d us", d)
	return -1
}

// opens has voter i, leading, take a storage node's report of a disk with a class and commit it.
func (r *hostRun) opens(i int, node uint32) {
	r.t.Helper()
	nr := NodeReport{Node: node, Opened: []OpenedDisk{{Device: uint64(node), Log: uint64(node), Blocks: 1 << 20, Class: "ssd"}}}
	for range 20 {
		var m core.Msg
		if err := EncodeNodeReport(r.pool, hostGroup, &nr, &m); err != nil {
			r.t.Fatal(err)
		}
		r.recvAt(i, core.NodeID{Node: node, Loop: 1}, m)
		r.dropDisks()
		r.run(StepInterval)
		for _, d := range r.hs[i].Control().disks {
			if d.Node == node {
				return
			}
		}
	}
	r.t.Fatalf("voter %d never committed node %d's disk", i+1, node)
}

func (r *hostRun) term() uint64 {
	var top uint64
	for _, h := range r.hs {
		top = max(top, h.Shard().Raft().Term())
	}
	return top
}

// Of two builds' voters, the newer writes a record the older cannot read and then dies, its last
// commit on the older one alone, so only the older can win the election: within a failover's budget
// the other newer voter leads with a Control over that commit, and commits with the older one, the
// only other voter up, still voting and storing.
func TestAnOlderVoterThatWinsHandsTheLeadToOneThatReadsTheRecord(t *testing.T) {
	r, l := unreadRun(t)
	older, newer := (l+1)%3, (l+2)%3
	r.hs[older].read = readsNoClass
	r.opens(l, 7)
	r.pass = func(w *hostWork) bool { return w.at != newer }
	r.opens(l, 9)
	r.down[l], r.pass = true, nil
	if got := r.working(failoverBudget); got != newer || !r.hs[older].unread {
		t.Fatalf("voter %d leads with a Control, not voter %d, the one that reads the record; the older one led: %v", got+1, newer+1, r.hs[older].unread)
	}
	if n := len(r.hs[newer].Control().disks); n != 2 {
		t.Fatalf("the new leader's record holds %d disks of 2", n)
	}
	r.opens(newer, 8)
	if r.hs[older].Err() != nil || r.hs[older].Shard().State().Applied() != r.hs[newer].Shard().State().Applied() {
		t.Fatalf("the older voter stopped following: %v", r.hs[older].Err())
	}
}

// A record no voter can read ends in one voter leading and no more elections, each voter saying so
// once, and the first voter restarted on a build that reads it takes the lead.
func TestARecordNoVoterReadsEndsTheElections(t *testing.T) {
	r, l := unreadRun(t)
	r.opens(l, 7)
	for i := range r.hs {
		r.hs[i].read = readsNoClass
	}
	r.down[l] = true
	r.run(failoverBudget)
	errs := len(r.out.Errs)
	r.down[l] = false
	r.run(failoverBudget)
	errs += len(r.out.Errs)
	term := r.term()
	for range 120 {
		r.run(1_000_000)
		errs += len(r.out.Errs)
	}
	if got := r.term(); got != term || errs == 0 || errs > 3 {
		t.Fatalf("over two minutes the term went from %d to %d, and the voters logged %d errors, want at most one each", term, got, errs)
	}
	lead := r.leader()
	fixed := (lead + 1) % 3
	r.restart(fixed)
	if got := r.working(failoverBudget); got != fixed {
		t.Fatalf("voter %d leads with a Control, not voter %d, the only one that reads the record", got+1, fixed+1)
	}
}

// A leader whose commit fails its check because the record changed, and that then cannot read what it
// changed to, drops its Control at once and, as no voter can read it, one voter leads on; a
// leader runs a Control again once the record is one it reads.
func TestALeaderThatCannotReadTheRecordAgainDropsItsControl(t *testing.T) {
	r, l := unreadRun(t)
	e := DiskEntry{Class: "ssd"}
	e.ID, e.Log, e.Device, e.Node, e.Up = 1, 5, 5, 5, true
	put := func(v []byte, version uint64) {
		r.ask(l, 1, &Txn{Ops: []Op{Put(diskKey(1), v), Put(ctlKey(CtlMembership, nil), bigEndian.AppendUint64(nil, version))}})
	}
	put(append(appendDisk(nil, &e), 1), 1)
	nr := NodeReport{Node: 6, Opened: []OpenedDisk{{Device: 6, Log: 6, Blocks: 1 << 20}}}
	var m core.Msg
	if err := EncodeNodeReport(r.pool, hostGroup, &nr, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, core.NodeID{Node: 6, Loop: 1}, m)
	r.run(failoverBudget)
	for i, h := range r.hs {
		if h.Control() != nil {
			t.Fatalf("voter %d runs a Control over a record it cannot read", i+1)
		}
	}
	term := r.term()
	r.run(failoverBudget)
	if got := r.term(); got != term {
		t.Fatalf("the term went from %d to %d with no voter able to read the record", term, got)
	}
	l = r.leader()
	put(appendDisk(nil, &e), 2)
	r.opens(r.working(failoverBudget), 6)
}

// A leader in maintenance, the only voter that reads the record, keeps the lead rather than trade it
// back and forth with voters that cannot.
func TestALeaderInMaintenanceKeepsTheLeadFromVotersThatCannotRead(t *testing.T) {
	r, l := unreadRun(t)
	for i := range r.hs {
		if i != l {
			r.hs[i].read = readsNoClass
		}
	}
	r.opens(l, 7)
	maintain := func() {
		if c := r.hs[l].Control(); c != nil && len(c.disks) == 1 {
			c.disks = append(c.disks, DiskEntry{Maint: true})
			c.disks[1].ID, c.disks[1].Node = 1<<30, voterNode(uint64(l)+1).Node
		}
	}
	for range 10 {
		maintain()
		r.run(1_000_000)
	}
	term := r.term()
	for range 30 {
		maintain()
		r.run(1_000_000)
	}
	if got := r.working(raftshard.TickInterval); got != l || r.term() != term {
		t.Fatalf("voter %d leads in term %d, want voter %d, the only one that reads the record, still in term %d", got+1, r.term(), l+1, term)
	}
}

// Every mix of three or five voters that can and cannot read the record, with each one down or none: a reader up leads with a Control within a failover's budget of the
// leader's death, and it stays; with no reader up the terms stop.
func TestEveryMixOfVotersThatReadTheRecordHasALeaderAtWork(t *testing.T) {
	for _, n := range []int{3, 5} {
		for mask := range 1 << n { // bit set: cannot read
			for down := -1; down < n; down++ {
				t.Run(fmt.Sprintf("%d/%05b/down%d", n, mask, down), func(t *testing.T) {
					t.Parallel()
					r := newHostGroupWith(t, n, ctlLogConfig(), func(r *hostRun) { r.leasing, r.failing = true, true })
					l := r.working(failoverBudget)
					r.opens(l, 7)
					r.run(200_000)
					readerUp := false
					for i := range r.hs {
						if mask>>i&1 == 1 {
							r.hs[i].read = readsNoClass
						} else if i != down {
							readerUp = true
						}
					}
					// The leader drops out for a moment, so someone is elected afresh.
					r.down[l] = true
					if down >= 0 {
						r.down[down] = true
					}
					if down >= 0 && down != l && n == 3 {
						r.run(1_000_000) // no majority
						r.down[l] = false
					} else {
						r.run(3_000_000)
						r.down[l] = l == down
					}
					if !readerUp {
						r.run(2 * failoverBudget)
						term := r.term()
						r.run(60_000_000)
						if r.term() != term {
							t.Fatalf("no reader up: terms %d -> %d", term, r.term())
						}
						return
					}
					start := r.now
					got := r.working(4 * failoverBudget)
					took := r.now - start
					if took > failoverBudget {
						t.Errorf("a reader led only after %d us", took)
					}
					term := r.term()
					r.run(20_000_000)
					if r.hs[got].Control() == nil || r.term() != term {
						t.Errorf("the reader %d did not stay: term %d -> %d", got+1, term, r.term())
					}
				})
			}
		}
	}
}

// A follower that could not read the record, once it can read what is committed next, says so without
// a restart, no voter still counts it as unable, and it leads with a Control when only it can win.
func TestAVoterThatReadsTheRecordAgainTakesPartWithoutARestart(t *testing.T) {
	r, l := unreadRun(t)
	old, third := (l+1)%3, (l+2)%3
	r.hs[old].read = readsNoClass
	r.opens(l, 7)
	// Only old can win: third lacks the last commit.
	r.pass = func(w *hostWork) bool { return w.at != third }
	r.opens(l, 9)
	r.down[l], r.pass = true, nil
	if got := r.working(failoverBudget); got != third || !r.hs[old].unread {
		t.Fatalf("voter %d leads, old unread %v", got+1, r.hs[old].unread)
	}
	r.down[l] = false
	r.run(3_000_000)
	for _, i := range []int{l, third} {
		if len(r.hs[i].unreads) != 1 {
			t.Fatalf("voter %d counts %v as unable", i+1, r.hs[i].unreads)
		}
	}
	r.hs[old].read = NewControl
	r.opens(third, 11)
	r.run(3_000_000)
	for i, h := range r.hs {
		if h.unread || len(h.unreads) != 0 {
			t.Fatalf("voter %d: unread %v, counts %v as unable", i+1, h.unread, h.unreads)
		}
	}
	r.pass = func(w *hostWork) bool { return w.at != l }
	r.opens(third, 12)
	r.down[third], r.pass = true, nil
	if got := r.working(failoverBudget); got != old {
		t.Fatalf("voter %d leads, want %d", got+1, old+1)
	}
	r.run(5_000_000)
	if r.hs[old].Control() == nil {
		t.Fatal("it gave the lead away")
	}
}

// A voter that could not read the record, as no other can, and reads it once it leads keeps the Control
// it started: it does not read the record once more, which would start another.
func TestAVoterThatReadsTheRecordAgainAsItLeadsKeepsItsControl(t *testing.T) {
	r, l := unreadRun(t)
	for _, h := range r.hs {
		h.read = readsNoClass
	}
	r.opens(l, 7)
	r.down[l] = true
	r.run(2 * failoverBudget)
	r.down[l] = false
	r.run(2 * failoverBudget)
	lead := int(r.hs[l].Shard().Raft().Leader()) - 1
	for i, h := range r.hs {
		h.read = func(st *State, term uint64) (*Control, error) {
			if h.Control() != nil {
				t.Error("it reads the record again beside the Control it runs")
			}
			if h.Shard().Raft().Leader() != uint64(i)+1 {
				return nil, ErrMalformed
			}
			return NewControl(st, term)
		}
	}
	r.down[lead] = true
	r.working(failoverBudget)
	r.run(5_000_000)
}

// A ctl/voters entry that does not decode is part of a control record no voter can read: every voter
// says so and still votes and stores, none stops, and once the entry is one they read again a voter
// leads with a Control.
func TestADamagedVoterSetsEntryStopsNoVoter(t *testing.T) {
	r, l := unreadRun(t)
	r.ask(l, 1, &Txn{Ops: []Op{Put(voterSetsKey(), []byte{0xff})}})
	r.run(failoverBudget)
	for i, h := range r.hs {
		if h.Err() != nil || !h.unread || h.Control() != nil {
			t.Fatalf("voter %d: stopped %v, says it cannot read %v, runs a Control %v", i+1, h.Err(), h.unread, h.Control() != nil)
		}
	}
	r.ask(r.leader(), 2, &Txn{Ops: []Op{Put(voterSetsKey(), appendVoterSets(nil, &voterSets{}))}})
	r.working(failoverBudget)
}

// A fenced voter's old log that comes back while every voter that holds the fence cannot decode
// ctl/voters stops all the same (FencedStayDown): a peer answers its frames with the sets it read
// last, which hold the fence.
func TestAFencedVotersOldLogComesBackWhileTheVoterSetsEntryIsDamaged(t *testing.T) {
	r := newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	l := r.controlled()
	c := (l + 1) % 3
	old := r.disks[c]
	r.lose(c, 41)
	r.ask0(c)
	if !r.fenceCommits(l, voterNode(uint64(c)+1).Node) {
		t.Fatal("the leader never committed a fence of the voter that lost its log")
	}
	r.run(2 * reportInterval)
	r.ask(r.leader(), 7, &Txn{Ops: []Op{Put(voterSetsKey(), []byte{0xff})}})
	r.run(2 * reportInterval)
	r.disks[c], r.asks[c] = old, nil
	r.restart(c)
	r.run(3 * reportInterval)
	for i, h := range r.hs {
		if i != c && i < 3 && !h.unread {
			t.Fatalf("voter %d reads the damaged sets entry", i+1)
		}
	}
	if err := r.hs[c].Err(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("the fenced voter on its old log, the sets entry damaged: %v", err)
	}
}
