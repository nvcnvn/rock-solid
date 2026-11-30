package node

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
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
	// leases and sessions count the reads that report a member's read lease and a running session lease.
	leases, sessions int
	results          map[string]map[string]int
	err              error
}

func newAuditReads(r *nodesRun, seed uint64) *auditReads {
	return &auditReads{r: r, rng: core.NewRand(seed ^ 0xa0d17), results: map[string]map[string]int{}}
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
	if vs := a.first.Violations(); len(vs) > 0 {
		a.err = fmt.Errorf("at %d the auditor confirmed %d violations:\n%s", a.r.s.Time(), len(vs), a.first.Text())
	}
	a.first, a.firstReads, a.earlier, a.now = nil, nil, append(a.held, a.now...), nil
}

// read is node id's answer now: a voter's or a storage node's facts, none from a node down or paused.
func (a *auditReads) read(id uint32) ops.Read {
	at := a.r.s.Time()
	r := ops.Read{Node: id, Sent: at, Got: at}
	n := a.r.s.Node(id)
	if !n.Up() || n.Paused() {
		r.Err = "down"
		return r
	}
	ctx := n.Context()
	f := &ops.Facts{Schema: ops.FactsV1}
	if id < firstStore {
		var rep CtlReport
		rep.Facts(&ctx, a.r.vs[id-firstVoter].h, id, 1, f)
	} else {
		sr := a.r.ns[id-firstStore]
		if sr.nl.N != nil {
			sr.nl.N.Facts(&ctx, f)
		}
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				f.Disks = append(f.Disks, ops.Disk{Loop: dm.dl.Cfg.Loop, State: "waiting"})
				continue
			}
			var p ops.Facts
			dm.dl.D.Facts(&ctx, &p)
			f.Add(&p)
		}
	}
	f.Node.ID, f.Node.Run = id, a.r.boots[id]
	if slices.ContainsFunc(f.Members, func(m ops.Member) bool { return m.ReadLease > 0 }) {
		a.leases++
	}
	if f.Session.LeaseLeftUs > 0 {
		a.sessions++
	}
	r.Facts = f
	return r
}

// The auditor never confirms a violation on a run whose invariants pass, read as a collector reads
// a real cluster, and every check passes at least once, so none is quiet only by reading unknown.
func TestAuditorQuietOnPassingSeeds(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		r := newNodesRun(t, seed, loopPlants{})
		a := newAuditReads(r, seed)
		r.audit = a
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: the run failed: %v", seed, err)
		}
		if a.err != nil {
			t.Fatalf("seed %d: %v", seed, a.err)
		}
		var counts []string
		for _, k := range []string{"AtMostOneLeader", "DiskIsItsLog", "NothingAheadOfCommit", "OneReader", "NoFencedWriteApplied", "NoFenceWhileLeased", "TablesForward", "ReportsHold"} {
			res := a.results[k]
			counts = append(counts, fmt.Sprintf("%s %d/%d/%d", k, res[ops.Passed], res[ops.Unknown], res[ops.Failed]))
			if res[ops.Passed] == 0 {
				t.Errorf("seed %d: %s never passed", seed, k)
			}
		}
		if a.leases == 0 || a.sessions == 0 {
			t.Errorf("seed %d: %d reads with a read lease, %d with a session lease", seed, a.leases, a.sessions)
		}
		t.Logf("seed %d: %d passes, %d fired unconfirmed, %d reads with a read lease, %d with a session lease; passed/unknown/fired: %s",
			seed, a.passes, a.fired, a.leases, a.sessions, strings.Join(counts, ", "))
	})
}
