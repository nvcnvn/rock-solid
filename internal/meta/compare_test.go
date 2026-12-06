package meta

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"go.etcd.io/raft/v3/raftpb"
)

// checkEvery is the consistency_interval of the comparison tests' groups, runCheckEvery that of
// the seeded runs' replicas.
const (
	checkEvery    = core.Tick(1_000_000)
	runCheckEvery = core.Tick(2_000_000)
)

const invCompareAgrees = "no replica comparison halts a replica of a run whose replicas agree"

// compareWatch fails a seeded run once one of its replicas halted, which nothing in the run but
// the comparison does, and records whether a replica finished a check.
type compareWatch struct{ checked bool }

func (w *compareWatch) watch(shards ...*Shard) error {
	for _, s := range shards {
		if s == nil {
			continue
		}
		if h := s.Halted(); h != 0 {
			g, id := s.Name()
			return fmt.Errorf("replica %d of group %d halted at %d", id, g, h)
		}
		w.checked = w.checked || s.cmp.index != 0 && !s.cmp.hashing
	}
	return nil
}

// ran fails a run in which no replica finished a check.
func (w *compareWatch) ran() error {
	if !w.checked {
		return errors.New("no replica finished a check")
	}
	return nil
}

// runCheck moves the clock a consistency interval on and ticks for half of one, so the leader
// commits a marker, every replica not cut off hashes and reports, and the leader judges.
func (c *group) runCheck() {
	c.now += c.every
	c.ticks(50)
}

func (c *group) ticks(n int) {
	for range n {
		c.tick()
	}
}

// plantedGroup is a group of size replicas checked every checkEvery, each planting p.
func plantedGroup(t testing.TB, size int, p comparePlants) *group {
	c := newCheckedGroup(t, size, false, checkEvery)
	c.plant = p
	for _, r := range c.n {
		r.s.cmp.plant = p
	}
	return c
}

// haltedReplicas are the replicas that halted.
func (c *group) haltedReplicas() []int {
	var h []int
	for i, r := range c.n {
		if r.s.Halted() != 0 {
			h = append(h, i)
		}
	}
	return h
}

// A follower with one changed key is halted at the next check, at the verdict's index, which its
// node reports as it does a halt at an entry it cannot decode, so the control plane replaces it;
// it halts there again after a restart, and the other two keep committing.
func changedFollower(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 3, p)
	l := c.elect()
	f := (l + 1) % 3
	c.txn(l, ops(Put(b("a"), b("1")), Put(b("b"), b("1"))), 1)
	c.settle()
	c.runCheck()
	if h := c.haltedReplicas(); h != nil {
		return fmt.Errorf("replicas %v halted on equal states", h)
	}
	must(c.n[f].s.State().Tree().Put(b("a"), b("2")))
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{f}) {
		return fmt.Errorf("replicas %v halted, want %d", h, f)
	}
	at := c.n[f].s.Halted()
	if applied := c.n[f].s.State().Applied(); applied != at-1 {
		t.Fatalf("the follower halted at %d with %d applied", at, applied)
	}
	c.txn(l, ops(Put(b("c"), b("1"))), 2)
	c.settle()
	if a := c.answer(l, 2); a.Err != nil {
		t.Fatalf("the others stopped committing: %+v", a)
	}
	c.restart(f)
	c.heartbeat()
	if h, why := c.n[f].s.Halted(), c.n[f].s.HaltCause(); h != at || why != HaltCompare {
		return fmt.Errorf("restarted, the follower halted at %d, cause %v, want %d", h, why, at)
	}
	return nil
}

func TestAReplicaWithAChangedKeyIsHaltedAtTheNextCheck(t *testing.T) {
	if err := changedFollower(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// A leader with one changed key is halted, not the majority, and hands its leadership on.
func changedLeader(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 3, p)
	l := c.elect()
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	must(c.n[l].s.State().Tree().Put(b("a"), b("2")))
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{l}) {
		return fmt.Errorf("replicas %v halted, want the leader %d", h, l)
	}
	nl := c.elect()
	c.txn(nl, ops(Put(b("c"), b("1"))), 2)
	c.settle()
	if a := c.answer(nl, 2); a.Err != nil {
		t.Fatalf("the new leader answered %+v", a)
	}
	return nil
}

func TestALeaderWithAChangedKeyIsHaltedAndTheOthersCarryOn(t *testing.T) {
	if err := changedLeader(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// Three replicas holding three states have no majority to trust: every one halts.
func noMajority(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 3, p)
	l := c.elect()
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	must(c.n[(l+1)%3].s.State().Tree().Put(b("a"), b("2")))
	must(c.n[(l+2)%3].s.State().Tree().Put(b("a"), b("3")))
	c.runCheck()
	if h := c.haltedReplicas(); len(h) != 3 {
		return fmt.Errorf("replicas %v halted, want all three", h)
	}
	return nil
}

func TestAGroupWithNoMajorityHaltsEveryReplica(t *testing.T) {
	if err := noMajority(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// A leader that restarted from a snapshot taken past a verdict still counts the voter it halted:
// when the two others then differ, no state can reach a majority, and the group halts at once
// rather than wait for the halted voter's replacement.
func TestAGroupHaltCountsVotersHaltedBeforeTheLeadersSnapshot(t *testing.T) {
	c := plantedGroup(t, 3, comparePlants{})
	l := c.elect()
	g, f := (l+1)%3, (l+2)%3
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	must(c.n[f].s.State().Tree().Put(b("a"), b("2")))
	c.drop = func(e envelope) bool { return e.to == g && len(c.n[l].s.cmp.sent) > 0 }
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{f}) {
		t.Fatalf("replicas %v halted, want %d", h, f)
	}
	at := c.n[f].s.Halted()
	if err := c.n[l].st.Compact(c.n[l].s.Applied()); err != nil {
		t.Fatal(err)
	}
	c.drop = nil
	c.heartbeat()
	if base := c.n[g].st.Base().Index; base < at {
		t.Fatalf("replica %d's base is %d, before the verdict at %d", g, base, at)
	}
	c.restart(g)
	c.heartbeat()
	c.call(l, func(ctx *core.Context, out *Output) {
		msg := groupMsg(t, 5, raftpb.Message{Type: raftpb.MsgTransferLeader, From: uint64(g) + 1, To: uint64(l) + 1, Term: c.n[l].s.Raft().Term()})
		c.n[l].s.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: uint32(g)}, Msg: msg}, out)
	})
	c.settle()
	if c.leader() != g {
		t.Fatalf("replica %d leads, want %d", c.leader(), g)
	}
	must(c.n[l].s.State().Tree().Put(b("a"), b("3")))
	c.runCheck()
	if h := c.haltedReplicas(); len(h) != 3 {
		t.Fatalf("replicas %v halted, want all three", h)
	}
}

// cutOffPastVerdict has a follower with a changed key cut off once the leader proposed the
// verdict naming it, and the leader compact its log past the verdict before the follower is
// heard again, so the follower installs a snapshot that carries the verdict. It returns the
// follower and the verdict's index.
func cutOffPastVerdict(t testing.TB, p comparePlants) (*group, int, uint64) {
	c := plantedGroup(t, 3, p)
	l := c.elect()
	f := (l + 1) % 3
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	must(c.n[f].s.State().Tree().Put(b("a"), b("2")))
	c.drop = func(e envelope) bool { return e.to == f && len(c.n[l].s.cmp.sent) > 0 }
	c.runCheck()
	if !slices.Equal(c.n[l].s.cmp.sent, []uint64{uint64(f) + 1}) {
		t.Fatalf("the leader named %v, want %d", c.n[l].s.cmp.sent, f+1)
	}
	at := c.n[l].s.State().Applied()
	c.txn(l, ops(Put(b("z"), b("1"))), 2)
	c.settle()
	if err := c.n[l].st.Compact(c.n[l].s.Applied()); err != nil {
		t.Fatal(err)
	}
	c.drop = nil
	c.heartbeat()
	c.settle()
	return c, f, at
}

// A replica that installs a snapshot past the verdict naming it halts at the verdict's index:
// every replica's state already counts it halted, so no later verdict would name it.
func installedPastVerdict(t testing.TB, p comparePlants) error {
	c, f, at := cutOffPastVerdict(t, p)
	if h, why := c.n[f].s.Halted(), c.n[f].s.HaltCause(); h != at || why != HaltCompare {
		return fmt.Errorf("installed past its verdict at %d, the follower halted at %d, cause %v", at, h, why)
	}
	return nil
}

func TestAReplicaInstallingASnapshotPastItsVerdictHalts(t *testing.T) {
	if err := installedPastVerdict(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// A replica restarted from a base past the verdict naming it, which it never applies again,
// halts at the verdict's index as it starts.
func TestAReplicaRestartedPastItsVerdictHalts(t *testing.T) {
	c, f, at := cutOffPastVerdict(t, comparePlants{})
	if base := c.n[f].st.Base().Index; base <= at {
		t.Fatalf("the follower's base is %d, not past the verdict at %d", base, at)
	}
	c.restart(f)
	c.heartbeat()
	if h, why := c.n[f].s.Halted(), c.n[f].s.HaltCause(); h != at || why != HaltCompare {
		t.Fatalf("restarted past its verdict at %d, the follower halted at %d, cause %v", at, h, why)
	}
}

// A halted leader, while it still leads, sends a follower behind its compacted log no snapshot
// of its changed state: the follower takes the next leader's.
func haltedLeaderBehind(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 5, p)
	l := c.elect()
	f := (l + 1) % 5
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	c.drop = func(e envelope) bool { return e.to == f && c.n[l].s.Halted() == 0 }
	c.txn(l, ops(Put(b("b"), b("1"))), 2)
	c.settle()
	if err := c.n[l].st.Compact(c.n[l].s.Applied()); err != nil {
		t.Fatal(err)
	}
	must(c.n[l].s.State().Tree().Put(b("a"), b("2")))
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{l}) {
		return fmt.Errorf("replicas %v halted, want the leader %d; the follower %d at %d, cause %v", h, l, f, c.n[f].s.Halted(), c.n[f].s.HaltCause())
	}
	c.drop = nil
	c.ticks(50)
	if v, ok := c.n[f].s.State().Tree().Get(b("a")); !ok || string(v) != "1" {
		return fmt.Errorf("the follower behind holds a = %q, want the majority's 1", v)
	}
	return nil
}

func TestAHaltedLeaderSendsNoSnapshotOfItsState(t *testing.T) {
	if err := haltedLeaderBehind(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// Of five voters, two that agree with each other are no majority: the leader waits for the rest,
// and halts the two once the other three report.
func twoOfFive(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 5, p)
	l := c.elect()
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.settle()
	a, g := (l+1)%5, []int{(l + 2) % 5, (l + 3) % 5, (l + 4) % 5}
	must(c.n[l].s.State().Tree().Put(b("a"), b("2")))
	must(c.n[a].s.State().Tree().Put(b("a"), b("2")))
	c.cut[g[1]], c.cut[g[2]] = true, true
	c.runCheck()
	if h := c.haltedReplicas(); h != nil {
		return fmt.Errorf("replicas %v halted on three reports of five voters", h)
	}
	c.cut[g[1]], c.cut[g[2]] = false, false
	c.ticks(50)
	if h := c.haltedReplicas(); !slices.Equal(h, slices.Sorted(slices.Values([]int{l, a}))) {
		return fmt.Errorf("replicas %v halted, want %d and %d", h, l, a)
	}
	return nil
}

func TestAMajorityCountsTheVotersNotTheReports(t *testing.T) {
	if err := twoOfFive(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// A replica whose node moved to a release that applies an Update's Bump as a Set is halted at the
// first check after it applied one: the log alone never shows it.
func TestTwoReleasesDifferingInATxnKindAreCaughtAtTheFirstCheck(t *testing.T) {
	c := newCheckedGroup(t, 3, false, checkEvery)
	l := c.elect()
	f := (l + 2) % 3
	c.txn(l, ops(Update(b("t"), 0, Set, 10)), 1)
	c.settle()
	c.restart(f)
	c.n[f].s.State().plant.bumpAsSet = true
	l = c.elect()
	c.runCheck()
	if h := c.haltedReplicas(); h != nil {
		t.Fatalf("replicas %v halted before the releases applied a Txn differently", h)
	}
	c.txn(l, ops(Update(b("t"), 0, Bump, 5)), 2)
	c.settle()
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{f}) {
		t.Fatalf("replicas %v halted, want the upgraded %d", h, f)
	}
}

// A check hashes the state as of its marker, whatever applies while it runs: a follower cut off
// once it applied the marker, which hashes without the writes after it, agrees with the others.
func writesDuringCheck(t testing.TB, p comparePlants) error {
	c := plantedGroup(t, 3, p)
	l := c.elect()
	f := (l + 1) % 3
	val := bytes.Repeat(b("v"), MaxValue)
	for i := range c.n {
		for k := range 400 {
			must(c.n[i].s.State().Tree().Put(fmt.Appendf(nil, "k%04d", k), val))
		}
	}
	c.now += c.every
	c.tick()
	for i, r := range c.n {
		if !r.s.cmp.hashing || r.s.cmp.index != c.n[l].s.cmp.index {
			t.Fatalf("replica %d hashing %v at %d, the leader's marker at %d", i, r.s.cmp.hashing, r.s.cmp.index, c.n[l].s.cmp.index)
		}
	}
	c.cut[f] = true
	for range 10 {
		c.now += raftshard.TickInterval
		c.call(f, func(ctx *core.Context, out *Output) {
			c.n[f].s.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, out)
		})
	}
	if c.n[f].s.cmp.hashing {
		t.Fatal("the cut-off follower did not finish its check")
	}
	c.txn(l, ops(Put(b("zz"), b("1"))), 1)
	c.settle()
	c.ticks(20)
	c.cut[f] = false
	c.ticks(20)
	if h := c.haltedReplicas(); h != nil {
		return fmt.Errorf("replicas %v halted on equal states as of the marker", h)
	}
	return nil
}

func TestACheckHashesTheStateAsOfItsMarker(t *testing.T) {
	if err := writesDuringCheck(t, comparePlants{}); err != nil {
		t.Fatal(err)
	}
}

// Each step of a check reads at most MaxScanBytes of keys and values, so a loop pass hashes no
// more of a large group than a client's Scan reads, and the hash is the state's as the check
// began however the state changes meanwhile.
func TestACheckReadsAtMostMaxScanBytesAPass(t *testing.T) {
	val := bytes.Repeat(b("v"), MaxValue)
	key := func(k int) []byte { return fmt.Appendf(nil, "k%04d", k) }
	fill := func(s *State) {
		for k := range 1000 {
			must(s.tree.Put(key(k), val))
		}
	}
	want := newTestState(t)
	fill(want)
	want.beginCheck(false)
	var sum uint64
	for done := false; !done; sum, done, _ = want.checkStep(MaxScanBytes) {
	}
	s := newTestState(t)
	fill(s)
	s.beginCheck(false)
	steps, prev := 0, 0
	for {
		got, done, _ := s.checkStep(MaxScanBytes)
		steps++
		next := 1000
		if !done {
			if _, err := fmt.Sscanf(string(s.chk.from), "k%04d", &next); err != nil {
				t.Fatal(err)
			}
		}
		if n := (next - prev) * (len(key(0)) + MaxValue); n > MaxScanBytes {
			t.Fatalf("step %d hashed %d bytes", steps, n)
		}
		prev = next
		if steps == 1 {
			must(s.tree.Put(b("zz"), b("1")))
			must(s.tree.Delete(key(999)))
		}
		if done {
			if got != sum {
				t.Fatal("the hash took writes made while the check ran")
			}
			break
		}
	}
	if min := 1000 * (len(key(0)) + MaxValue) / MaxScanBytes; steps <= min {
		t.Fatalf("%d steps, want more than %d", steps, min)
	}
	must(want.tree.Put(key(3), b("x")))
	want.beginCheck(false)
	var changed uint64
	for done := false; !done; changed, done, _ = want.checkStep(MaxScanBytes) {
	}
	if changed == sum {
		t.Fatal("a changed key left the hash as it was")
	}
}

// Each comparison rule the model checks, left out, halts a replica it must not or leaves one
// running it must halt.
func TestPlantedComparisonBugsHaltTheWrongReplicas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		plant    comparePlants
		scenario func(testing.TB, comparePlants) error
	}{
		{"noMinorityHalt", comparePlants{noMinorityHalt: true}, changedFollower},
		{"ownHash", comparePlants{ownHash: true}, changedLeader},
		{"noGroupHalt", comparePlants{noGroupHalt: true}, noMajority},
		{"majorityOfReports", comparePlants{majorityOfReports: true}, twoOfFive},
		{"hashNow", comparePlants{hashNow: true}, writesDuringCheck},
		{"runOnInstall", comparePlants{runOnInstall: true}, installedPastVerdict},
		{"haltedServes", comparePlants{haltedServes: true}, haltedLeaderBehind},
		{"skipMarker", comparePlants{skipMarker: true}, changedFollower},
	} {
		if err := tc.scenario(t, tc.plant); err == nil {
			t.Errorf("%s: the scenario passed", tc.name)
		} else {
			t.Logf("%s: %v", tc.name, err)
		}
	}
}

// A leader judging a check that waits on a voter allocates nothing a loop pass.
func TestAJudgingLeaderAllocatesNothing(t *testing.T) {
	c := newCheckedGroup(t, 3, false, checkEvery)
	l := c.elect()
	c.cut[(l+1)%3] = true
	c.runCheck()
	s, ctx := c.n[l].s, c.ctx(l)
	s.out = &c.n[l].out
	if s.cmp.index == 0 || s.cmp.done || s.cmp.hashing {
		t.Fatalf("the leader's check at %d: done %v, hashing %v", s.cmp.index, s.cmp.done, s.cmp.hashing)
	}
	if n := testing.AllocsPerRun(100, func() {
		ctx.Now++
		s.judge(&ctx)
	}); n != 0 {
		t.Fatalf("%v allocations a pass", n)
	}
}

// A leader waiting on a voter's check judges again only once a check arrives, not every pass.
func TestALeaderJudgesOnlyWhenACheckArrives(t *testing.T) {
	c := newCheckedGroup(t, 3, false, checkEvery)
	l := c.elect()
	f := (l + 1) % 3
	c.cut[f] = true
	c.runCheck()
	s := c.n[l].s
	if s.cmp.index == 0 || s.cmp.done {
		t.Fatalf("the leader's check at %d: done %v", s.cmp.index, s.cmp.done)
	}
	s.cmp.checks = s.cmp.checks[:0]
	c.ticks(20)
	if len(s.cmp.checks) != 0 {
		t.Fatal("the leader judged with no new check")
	}
	c.cut[f] = false
	c.ticks(20)
	if !s.cmp.done {
		t.Fatal("the leader did not judge the check that arrived")
	}
}

// The checks of the replicas on one loop hash at most MaxScanBytes a loop pass between them, past
// it by no more than one key.
func TestTheChecksOnALoopHashAtMostMaxScanBytesAPass(t *testing.T) {
	val := bytes.Repeat(b("v"), MaxValue)
	key := func(k int) []byte { return fmt.Appendf(nil, "k%04d", k) }
	var states [3]*State
	at := make([]int, len(states))
	for i := range states {
		states[i] = newTestState(t)
		for k := range 100 {
			must(states[i].tree.Put(key(k), val))
		}
		states[i].beginCheck(false)
	}
	var budget CheckBudget
	for now := core.Tick(1); slices.Min(at) < 100; now++ {
		hashed := 0
		for i, s := range states {
			if at[i] == 100 {
				continue
			}
			next := 100
			if _, done := budget.step(now, s); !done {
				if _, err := fmt.Sscanf(string(s.chk.from), "k%04d", &next); err != nil {
					t.Fatal(err)
				}
			}
			hashed += (next - at[i]) * (len(key(0)) + MaxValue)
			at[i] = next
		}
		if hashed > MaxScanBytes+len(key(0))+MaxValue {
			t.Fatalf("pass %d hashed %d bytes", now, hashed)
		}
	}
}

// Replicas of groups started together mark first at times spread over consistency_interval.
func TestGroupsStartedTogetherMarkFirstAtSpreadTimes(t *testing.T) {
	seen := map[core.Tick]bool{}
	for g := range uint64(8) {
		j := checkJitter(7^g, ConsistencyInterval)
		if j >= ConsistencyInterval {
			t.Fatalf("a first marker %d early, past consistency_interval", j)
		}
		seen[j] = true
	}
	if len(seen) != 8 {
		t.Fatalf("8 groups mark first at %d times", len(seen))
	}
}
