package node

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// auditReads is the auditor reading the nodes run as the collector reads a real cluster: each pass
// reads the leading voter, then every other node in a random order, each at a tick of its own, then
// the leader again, and audits those reads against the last pass's; a failure's nodes are read
// again the same way before it stands. Answers are built at the instant of their read, so no age.
type auditReads struct {
	r       *nodesRun
	rng     *core.Rand
	queue   []uint32
	readAt  core.Tick
	earlier []ops.Read
	now     []ops.Read
	// first is the audit a pass of confirming reads checks, with the reads it compared.
	first      *ops.Audit
	firstReads []ops.Read
	held       []ops.Read
	passes     int
	fired      int
	// leases, sessions, pairs and halts count the reads that report a member's read lease, a
	// running session lease, a loop pair's lease with its round trip and a halted replica, and
	// appliedHalt those that report a halted replica applied through the entry it halted at.
	leases, sessions, pairs, halts, appliedHalt int
	results                                     map[string]map[string]int
	// confirmed is the checks whose failure a second read confirmed, which ends the run with err.
	confirmed []string
	err       error
}

const invAudited = "the auditor confirms no violation"

// newAuditRun is the nodes run at seed with plants p and disks d, the auditor reading it and the
// leader evicting node 4's session once a round.
func newAuditRun(t testing.TB, seed uint64, p loopPlants, d runDisk) (*nodesRun, *auditReads) {
	r := newNodesRunOf(t, seed, p, d)
	r.audit = &auditReads{r: r, rng: core.NewRand(seed ^ 0xa0d17), results: map[string]map[string]int{}}
	r.inv.Register(invAudited, func() error { return r.audit.err })
	r.evicts, r.erng = true, core.NewRand(seed^0xe71c7)
	return r, r.audit
}

// step reads the next node once its tick comes, and audits a pass once it read every node.
func (a *auditReads) step() {
	now := a.r.s.Time()
	if now < a.readAt || a.err != nil {
		return
	}
	a.readAt = now + 1000 + core.Tick(a.rng.Below(100_000))
	if len(a.queue) == 0 {
		a.queue = a.pass(nil)
		return
	}
	a.now = append(a.now, a.read(a.queue[0]))
	if a.queue = a.queue[1:]; len(a.queue) == 0 {
		a.audit()
	}
}

// pass is the nodes to read: the leader, the other nodes named (every node for nil) shuffled, and the leader.
func (a *auditReads) pass(named []uint32) []uint32 {
	var q []uint32
	lead := uint32(0)
	if l := a.r.leader(); l >= 0 {
		lead = uint32(l) + firstVoter
	}
	for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
		if id != lead && (named == nil || slices.Contains(named, id)) {
			q = append(q, id)
		}
	}
	a.rng.Shuffle(len(q), func(i, j int) { q[i], q[j] = q[j], q[i] })
	if lead != 0 {
		q = append(append([]uint32{lead}, q...), lead)
	}
	return q
}

func (a *auditReads) audit() {
	if a.first == nil {
		a.passes++
		au := ops.NewAudit("sim", time.Time{}, a.earlier, a.now, 0)
		for _, c := range au.Checks {
			if a.results[c.Check] == nil {
				a.results[c.Check] = map[string]int{}
			}
			a.results[c.Check][c.Result]++
		}
		if named := au.Named(); len(named) > 0 {
			a.fired++
			a.first, a.firstReads = au, append(slices.Clip(a.earlier), a.now...)
			a.held, a.now, a.queue = a.now, nil, a.pass(named)
			return
		}
		a.earlier, a.now = a.now, nil
		return
	}
	a.first.Confirm(ops.NewAudit("sim", time.Time{}, a.firstReads, a.now, 0))
	for _, c := range a.first.Checks {
		if c.Confirmed {
			a.confirmed = append(a.confirmed, c.Check)
		}
	}
	if vs := a.first.Violations(); len(vs) > 0 {
		a.err = fmt.Errorf("at %d the auditor confirmed %d violations:\n%s", a.r.s.Time(), len(vs), a.first.Text())
	}
	a.first, a.firstReads, a.earlier, a.now = nil, nil, append(a.held, a.now...), nil
}

// read is node id's answer now, counting the reads that report each lease.
func (a *auditReads) read(id uint32) ops.Read {
	r := a.r.read(id)
	f := r.Facts
	if f == nil {
		return r
	}
	if slices.ContainsFunc(f.Members, func(m ops.Member) bool { return m.ReadLease > 0 }) {
		a.leases++
	}
	if f.Session.LeaseLeftUs > 0 {
		a.sessions++
	}
	if slices.ContainsFunc(f.Replicas, func(p ops.Replica) bool { return p.HaltIndex != 0 }) {
		a.halts++
	}
	if slices.ContainsFunc(f.Replicas, func(p ops.Replica) bool { return p.HaltIndex != 0 && p.Applied >= p.HaltIndex }) {
		a.appliedHalt++
	}
	if slices.ContainsFunc(f.Pairs, func(p ops.Pair) bool { return p.HeldLeft > 0 && p.RTT > 0 && p.Margin > 0 }) {
		a.pairs++
	}
	return r
}

// The auditor never confirms a violation on a run whose invariants pass, read as a collector reads
// a real cluster, and every check passes at least once, so none is quiet only by reading unknown.
func TestAuditorQuietOnPassingSeeds(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		r, a := newAuditRun(t, seed, loopPlants{}, runDisk{})
		r.drawWipes(seed)
		err := r.run()
		if err == nil {
			err = r.rejoined()
		}
		if err != nil {
			t.Fatalf("seed %d: the run failed: %v", seed, err)
		}
		if a.err != nil {
			t.Fatalf("seed %d: %v", seed, a.err)
		}
		var counts []string
		for _, k := range []string{"AtMostOneLeader", "DiskIsItsLog", "NothingAheadOfCommit", "OneReader", "NoFencedWriteApplied", "NoFenceWhileLeased", "TablesForward", "ReportsHold", "NamedHalted"} {
			res := a.results[k]
			counts = append(counts, fmt.Sprintf("%s %d/%d/%d", k, res[ops.Passed], res[ops.Unknown], res[ops.Failed]))
			if res[ops.Passed] == 0 {
				t.Errorf("seed %d: %s never passed", seed, k)
			}
		}
		if a.leases == 0 || a.sessions == 0 || a.pairs == 0 {
			t.Errorf("seed %d: %d reads with a read lease, %d with a session lease, %d with a loop pair's lease", seed, a.leases, a.sessions, a.pairs)
		}
		t.Logf("seed %d: %d passes, %d fired unconfirmed, %d reads with a read lease, %d with a session lease, %d with a loop pair's lease; passed/unknown/fired: %s",
			seed, a.passes, a.fired, a.leases, a.sessions, a.pairs, strings.Join(counts, ", "))
	})
}

// plantEvery has plant set in each voter's host, every step, as each starts.
func plantEvery(r *nodesRun, plant func(h *meta.CtlHost)) {
	r.planted = func() {
		for _, v := range r.vs {
			if v.h != nil {
				plant(v.h)
			}
		}
	}
}

// compareOften has the voters compare their states every 2 s.
var compareOften = runDisk{checkEvery: 2_000_000}

// haltVoter changes a key in the state of the voter off places after the leader once a voter
// leads, which the next comparison of a compareOften run halts it for; with plant, every voter's
// replica goes on applying past its halt. The change is in memory alone, so a crash of its voter
// can undo it before any verdict names the voter. Once that voter restarts and applies as far as
// another leader has without halting, no committed verdict names it, and the next leader's voter
// off places after it is changed instead.
func haltVoter(r *nodesRun, off int, plant bool) {
	var on *meta.CtlHost
	at, halted := 0, false
	r.planted = func() {
		if v := r.vs[at]; on != nil && !halted && v.h != nil && v.h.Shard() != nil {
			l := r.leader()
			switch {
			case v.h.Shard().Halted() != 0:
				halted = true
			case v.h != on && l >= 0 && l != at && r.vs[l].h != nil && r.vs[l].h.Shard() != nil && applied(v.h) >= applied(r.vs[l].h):
				on = nil
			}
		}
		if l := r.leader(); on == nil && l >= 0 {
			f := (l + off) % len(r.vs)
			if v := r.vs[f]; r.s.Node(uint32(f)+firstVoter).Up() && v.h != nil && v.h.Shard() != nil {
				if err := v.h.Shard().State().Tree().Put([]byte{0xfe}, []byte("changed")); err != nil {
					r.t.Fatal(err)
				}
				on, at = v.h, f
			}
		}
		for _, v := range r.vs {
			if s := v.h; plant && s != nil && s.Shard() != nil {
				s.Shard().PlantApplyPastHalt()
			}
		}
	}
}

func applied(h *meta.CtlHost) uint64 {
	i, _ := h.Shard().Applied()
	return i
}

// auditPlants are each check's planted bug, each set through its package's setter, the first seed
// whose run the auditor confirms it on, and the seeds its scan takes. voteEveryone, which the run
// reaches about once in 220 seeds, runs its seed alone: raftshard's
// TestVotingForEveryCandidateBreaksTheOneLeaderInvariant has the plant break the one-leader
// invariant, and ops' TestAuditChecksFireOnTheirViolations has AtMostOneLeader fire on two leaders.
var auditPlants = []struct {
	check, plant string
	seed         uint64
	n            int
	disk         runDisk
	set          func(r *nodesRun)
}{
	{"AtMostOneLeader", "raftshard voteEveryone", 160, 1, runDisk{}, func(r *nodesRun) {
		plantEvery(r, func(h *meta.CtlHost) {
			if s := h.Shard(); s != nil && s.Raft() != nil {
				s.Raft().PlantVoteEveryone()
			}
		})
	}},
	{"NoFenceWhileLeased", "meta evictAtOnce", 2, seeds.For(35, 60), runDisk{}, func(r *nodesRun) {
		plantEvery(r, func(h *meta.CtlHost) {
			if c := h.Control(); c != nil {
				c.PlantEvictAtOnce()
			}
		})
	}},
	{"NamedHalted", "meta applyPastHalt", 0, seeds.For(60, 60), compareOften, func(r *nodesRun) { haltVoter(r, 1, true) }},
}

// A leader or a follower halted by a comparison reports its state machine's applied index, short
// of the verdict's entry its Raft replica handed over, and keeps it while the run goes on around
// it; the auditor, which compares it across reads, confirms nothing.
func TestAuditorQuietOnAHaltedReplica(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		for off, who := range []string{"leader", "follower"} {
			r, a := newAuditRun(t, seed, loopPlants{}, compareOften)
			haltVoter(r, off, false)
			if err := r.run(); err != nil {
				t.Fatalf("seed %d, halted %s: the run failed: %v", seed, who, err)
			}
			halted := 0
			for _, v := range r.vs {
				if v.h != nil && v.h.Shard() != nil && v.h.Shard().Halted() != 0 {
					halted++
				}
			}
			if halted != 1 || a.halts < 2 || a.appliedHalt != 0 || a.results["NamedHalted"][ops.Passed] == 0 {
				t.Fatalf("seed %d, halted %s: %d voters halted, %d reads report a halt, %d one applied through its halt; NamedHalted passed/unknown/failed %v",
					seed, who, halted, a.halts, a.appliedHalt, a.results["NamedHalted"])
			}
		}
	})
}

// A follower halted by a comparison fortifies no later term, which leaves its group no spare
// voter. The leader's node crashes for longer than a lease and a new term's leader takes over, the
// run settled on it; then the other voter's node crashes. Once the leader's lease from it runs out,
// every storage node still talks to the leader, which answers no node's session fetch, so a store
// restarted then would hold no session table: the run is not settled. Once the voter's node is back
// and its grantor's restart wait is over, the run settles and every replica holds the committed
// session version.
func TestARunSettlesOnlyOnALeaderUnderItsLease(t *testing.T) {
	r := newNodesRunOf(t, 1, loopPlants{}, compareOften)
	haltVoter(r, 1, false)
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	h := -1
	if !r.until(setupWithin, func() bool {
		h = slices.IndexFunc(r.vs[:], func(v *voterRep) bool { return v.h != nil && v.h.Shard() != nil && v.h.Shard().Halted() != 0 })
		return h >= 0 && r.leader() >= 0
	}) {
		t.Fatal("no follower halted")
	}
	leased := func(v int) bool {
		ctx := r.s.Node(uint32(v) + firstVoter).Context()
		return r.vs[v].h.Shard().Raft().LeaseRead(&ctx)
	}
	l := r.leader()
	term := r.vs[l].h.Shard().Raft().Term()
	r.crash(uint32(l)+firstVoter, 5*Interval, r.s.Time()+5*Interval)
	if !r.until(settleWithin, func() bool {
		n := r.leader()
		return n >= 0 && r.vs[n].h.Shard().Raft().Term() > term && leased(n) && r.settled()
	}) {
		t.Fatal("no new term's leader holds its lease")
	}
	l = r.leader()
	f := uint32(3-h-l) + firstVoter
	r.crash(f, 10*Interval, r.s.Time()+10*Interval)
	if !r.until(5*Interval, func() bool { return !leased(l) }) {
		t.Fatalf("voter %d keeps its lease with voter %d halted and node %d down", l, h, f)
	}
	if r.settled() {
		t.Fatalf("the run settles on voter %d, which leads without its lease and so answers no node's session fetch", l)
	}
	if !r.until(11*Interval, r.s.Node(f).Up) {
		t.Fatalf("node %d never restarted", f)
	}
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
}

// Each check whose planted bug the nodes run reaches fires on it, confirmed by a second read; the
// others say in --explain why the run never confirms one.
func TestAuditorCatchesPlants(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range auditPlants {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			r, a := newAuditRun(t, seed, loopPlants{}, p.disk)
			p.set(r)
			err := r.run()
			if err != nil {
				t.Logf("%s at seed %d: the planted run ended with %v, as a plant may", p.plant, seed, err)
			}
			return slices.Contains(a.confirmed, p.check), err
		}) {
			t.Errorf("%s: the auditor confirmed no %s in the scan from seed %d", p.plant, p.check, p.seed)
		}
	}
}

// At seed 271 the halted-leader run halts the first leader before the pool it stages is
// proposed, and another voter takes over: setup stages the pool again on the new leader.
func TestTheRunsPoolIsStagedAgainOnANewLeader(t *testing.T) {
	r, _ := newAuditRun(t, 271, loopPlants{}, compareOften)
	haltVoter(r, 0, false)
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
}

// Regression (#169, seed 3258 of TestAuditorQuietOnAHaltedReplica): disk 2 is down in the record when the halted leader's
// successor takes over. Its detector, which never saw why, holds the disk down as failed until slow_disk_window of normal
// heartbeats, past the run's checks, while the disk's replica runs: the nodes run counts that hold as the design's.
func TestTheNodesRunCountsADiskANewLeaderInheritedDownAsHeld(t *testing.T) {
	var rec chunkstore.DiskRecord
	id, err := rec.Report(4, 0x400, 0x7e35, "ssd")
	if err != nil {
		t.Fatal(err)
	}
	rec.Down(id, 28_000_000)
	det := chunkstore.NewDetector(&rec, 30_000_000, new(uint64))
	ctx := core.Context{Now: 31_000_000, Raw: 31_000_000, Pool: sim.NewPool(1<<20, 0)}
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 4}}
	ev.Msg.Len = uint16(copy(ev.Msg.Body[:], chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: 0x7e35}}})))
	det.OnEvent(&ctx, &ev, nil)
	if st, _ := det.Down(id); !st.Inherited || !st.Normal {
		t.Fatalf("the new leader's detector holds the disk %+v: the shape needs it inherited down, heard normal", st)
	}
	if !heldDown(det, id) {
		t.Fatal("the nodes run counts a disk the new leader inherited down, which it holds for slow_disk_window, as wrongly down")
	}
}

// Review (#169): the inherited hold lasts slow_disk_window of normal heartbeats. A new leader that has heard no normal
// heartbeat from the disk since it took over is not counting that hold down, so a running replica whose disk it never
// hears is a failure of the run, not the design's hold.
func TestTheNodesRunCountsAnInheritedDiskNeverHeardNormalAsWronglyDown(t *testing.T) {
	var rec chunkstore.DiskRecord
	id, err := rec.Report(4, 0x400, 0x7e35, "ssd")
	if err != nil {
		t.Fatal(err)
	}
	rec.Down(id, 28_000_000)
	det := chunkstore.NewDetector(&rec, 30_000_000, new(uint64))
	if st, _ := det.Down(id); !st.Inherited || st.Normal {
		t.Fatalf("the new leader's detector holds the disk %+v: the shape needs it inherited down, never heard normal", st)
	}
	if heldDown(det, id) {
		t.Fatal("the nodes run counts a disk the new leader inherited down and never heard a normal heartbeat from as held by design")
	}
}
