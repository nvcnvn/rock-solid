package meta

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	// sizeFaults is how long voters and nodes fail in a sizeRun, sizeQuiet how long the last drive may then take to join, read, let go of
	// and formatted, and a leader to hear of it.
	sizeFaults = core.Tick(60_000_000)
	sizeQuiet  = core.Tick(75_000_000)
)

// sizeDrive is a drive of a node's command line: until when something holds it, its node reads it and it is under format, and whether its
// format is on it.
type sizeDrive struct {
	held, read, format core.Tick
	formatted          bool
}

// sizeNode is a storage node that reports each second to every voter: its start, counted, and its drives, the ones of its next start
// while it is down.
type sizeNode struct {
	id     uint32
	start  int
	up     bool
	next   core.Tick
	drives []sizeDrive
}

func (n *sizeNode) log(d int) uint64 { return uint64(n.id)<<8 | uint64(d+1) }

// sizeHeard is a voter's last report from a node: when, and of which of its starts.
type sizeHeard struct {
	at    core.Tick
	start int
}

// sizeVoter is what the run knows of a voter: its start, since when it leads and in which term, the end of its latest standstill of 2 s or
// more, a shorter one being no longer than its nodes' reports are apart, since when it is stopped or stands still and when it goes on, what
// it heard, and until when each node cannot reach it. Between lost and found it heard no node, whether it stood still or none reached it.
type sizeVoter struct {
	began, led, stood, halted, back core.Tick
	term                            uint64
	killed                          bool
	heard                           map[uint32]sizeHeard
	cut                             map[uint32]core.Tick
	lost, found                     core.Tick
	// latest is when the last of the losses since lost began.
	latest core.Tick
}

// silent notes that no node reaches the voter from one moment to another, as one loss with an earlier one it overlaps or whose wait it falls in.
// A break of its own no longer than two of a node's reports is none: the voter can't tell it from late reports.
func (v *sizeVoter) silent(from, to core.Tick) {
	if from >= v.found && to-from <= heardWithin+StepInterval {
		return
	}
	if from >= v.found+min(max(v.found-v.lost, heardWithin), doubtFor) {
		v.lost = from
	}
	if from >= v.found {
		v.latest = from
	}
	v.found = max(v.found, to)
}

// sizeRun is one voter or three and up to five nodes, all of which stop, stand still and start again, the nodes with new drives, while an
// operator asks every leader for a pool with no pg_count.
type sizeRun struct {
	*hostRun
	rng     *rand.Rand
	nodes   []*sizeNode
	voters  []sizeVoter
	request uint64
	// blind has the operator give the pg_count the leader's record calls for, as a leader that waits for nothing sizes a pool.
	blind        bool
	made, waited int
	// regained counts the pools made within doubtFor of a loss of every node, spent those of them made as the leader's whole wait was spent.
	regained, spent int
	// bad is the first pool made too small.
	bad string
}

func (r *sizeRun) between(lo, hi core.Tick) core.Tick {
	return lo + core.Tick(r.rng.Uint64N(uint64(hi-lo)))
}

// starts has node n start, reading each drive again, and formatting those with no format.
func (r *sizeRun) starts(n *sizeNode) {
	n.up, n.start, n.next = true, n.start+1, r.now
	for i := range n.drives {
		d := &n.drives[i]
		d.held, d.format = 0, 0
		if r.rng.IntN(6) == 0 {
			d.held = r.now + r.between(500_000, 15_000_000)
		}
		d.read = max(r.now, d.held) + r.between(1, 2_000_000)
		if !d.formatted {
			d.format = d.read + r.between(200_000, 12_000_000)
		}
	}
}

// stops kills node n, which starts again after down with up to three more drives.
func (r *sizeRun) stops(n *sizeNode, down core.Tick) {
	n.up, n.next = false, r.now+down
	for range r.rng.IntN(4) {
		if len(n.drives) < 6 {
			n.drives = append(n.drives, sizeDrive{})
		}
	}
}

// says is node n's report now.
func (r *sizeRun) says(n *sizeNode) *NodeReport {
	nr := &NodeReport{Node: n.id}
	for i, d := range n.drives {
		switch {
		case r.now < d.held:
			nr.Pending = append(nr.Pending, PendingDrive{Device: uint64(i + 1), Held: "/dev/sdb, which something else holds"})
		case r.now < d.read:
			nr.Pending = append(nr.Pending, PendingDrive{Device: uint64(i + 1)})
		case r.now < d.format:
			nr.Formatting++
		default:
			nr.Opened = append(nr.Opened, OpenedDisk{Device: uint64(i + 1), Log: n.log(i), Blocks: 1 << 20})
		}
	}
	return nr
}

// step moves the run on by a tick: the voters, the nodes and their reports, one in 20 of which a voter never gets.
func (r *sizeRun) step() {
	r.run(raftshard.TickInterval)
	for i := range r.voters {
		v := &r.voters[i]
		if r.down[i] && r.now >= v.back {
			r.down[i] = false
			if v.killed {
				r.restart(i)
				*v = sizeVoter{began: r.now, heard: map[uint32]sizeHeard{}, cut: v.cut, killed: true, lost: r.now, found: max(r.now, v.found)}
			} else if r.now-v.halted >= heardWithin {
				v.stood = r.now
				v.silent(v.halted, r.now)
			}
			if !v.killed && r.rng.IntN(3) > 0 {
				r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
					r.hs[i].OnEvent(ctx, &core.Event{Kind: core.EvResumed}, out)
				})
				r.drain()
			}
			if r.rng.IntN(3) == 0 {
				r.asks(i)
			}
		}
		if c := r.hs[i].Control(); c == nil {
			v.led = 0
		} else if v.led == 0 || v.term != r.hs[i].term {
			v.led, v.term = r.now, r.hs[i].term
			r.asks(i)
		}
	}
	for _, n := range r.nodes {
		for i := range n.drives {
			d := &n.drives[i]
			d.formatted = d.formatted || n.up && r.now >= max(d.held, d.read, d.format)
		}
		switch {
		case r.now < n.next:
		case !n.up:
			r.starts(n)
		default:
			n.next = r.now + 1_000_000
			for i := range r.voters {
				if v := &r.voters[i]; !r.down[i] && r.now >= v.cut[n.id] && r.rng.IntN(20) > 0 {
					v.heard[n.id] = sizeHeard{at: r.now, start: n.start}
					r.reportAt(i, r.says(n))
				}
			}
		}
	}
	r.answers()
}

// fault stops or cuts off something.
func (r *sizeRun) fault() {
	voter, node := r.rng.IntN(len(r.voters)), r.nodes[r.rng.IntN(len(r.nodes))]
	if l := slices.IndexFunc(r.hs, func(h *CtlHost) bool { return h.Control() != nil }); l >= 0 && r.rng.IntN(2) == 0 {
		voter = l
	}
	halt := func(i int, killed bool, d core.Tick) {
		if !r.down[i] {
			v := &r.voters[i]
			r.down[i], v.killed, v.halted, v.back = true, killed, r.now, r.now+d
		}
	}
	switch r.rng.IntN(10) {
	case 8, 9:
		only, twice := r.rng.IntN(2) == 0, r.rng.IntN(2) == 0
		cutAll := func(cut core.Tick) {
			for i := range r.voters {
				if only && i != voter {
					continue
				}
				v := &r.voters[i]
				v.silent(r.now, r.now+cut)
				for _, n := range r.nodes {
					dead := r.now + cut - max(v.lost, v.heard[n.id].at)
					v.cut[n.id] = max(v.cut[n.id], r.now+cut+r.between(0, 1+min(dead, MoveAfter)))
				}
			}
		}
		if !twice {
			cutAll(r.between(1, 30_000_000))
			break
		}
		first := r.between(2_000_000, 5_000_000)
		cutAll(first)
		for end := r.now + first + r.between(200_000, 2_000_000); r.now < end; {
			r.step()
		}
		second := r.between(2_000_000, 4_000_000)
		cutAll(second)
		for end := r.now + second + doubtFor; r.now < end; {
			r.step()
			if l := slices.IndexFunc(r.hs, func(h *CtlHost) bool { return h.Control() != nil }); l >= 0 && !r.down[l] && r.rng.IntN(20) == 0 {
				r.asks(l)
			}
		}
	case 0:
		halt(voter, true, r.between(100_000, 8_000_000))
	case 1:
		halt(voter, false, r.between(2_500_000, 12_000_000))
	case 2:
		halt(voter, false, r.between(300_000, 1_500_000))
	case 3:
		for i := range r.voters {
			halt(i, true, r.between(100_000, 2_000_000))
		}
		if r.rng.IntN(2) == 0 {
			for _, n := range r.nodes {
				if n.up {
					r.stops(n, r.between(100_000, 9_000_000))
				}
			}
		}
	case 4:
		cut := r.voters[voter].cut
		cut[node.id] = max(cut[node.id], r.now+r.between(1_000_000, 15_000_000))
	case 5:
		for i, d := range slices.Repeat([]core.Tick{r.between(2_500_000, 12_000_000)}, len(r.voters)) {
			halt(i, false, d)
		}
	default:
		if node.up {
			r.stops(node, r.between(100_000, 12_000_000))
		}
	}
}

// asks has the operator ask voter l, if it leads, for a new pool with no pg_count. A pool it takes is judged and taken back, so that the
// next command sizes one again.
func (r *sizeRun) asks(l int) {
	c := r.hs[l].Control()
	if c == nil || r.down[l] {
		return
	}
	r.request++
	a := Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(1 + r.rng.IntN(3))}}
	if r.blind {
		a.Spec.PGCount = new(chunkstore.PGCountFor(len(c.rec.Disks()), *a.Spec.Replicas))
	}
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, r.request, &a, &m); err != nil {
		r.t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	if an := r.answers()[r.request]; len(an) > 0 {
		if s := an[0].Refused; strings.Contains(s, ErrDrivesPending.Error()) || strings.Contains(s, ErrNodesUnheard.Error()) {
			r.waited++
		}
	}
	if c = r.hs[l].Control(); c == nil || len(c.staged) == 0 {
		return
	}
	got := c.staged[0].Pool.PGCount
	c.staged = c.staged[:0]
	r.made++
	if v := &r.voters[l]; r.now-min(v.found, r.now) < doubtFor && v.found > v.lost {
		if r.regained++; r.hs[l].wait.touched >= chunkstore.DoubtMost {
			r.spent++
		}
	}
	if why := r.missed(l); why != "" && r.bad == "" {
		r.bad = fmt.Sprintf("at %d voter %d made a pool of %d PGs %s", r.now, l, got, why)
	}
	if want := chunkstore.PGCountFor(len(c.rec.Disks()), *a.Spec.Replicas); got != want {
		r.t.Fatalf("at %d voter %d made a pool of %d PGs, where the disks of its record call for %d", r.now, l, got, want)
	}
}

// missed says which drives leader l should have waited for, beside the disks of its record. Those of a node it heard lately in the node's
// present start always. Those of any other node with a disk in the record only while l has yet to lead for node_down_after, or to run for
// as long since it stood still, and never when it heard the node lately, before a stop it cannot know of. Those of any node that runs while l
// started or stood still less than two of a node's reports ago, or until l has heard nodes again for as long as it heard none before, 8.5 s at most.
// A leader whose losses follow each other so closely that its whole wait is spent need only wait for the drives it was told of.
func (r *sizeRun) missed(l int) string {
	v := &r.voters[l]
	disks := r.hs[l].Control().rec.Disks()
	for _, n := range r.nodes {
		missing := 0
		for i := range n.drives {
			if !slices.ContainsFunc(disks, func(d chunkstore.RecordedDisk) bool { return d.Log == n.log(i) }) {
				missing++
			}
		}
		h, ok := v.heard[n.id]
		lately := ok && r.now-h.at < chunkstore.NodeDownAfter
		switch {
		case missing == 0:
		case lately && n.up && h.start == n.start:
			return fmt.Sprintf("without %d drives of node %d, which told it of them %d ms ago", missing, n.id, (r.now-h.at)/1000)
		case r.hs[l].wait.touched >= chunkstore.DoubtMost:
		case n.up && r.now-max(v.began, v.stood) < heardWithin-2*raftshard.TickInterval:
			return fmt.Sprintf("without %d drives of node %d, which runs, %d ms after it started or stood still", missing, n.id, (r.now-max(v.began, v.stood))/1000)
		case n.up && min(v.found, r.now)-min(max(v.lost, h.at), r.now, v.found) > heardWithin+StepInterval &&
			r.now < v.found+min(v.found-min(max(v.lost, h.at), v.found), doubtFor)-StepInterval-2*raftshard.TickInterval && (r.now >= v.found || r.now-v.latest > heardWithin+StepInterval):
			return fmt.Sprintf("without %d drives of node %d, which runs, %d ms after the end of the %d ms for which it heard no node", missing, n.id,
				(int64(r.now)-int64(v.found))/1000, (v.found-v.lost)/1000)
		case !lately && slices.ContainsFunc(disks, func(d chunkstore.RecordedDisk) bool { return d.Node == n.id }) &&
			r.now-max(v.led, v.stood) < chunkstore.NodeDownAfter-2*raftshard.TickInterval:
			return fmt.Sprintf("without %d drives of node %d, which it has not heard from, %d ms into its lead and %d ms after it stood still",
				missing, n.id, (r.now-v.led)/1000, (r.now-v.stood)/1000)
		}
	}
	return ""
}

func newSizeRun(t *testing.T, seed uint64) *sizeRun {
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 553))
	voters := 1 + 2*min(1, rng.IntN(3))
	r := &sizeRun{hostRun: newHostGroupWith(t, voters, ctlLogConfig(), func(r *hostRun) { r.renewing = true }), rng: rng, voters: make([]sizeVoter, voters)}
	for i := range r.voters {
		r.voters[i] = sizeVoter{began: r.now, heard: map[uint32]sizeHeard{}, cut: map[uint32]core.Tick{}, lost: r.now, found: r.now}
	}
	for id := range 3 + r.rng.Uint32N(3) {
		n := &sizeNode{id: id + 2, drives: make([]sizeDrive, 1+r.rng.IntN(3)), next: r.now + r.between(0, 8_000_000)}
		r.nodes = append(r.nodes, n)
	}
	return r
}

func (r *sizeRun) whole() {
	fault, ask := r.now+r.between(1_000_000, 10_000_000), r.now
	for end := r.now + sizeFaults; r.now < end && r.bad == ""; {
		r.step()
		if r.now >= fault {
			r.fault()
			fault = r.now + r.between(200_000, 8_000_000)
		}
		if r.now >= ask {
			for i := range r.hs {
				r.asks(i)
			}
			ask = r.now + r.between(50_000, 600_000)
		}
	}
	if r.bad != "" {
		return
	}
	for end := r.now + sizeQuiet; r.now < end; {
		r.step()
	}
	drives := 0
	for _, n := range r.nodes {
		drives += len(n.drives)
	}
	l := r.controlled()
	if l < 0 {
		r.t.Fatal("no voter leads once the faults are over")
	}
	r.h = r.hs[l]
	an, ok := r.command(l, r.request+1, Admin{Op: AdminPool, Pool: 1})
	// The reports a voter never gets can be those of two nodes of three at once, so the operator asks again for a while.
	for end := r.now + 2*doubtFor; r.now < end && strings.Contains(an.Refused, ErrNodesUnheard.Error()); {
		r.step()
		r.request++
		an, ok = r.command(l, r.request+1, Admin{Op: AdminPool, Pool: 1})
	}
	if !ok || an.Refused != "" || r.pgCount(1) != chunkstore.PGCountFor(drives, 3) {
		r.t.Fatalf("once every drive joined: answered %v, refused %q, %d PGs, where %d drives call for %d", ok, an.Refused, r.pgCount(1), drives, chunkstore.PGCountFor(drives, 3))
	}
}

// Nodes that restart with new drives, voters that die, stand still or lose touch, and an operator who asks each leader for a pool with no
// pg_count: no leader makes one without a drive it was told of, or without waiting for the nodes it should have heard from, but for the
// cases docs/design/pools.md names. Once all is well a pool is made, sized by every drive.
func TestNoPoolIsMadeTooSmallInSilence(t *testing.T) {
	made, waited, regained, spent := 0, 0, 0, 0
	seeds.Run(t, 0, 20, func(seed uint64) {
		r := newSizeRun(t, seed)
		if r.whole(); r.bad != "" {
			t.Fatal(r.bad)
		}
		made, waited, regained, spent = made+r.made, waited+r.waited, regained+r.regained, spent+r.spent
	})
	t.Logf("of the pools made soon after a loss of every node, %d, %d were made as the leader had waited for as long as it may", regained, spent)
	if t.Logf("%d pools made and %d told to wait", made, waited); seeds.Default() && (made < 100 || waited < 100) {
		t.Errorf("%d pools made and %d told to wait, want 100 of each", made, waited)
	}
}

// A leader that waited for nothing, as before it knew of the drives yet to join, fails the run.
func TestAPoolSizedByTheRecordAloneFailsTheRun(t *testing.T) {
	for seed := range uint64(5) {
		r := newSizeRun(t, seed)
		r.blind = true
		if r.whole(); r.bad != "" {
			return
		}
	}
	t.Error("five runs of a leader that waits for nothing passed")
}
