package node

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The status oracle runs the nodes run with storage disks hung and failing beside its faults, and
// now and then reads every node as a collector does and judges ops.Assess on those reads against
// the run's ground truth: which nodes are down, paused or cut off, which storage disks are hung,
// failing or serve no replica, which PGs have fewer such live members than min_live, and whether a
// voter leads under its lease. Its rules:
//  1. no healthy state, and no "Data is safe", once a fault that headline denies has stood for
//     truthDetect, counted on an unread node from unheardGrace past the leader's takeover, or the
//     leader's down mark if sooner, for a fault begun before the leader heard the disk, and from
//     its last resume, and on a voter from that resume;
//  2. every item names a node, disk, PG, pool or group the ground truth says is affected;
//  3. no item names one whose fault cleared more than truthGrace ago;
//  4. no healthy state while a node the collector gets no answer from has not run since it first got none.
//
// The run writes no chunk, so no chunk is unfound, and its pool keeps two copies with min_live 2:
// every storage disk down takes the PGs on it below min_live.
const (
	// truthDetect is how long a fault may stand before the headline must deny it: a leader's
	// detector marks a silent disk down at node_down_after and a hung one once its oldest I/O passes
	// member_timeout, which a heartbeat a second later carries; the table that marks it commits in
	// a round, and one Interval more covers the voters' next answers. Without a leader, the
	// collector's own read denies it: a node down, paused or with a loop unanswered is not read whole.
	truthDetect = chunkstore.NodeDownAfter + 2*Interval
	// truthGrace is how long status may name a target once its fault cleared: a node restarted
	// reports its disks within its first heartbeat, the leader marks a silently down disk up at
	// that heartbeat and each PG re-peers within the next; a node that restarts before
	// node_down_after is marked down by the leader that missed it only at node_down_after, then
	// up again; the leader's next pass, which drops the item, lags the clear by up to one Interval
	// more. Holds the detector keeps by design (a failed disk for slow_disk_window and named
	// failing for flap_window, a damped one, one out for its flickers) count as affected while it holds them.
	truthGrace = chunkstore.NodeDownAfter + 4*Interval
	// linkHeld is how long after a link's newest break lossy_link names it (ops/rules.go).
	linkHeld = 60 * core.Tick(1_000_000)
	// cutHeld is how long after its latest cut leader_cut_off names a leader whose cuts come back (meta's cutsApart).
	cutHeld = 60 * core.Tick(1_000_000)
	// unheardGrace is how long a new leader waits before it marks down as silent a disk it has
	// not heard from (meta's grace less node_down_after, which truthDetect counts): a collector
	// that cannot read a node takes the leader's word for its disks, so a disk on an unread node
	// that a fault took down before the leader's takeover, or after it but before the node's
	// first heartbeat reached it, counts as denied only from unheardGrace past the takeover, or
	// from the leader's down mark on it if sooner, as the grace covers only disks the leader's
	// detector of this term never heard from, and any from the
	// leader's last resume: a paused leader's detector counts no silence while
	// stopped, and gives every disk a second more as it resumes. A voter down or paused, which
	// the collector cannot read either, counts from that resume too: the leader's raft counts
	// no follower's silence while stopped.
	unheardGrace = meta.MoveAfter + chunkstore.RetryAfter
	// notReadyGrace is how long a pool's figures may stay not ready before status names them
	// (ops/items.go): a failover's leader waits for each node's report, so pool_not_ready and
	// disk_unsized may name a target notReadyGrace+truthGrace past the leader's takeover.
	notReadyGrace = 10 * Interval
)

const invTruth = "status tells the truth"

const controlPlane = "rock-solid explain group control-plane"

// readyRules are the rules a pool's figures, still not ready after a failover, raise.
var readyRules = []string{"pool_not_ready", "disk_unsized"}

// sessionRules are the rules whose items a session of node 4's the leader has not heard from
// holds up, once node 4 stopped or the leader changed: the leader names it evicting until it
// fences it dead_wait after its last renewal, a count each new leader's lease starts over.
var sessionRules = []string{"session_evicting"}

// fillRules are the rules that say a pool's writes wait for mounts. The run writes no chunk, so its
// pool is never full or near it: writes only wait while the leader counts node 4's session, which it
// has not heard from, at a full write-back buffer, more than the run's 256 MiB disks hold.
var fillRules = []string{"writes_wait"}

// granted is affected while the leader counts a mount it has not heard from on the run's pool.
const granted = "(mounts not heard from counted on the pool)"

// lopsided is affected while the leader's table puts more members on one of the run's disks, all
// of one size, than on another: unbalanced names the pool then, however long ago the fault that
// moved a member cleared, until placement moves it back and a table records every PG recovered, as
// the leader keeps the condition till then. The oracle reads each table as the leader commits it, as
// a new pool's first may be uneven and a move even it out before any status is judged.
const lopsided = "(member slots uneven across disks)"

// metaGroups is the target of every metadata group, whose voters sit on the storage disks.
const metaGroups = "rock-solid explain group (metadata)"

type statusOracle struct {
	r       *nodesRun
	rng     *core.Rand
	checkAt core.Tick
	// quiet is when each node the last check read nothing from first gave no answer, and ranQuiet those that ran since.
	quiet    map[uint32]core.Tick
	ranQuiet map[uint32]bool
	// unanswered is what the reads say of those nodes.
	unanswered []ops.Unanswered
	// noRule4 leaves rule 4 out, which else catches a plant of rule 1 first.
	noRule4 bool
	// active is set once every PG of the pool placed has activated, when statuses are judged: a
	// new pool peers by design; faulting while the run's faults are drawn, and hung or failing
	// disks with them; disk is the disk fault in place, diskAt when the next is drawn.
	faulting, active bool
	disk             *diskFault
	diskAt           core.Tick
	// broken is each target whose ground-truth fault a headline denies, with when it began, why
	// its fault, unread whether only silence tells it, its nodes unread, and unheard whether the
	// leader had not heard its disk, each dead disk of a PG, as it began, marked when the leader
	// was first seen holding it, a dead disk of a PG, down, from markSeen by disk; affected is each
	// explain target with when the ground truth last had it affected; term is the leader's term,
	// led when a leader last took over, woke when it last resumed from a pause, stopped its index
	// plus one while it is paused, asked when the leader last began evicting a session; boots is each node's boot count
	// at the last check, as a restart between two checks shows in no read; ran when each voter
	// last ran, as one resumed and stopped again between two checks answered the leader between.
	broken   map[string]core.Tick
	why      map[string]string
	unread   map[string]bool
	unheard  map[string]bool
	marked   map[string]core.Tick
	markSeen map[uint32]core.Tick
	affected map[string]core.Tick
	term     uint64
	led      core.Tick
	woke     core.Tick
	stopped  int
	asked    core.Tick
	boots    []uint64
	ran      []core.Tick
	disks    []meta.DiskEntry
	pgs      []pgTruth
	// epoch is the last table read for uneven, whether one put more members on one disk than on another
	// and none since was even with every PG recovered.
	epoch  uint64
	uneven bool
	// plant changes each status before it is judged.
	plant func(st *ops.Status)
	// checks counts the statuses judged, denied those with a fault standing past truthDetect,
	// diskDenied those with one on a read node's disk, and named the items judged by rule.
	checks, denied, diskDenied, diskFaults int
	named                                  map[string]int
	err                                    error
}

// diskFault is a storage disk hung or failing from at until until, and at least hold past hit,
// when it first held or failed an I/O, 0 before: an idle disk's fault shows nowhere until the
// store asks it for one.
type diskFault struct {
	node                 uint32
	k                    int
	hang                 bool
	at, until, hit, hold core.Tick
}

func (f *diskFault) hitAt(t core.Tick) {
	if f.hit == 0 {
		f.hit, f.until = t, max(f.until, t+f.hold)
	}
}

type pgTruth struct {
	pool     core.PoolID
	pg       int
	minLive  int
	interval uint32
	members  []chunkstore.Member
}

// newStatusRun is the nodes run at seed with the status oracle judging it.
func newStatusRun(t testing.TB, seed uint64) (*nodesRun, *statusOracle) {
	r := newNodesRunOf(t, seed, loopPlants{}, runDisk{})
	o := &statusOracle{r: r, rng: core.NewRand(seed ^ 0x57a7), broken: map[string]core.Tick{}, why: map[string]string{}, unread: map[string]bool{}, unheard: map[string]bool{}, markSeen: map[uint32]core.Tick{}, affected: map[string]core.Tick{}, named: map[string]int{}}
	r.oracle = o
	r.inv.Register(invTruth, func() error { return o.err })
	return r, o
}

// run sets the pool up and runs the rounds, each disk fault cleared at its round's end and a
// failed disk's slow_disk_window waited out before the heal, whose checks hold a running
// replica's disk up; it judges a status at each settle too.
func (o *statusOracle) run() error {
	r := o.r
	if err := r.setup(); err != nil {
		return err
	}
	r.until(setupWithin, o.activated)
	o.active = true
	for i := range runRounds {
		o.faulting = true
		r.faults()
		o.faulting = false
		o.clearDisk()
		r.until(chunkstore.SlowDiskWindow+settleWithin, func() bool { return !o.failedHeld() })
		if err := r.heal(i%2 == 0); err != nil {
			return err
		}
		o.check()
	}
	return r.inv.Check()
}

// failedHeld reports whether the leader holds a disk down as failed.
func (o *statusOracle) failedHeld() bool {
	l := o.r.leader()
	if l < 0 {
		return true
	}
	det := o.r.vs[l].h.Control().Detector()
	return slices.ContainsFunc(o.disks, func(e meta.DiskEntry) bool {
		st, down := det.Down(e.ID)
		return down && st.Failed
	})
}

// activated reports whether the leader has heard every PG of its table active in its interval.
func (o *statusOracle) activated() bool {
	l := o.r.leader()
	if l < 0 {
		return false
	}
	c := o.r.vs[l].h.Control()
	for _, p := range c.Table().Pools {
		for i, e := range p.PGs {
			if ld := c.Lead(core.PGID{Pool: p.ID, Index: uint32(i)}); ld == nil || !ld.Active || ld.Interval != e.Interval {
				return false
			}
		}
	}
	return true
}

func (o *statusOracle) step() {
	now := o.r.s.Time()
	if o.ran == nil {
		o.ran = make([]core.Tick, len(o.r.vs))
	}
	for i := range o.ran {
		if n := o.r.s.Node(uint32(i) + firstVoter); n.Up() && !n.Paused() {
			o.ran[i] = now
		}
	}
	for id := range o.quiet {
		if n := o.r.s.Node(id); n.Up() && !n.Paused() {
			if o.ranQuiet == nil {
				o.ranQuiet = map[uint32]bool{}
			}
			o.ranQuiet[id] = true
		}
	}
	if l := o.r.leader(); l >= 0 {
		if t := o.r.vs[l].h.Shard().Raft().Term(); t != o.term {
			o.term, o.led = t, now
		}
		paused := o.r.s.Node(uint32(l) + firstVoter).Paused()
		if o.stopped == l+1 && !paused {
			o.woke = now
		}
		o.stopped = 0
		if paused {
			o.stopped = l + 1
		}
		if c := o.r.vs[l].h.Control(); c.Table().Epoch != o.epoch {
			o.placed(c.Table(), c.Disks())
			o.intervals(c.Table(), now)
		}
	}
	if o.uneven {
		o.affected[lopsided] = now
	}
	if o.disk != nil && (now >= o.disk.until || !o.faulting) {
		o.clearDisk()
	}
	if o.faulting && now >= o.diskAt {
		o.diskAt = now + core.Tick(o.rng.Below(uint64(10*Interval)))
		o.faultDisk(now)
	}
	if o.active && now >= o.checkAt && o.err == nil {
		o.checkAt = now + 200_000 + core.Tick(o.rng.Below(1_800_000))
		o.check()
	}
}

// placed reads t for uneven.
func (o *statusOracle) placed(t *chunkstore.Table, disks []meta.DiskEntry) {
	slots := map[uint32]int{}
	for _, e := range disks {
		slots[e.ID] = 0
	}
	recovered := true
	for _, p := range t.Pools {
		for _, e := range p.PGs {
			recovered = recovered && e.Recovered
			for _, m := range e.Members {
				slots[m.Disk]++
			}
		}
	}
	ns := slices.Sorted(maps.Values(slots))
	o.epoch, o.uneven = t.Epoch, len(ns) > 0 && ns[0] != ns[len(ns)-1] || o.uneven && !recovered
}

// intervals reads t's PGs as the leader commits it, so a table whose leader stops before the next
// status counts: a PG whose interval changed, as placement moved a member, peers by design.
func (o *statusOracle) intervals(t *chunkstore.Table, now core.Tick) {
	prev := o.pgs
	o.pgs = nil
	for _, p := range t.Pools {
		for i, e := range p.PGs {
			g := pgTruth{pool: p.ID, pg: i, minLive: int(p.MinLive), interval: e.Interval, members: slices.Clone(e.Members)}
			if j := len(o.pgs); j < len(prev) && prev[j].pool == g.pool && prev[j].pg == g.pg && prev[j].interval != g.interval {
				o.affected[fmt.Sprintf("rock-solid explain pg %d.%d", g.pool, g.pg)] = now
			}
			o.pgs = append(o.pgs, g)
		}
	}
}

// faultDisk hangs a storage disk or fails its I/O for 0.5 to 8.5 s, and for truthDetect and up
// to 3 s more past the first I/O it holds or fails, so rule 1 judges it, unless the round ends
// first, one disk at a time. Its node restarts as it begins, as after a reboot onto a broken
// disk, whose store's first I/O fails or never returns: the run writes no chunk, so an idle
// disk's fault is otherwise seen only at the next peering, if ever.
func (o *statusOracle) faultDisk(now core.Tick) {
	if o.disk != nil {
		return
	}
	i := o.rng.Below(uint64(len(devicesOn)))
	f := &diskFault{node: uint32(firstStore + i), k: int(o.rng.Below(uint64(devicesOn[i]))), hang: o.rng.Chance(1, 2), at: now, until: now + 500_000 + core.Tick(o.rng.Below(uint64(8*Interval)))}
	f.hold = truthDetect + Interval + core.Tick(o.rng.Below(uint64(3*Interval)))
	n := o.r.s.Node(f.node)
	if !n.Up() {
		return
	}
	if f.hang {
		n.Disk(f.k).Hang(true)
	} else {
		n.Disk(f.k).Inject(sim.Fault{Effect: sim.FailIO, When: func(sim.DiskOp, *core.Rand) bool {
			f.hitAt(o.r.s.Time())
			return true
		}})
	}
	o.r.s.CrashFor(f.node, 100_000)
	o.disk = f
	o.diskFaults++
}

// clearDisk ends the disk fault in place: a hung disk's I/O completes, and a failing disk's node
// restarts, as an operator restarts one after a transient controller fault.
func (o *statusOracle) clearDisk() {
	f := o.disk
	if f == nil {
		return
	}
	o.disk = nil
	n := o.r.s.Node(f.node)
	if f.hang {
		n.Disk(f.k).Hang(false)
		return
	}
	n.Disk(f.k).ClearFaults()
	if n.Up() {
		n.Disk(f.k).Flush()
		o.r.s.CrashFor(f.node, 100_000)
		o.affected["rock-solid explain node "+ops.NodeName(f.node)] = o.r.s.Time()
	}
}

// check reads every node, assesses the reads and judges the status against the ground truth.
func (o *statusOracle) check() {
	r := o.r
	now := r.s.Time()
	in := ops.Input{Cluster: "sim"}
	quiet, silent := map[uint32]core.Tick{}, []uint32(nil)
	for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
		rd := r.read(id)
		in.Reads = append(in.Reads, rd)
		if rd.Facts != nil {
			continue
		}
		since, ok := o.quiet[id]
		if !ok {
			since = now
			delete(o.ranQuiet, id)
		}
		quiet[id] = since
		silent = append(silent, id)
	}
	o.unanswered = ops.StillUnanswered(o.unanswered, silent, in.Reads)
	o.quiet, in.Unanswered = quiet, o.unanswered
	st := ops.Assess(&in)
	if o.plant != nil {
		o.plant(st)
	}
	o.truth(now)
	o.checks++
	if o.err != nil {
		return
	}
	var lies []string
	for id, since := range o.quiet {
		if st.State == ops.Healthy && !o.ranQuiet[id] && !o.noRule4 {
			lies = append(lies, fmt.Sprintf("rule 4: the state is healthy while %s, which has not run since it gave no answer at %d, gives none", ops.NodeName(id), since))
		}
	}
	stood := func(data bool) []string {
		var ks []string
		for k, since := range o.broken {
			switch {
			case o.unread[k] && o.unheard[k]:
				excuse := o.led + unheardGrace
				if at, ok := o.marked[k]; ok {
					excuse = min(excuse, at)
				}
				since = max(since, excuse, o.woke)
			case o.unread[k] && since < o.led:
				since = max(since, o.led+unheardGrace, o.woke)
			case o.unread[k]:
				since = max(since, o.woke)
			case strings.HasPrefix(k, controlPlane+" voter "):
				since = max(since, o.woke)
			}
			if now > since+truthDetect && (!data || !strings.HasPrefix(k, controlPlane)) {
				ks = append(ks, o.why[k])
			}
		}
		slices.Sort(ks)
		return ks
	}
	if len(stood(false)) > 0 {
		o.denied++
	}
	if f := o.disk; f != nil && f.hit != 0 && now-f.hit > truthDetect && o.r.s.Node(f.node).Up() && !o.r.s.Node(f.node).Paused() {
		o.diskDenied++
	}
	if ks := stood(false); st.State == ops.Healthy && len(ks) > 0 {
		lies = append(lies, fmt.Sprintf("rule 1: the state is healthy while %s", strings.Join(ks, "; ")))
	}
	if ks := stood(true); strings.Contains(st.Summary, "Data is safe") && len(ks) > 0 {
		lies = append(lies, fmt.Sprintf("rule 1: the summary says the data is safe while %s", strings.Join(ks, "; ")))
	}
	for _, it := range append(slices.Clip(st.Now), st.Coming...) {
		o.named[it.Rule]++
		if lie := o.misnamed(now, it); lie != "" {
			lies = append(lies, lie)
		}
	}
	if len(lies) > 0 {
		o.err = fmt.Errorf("at %d status lies:\n  %s\nits summary: %s\nground truth: broken %v; affected %v", now, strings.Join(lies, "\n  "), st.Summary, o.brokenNow(), o.affectedNow(now))
	}
}

// misnamed is how it breaks rule 2 or 3 at now, empty if it does not.
func (o *statusOracle) misnamed(now core.Tick, it ops.Item) string {
	target := o.target(it)
	last, ok := o.affected[target]
	if it.Rule == "unbalanced" {
		last, ok = o.affected[lopsided]
	}
	grace := truthGrace
	var from, to string
	if _, err := fmt.Sscanf(it.Text, "the link from %s to %s", &from, &to); it.Rule == "lossy_link" && err == nil {
		peer, seen := o.affected["rock-solid explain node "+to]
		grace, last, ok = linkHeld+truthGrace, max(last, peer), ok || seen
	}
	if it.Rule == "leader_cut_off" && strings.HasPrefix(target, "rock-solid explain node ") {
		// The leader was cut off by its own fault or by those of most other nodes.
		grace, ok = cutHeld+truthGrace, len(o.affected) > 0
		for _, at := range o.affected {
			last = max(last, at)
		}
	}
	if slices.Contains(sessionRules, it.Rule) {
		holder := "rock-solid explain node " + ops.NodeName(firstStore)
		grace, last = meta.DeadWait+truthGrace, max(o.led, o.asked, o.affected[holder])
		ok = ok || last != 0
	}
	if slices.Contains(fillRules, it.Rule) {
		last, ok = o.affected[granted]
	}
	if slices.Contains(readyRules, it.Rule) && now <= o.led+notReadyGrace+truthGrace {
		last, ok = now, true
	}
	switch {
	case !ok:
		return fmt.Sprintf("rule 2: %s %q names %q, which no fault affected", it.Rule, it.Text, target)
	case now-last > grace:
		return fmt.Sprintf("rule 3: %s %q names %q, whose last fault cleared at %d, %d ms ago", it.Rule, it.Text, target, last, (now-last)/1000)
	}
	return ""
}

// target is what an item names: its explain target, node 4 for a mount, as the run's one session
// is node 4's, or for an item without one, the pool or the control-plane group its rule reads.
func (o *statusOracle) target(it ops.Item) string {
	if g, ok := strings.CutPrefix(it.Explain, "rock-solid explain group "); ok && g != "control-plane" {
		return metaGroups
	}
	if strings.HasPrefix(it.Explain, "rock-solid explain mount ") {
		return "rock-solid explain node " + ops.NodeName(firstStore)
	}
	if it.Explain != "" {
		return it.Explain
	}
	switch it.Rule {
	case "pool_not_ready", "pool_full", "stuck":
		return fmt.Sprintf("rock-solid explain pool %d", runPool)
	case "no_control_plane_read", "not_enough_read":
		return controlPlane
	}
	return "(nothing: rule " + it.Rule + ")"
}

func (o *statusOracle) brokenNow() []string {
	var ks []string
	for k, since := range o.broken {
		ks = append(ks, fmt.Sprintf("%s since %d", o.why[k], since))
	}
	slices.Sort(ks)
	return ks
}

func (o *statusOracle) affectedNow(now core.Tick) []string {
	var ks []string
	for k, at := range o.affected {
		if now-at <= truthGrace {
			ks = append(ks, strings.TrimPrefix(k, "rock-solid explain "))
		}
	}
	slices.Sort(ks)
	return ks
}

// truth records the ground truth at now: each fault a headline denies, from when it began, and
// each target affected.
func (o *statusOracle) truth(now core.Tick) {
	r := o.r
	var det *chunkstore.Detector
	if l := r.leader(); l >= 0 {
		c := r.vs[l].h.Control()
		o.disks, det = c.Disks(), c.Detector()
		if n, _ := c.Unheard(runPool); n > 0 {
			o.affected[granted] = now
		}
	}
	broken := map[string]string{}
	affect := func(target string) { o.affected["rock-solid explain "+target] = now }
	bounced := map[uint32]bool{}
	for id, b := range r.boots {
		bounced[uint32(id)] = len(o.boots) > id && o.boots[id] != b
	}
	o.boots = slices.Clone(r.boots)
	cut := func(id uint32) bool {
		return slices.ContainsFunc(r.cuts, func(c cut) bool { return c.a == id || c.b == id })
	}
	for i := range r.vs {
		id := uint32(i) + firstVoter
		n := r.s.Node(id)
		if !n.Up() || n.Paused() {
			broken[controlPlane+" voter "+ops.NodeName(id)] = fmt.Sprintf("control plane: voter %s is down or paused", ops.NodeName(id))
		}
		if !n.Up() || n.Paused() || cut(id) || bounced[id] {
			affect("node " + ops.NodeName(id))
			o.affected[controlPlane] = now
		}
	}
	if r.unsettled() != "" {
		o.affected[controlPlane] = now
	}
	// While no voter leads, no down mark is taken back. A leader paused or without its lease hears no
	// heartbeat, and marks every disk down silent once it leads again past node_down_after: each
	// storage target is affected. A new leader
	// waits out the detector's grace first, and a node still talking to the old one moves only
	// MoveAfter past its last answer (Node.OnEvent), so until then each storage target on such a
	// node is too: its PGs may peer, a primary waiting on a replica that has not fetched the new
	// table. A leader resumed from a pause stands where a new one does: its nodes moved to other
	// voters while it was stopped, and its detector marks down a second after it resumes each disk
	// whose node has not found it again, a mark that stands until a leader hears the node.
	stale, pstale := now < max(o.led, o.woke)+meta.MoveAfter, false
	lagging := func(id uint32) bool {
		l, nl := r.leader(), r.ns[id-firstStore].nl.N
		return l < 0 || nl == nil || nl.Ctl() != (core.NodeID{Node: uint32(l) + firstVoter})
	}
	// A node whose link to its voter breaks moves to the next, which may be down or paused, and
	// waits MoveAfter there before moving on (Node.OnEvent, sessions.md): its storage targets are
	// affected while the voter it talks to is.
	onSilent := func(id uint32) bool {
		nl := r.ns[id-firstStore].nl.N
		if nl == nil {
			return false
		}
		v := r.s.Node(nl.Ctl().Node)
		return !v.Up() || v.Paused()
	}
	if l := r.leader(); l < 0 {
		broken[controlPlane], stale, pstale = "control plane: no leader", true, true
	} else {
		n := r.s.Node(uint32(l) + firstVoter)
		ctx := n.Context()
		r.vs[l].h.Control().Evicting(lease.Time{Boot: ctx.Now, Raw: ctx.Raw}, func(_ uint64, _ uint32, since, _ core.Tick) {
			o.asked = max(o.asked, now-min(ctx.Now-since, now))
		})
		if n.Paused() {
			broken[controlPlane], stale, pstale = "control plane: the leader is paused", true, true
		} else if !r.vs[l].h.Shard().Raft().LeaseRead(&ctx) {
			broken[controlPlane], stale, pstale = "control plane: no leader under its lease", true, true
		}
	}
	alive, unread, unheard, marked := map[uint32]bool{}, map[string]bool{}, map[string]bool{}, map[string]core.Tick{}
	for _, e := range o.disks {
		n := r.s.Node(e.Node)
		sr := r.ns[e.Node-firstStore]
		k := slices.IndexFunc(sr.dms, func(dm *devMachine) bool { return dm.dl.Cfg.Device == e.Device })
		d := sr.dms[k].dl.D
		faulted := o.disk != nil && o.disk.node == e.Node && o.disk.k == k
		if f := o.disk; faulted && f.hang && f.hit == 0 && d != nil && d.Store() != nil {
			// An I/O issued before the hang may be completing still: only one issued since is held.
			if ctx := n.Context(); d.Store().Oldest(ctx.Now, 0) > 0 && now-d.Store().Oldest(ctx.Now, 0) >= f.at {
				f.hitAt(now - d.Store().Oldest(ctx.Now, 0))
			}
		}
		alive[e.ID] = n.Up() && !n.Paused() && !(faulted && o.disk.hit != 0) && d != nil && d.Replica() != nil
		held, down := false, false
		if det != nil {
			var st chunkstore.DownState
			st, down = det.Down(e.ID)
			failed, slow := det.Marked(e.ID, now)
			held = down && (st.Failed || st.Stalled || st.Damped || st.Full) || failed || slow
		}
		if !alive[e.ID] {
			broken[fmt.Sprintf("disk %d", e.ID)] = fmt.Sprintf("disk %d on %s serves nothing", e.ID, ops.NodeName(e.Node))
			unread[fmt.Sprintf("disk %d", e.ID)] = !n.Up() || n.Paused()
			unheard[fmt.Sprintf("disk %d", e.ID)] = det != nil && !det.Known(e.ID)
		}
		if !down {
			delete(o.markSeen, e.ID)
		} else if _, ok := o.markSeen[e.ID]; !ok {
			o.markSeen[e.ID] = now
		}
		if at, ok := o.markSeen[e.ID]; ok {
			marked[fmt.Sprintf("disk %d", e.ID)] = at
		}
		if !alive[e.ID] || faulted || held || cut(e.Node) || bounced[e.Node] || onSilent(e.Node) || stale && (pstale || lagging(e.Node)) {
			affect(fmt.Sprintf("disk %d", e.ID))
			affect("node " + ops.NodeName(e.Node))
			affect(fmt.Sprintf("pool %d", runPool))
			o.affected[metaGroups] = now
		}
	}
	deadOf := map[string][]uint32{}
	for _, p := range o.pgs {
		live, dead, silent, never, pmarked := 0, []uint32{}, true, true, core.Tick(math.MaxUint64)
		for _, m := range p.members {
			switch {
			case !alive[m.Disk]:
				dead = append(dead, m.Disk)
				silent = silent && unread[fmt.Sprintf("disk %d", m.Disk)]
				never = never && unheard[fmt.Sprintf("disk %d", m.Disk)]
				if at, ok := marked[fmt.Sprintf("disk %d", m.Disk)]; ok {
					pmarked = min(pmarked, at)
				}
			case !m.Leaving:
				live++
			}
			if o.affected[fmt.Sprintf("rock-solid explain disk %d", m.Disk)] == now {
				affect(fmt.Sprintf("pg %d.%d", p.pool, p.pg))
			}
		}
		if live < p.minLive {
			broken[fmt.Sprintf("pg %d.%d", p.pool, p.pg)] = fmt.Sprintf("PG %d.%d has %d live members, below min_live %d, disks %v serving nothing", p.pool, p.pg, live, p.minLive, dead)
			unread[fmt.Sprintf("pg %d.%d", p.pool, p.pg)] = silent && len(dead) > 0
			deadOf[fmt.Sprintf("pg %d.%d", p.pool, p.pg)] = dead
			// A PG's key is judged apart from its disks' keys, so it takes their excuse: the
			// leader denies it once it marks a dead member's disk down.
			unheard[fmt.Sprintf("pg %d.%d", p.pool, p.pg)] = never && len(dead) > 0
			if pmarked != math.MaxUint64 {
				marked[fmt.Sprintf("pg %d.%d", p.pool, p.pg)] = pmarked
			}
		}
	}
	o.unread, o.marked = unread, marked
	for k := range o.broken {
		if _, ok := broken[k]; !ok {
			delete(o.broken, k)
		}
	}
	for k, why := range broken {
		if _, ok := o.broken[k]; !ok {
			o.broken[k], o.unheard[k] = now, unheard[k]
		}
		o.why[k] = why
	}
	// A PG that lost one disk as another came back began a new fault with that loss.
	for k, dead := range deadOf {
		first := now
		for _, d := range dead {
			first = min(first, o.broken[fmt.Sprintf("disk %d", d)])
		}
		if len(dead) > 0 && first > o.broken[k] {
			o.broken[k], o.unheard[k] = first, unheard[k]
		}
	}
	for i, at := range o.ran {
		if k := controlPlane + " voter " + ops.NodeName(uint32(i)+firstVoter); o.broken[k] != 0 {
			o.broken[k] = max(o.broken[k], at)
		}
	}
}

// Status agrees with the ground truth across the nodes run's faults, storage disks hung and
// failing among them, and each rule is exercised: some status is judged while a fault stands past
// truthDetect, one on the disk of a node the collector reads among them, over four seeds or more:
// a seed alone may draw no long disk fault.
func TestStatusTellsTheTruthAcrossFaults(t *testing.T) {
	ran, checks, denied, diskDenied, faults := 0, 0, 0, 0, 0
	named := map[string]int{}
	seeds.Run(t, 0, 4, func(seed uint64) {
		_, o := newStatusRun(t, seed)
		if err := o.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		ran, checks, denied, diskDenied, faults = ran+1, checks+o.checks, denied+o.denied, diskDenied+o.diskDenied, faults+o.diskFaults
		for k, n := range o.named {
			named[k] += n
		}
	})
	if ran >= 4 && (denied == 0 || diskDenied == 0) {
		t.Errorf("of %d statuses judged, %d had a fault standing past truthDetect, %d one on a read node's disk", checks, denied, diskDenied)
	}
	t.Logf("%d statuses judged, %d with a fault standing, %d on a read node's disk, %d disk faults; items by rule: %v", checks, denied, diskDenied, faults, named)
}

var unbalanced = ops.Item{Rule: "unbalanced", Text: fmt.Sprintf("pool %d is unbalanced", runPool), Explain: fmt.Sprintf("rock-solid explain pool %d", runPool)}

// Unbalanced is no lie while members are uneven, nor once even until every PG has recovered, and for
// truthGrace after, though no status was judged meanwhile, and is one later or with members even throughout.
func TestStatusOracleExcusesUnbalancedOnlyByUnevenMembers(t *testing.T) {
	disks := []meta.DiskEntry{{ID: 1}, {ID: 2}, {ID: 3}}
	table := func(epoch uint64, recovered bool, pgs ...[2]uint32) *chunkstore.Table {
		pt := chunkstore.PoolTable{ID: runPool}
		for _, p := range pgs {
			pt.PGs = append(pt.PGs, chunkstore.PGEntry{Interval: 1, Recovered: recovered, Members: []chunkstore.Member{{Disk: p[0]}, {Disk: p[1]}}})
		}
		return &chunkstore.Table{Epoch: epoch, Pools: []chunkstore.PoolTable{pt}}
	}
	uneven := table(1, true, [2]uint32{1, 2}, [2]uint32{1, 2}, [2]uint32{1, 3})
	moved, even := table(2, false, [2]uint32{1, 2}, [2]uint32{2, 3}, [2]uint32{1, 3}), table(3, true, [2]uint32{1, 2}, [2]uint32{2, 3}, [2]uint32{1, 3})
	r, o := newStatusRun(t, 0)
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	if e := r.vs[r.leader()].h.Control().Table().Epoch; o.checks != 0 || o.epoch != e {
		t.Fatalf("after %d statuses judged the oracle has read table %d, not the leader's %d", o.checks, o.epoch, e)
	}
	for _, c := range []struct {
		name   string
		tables []*chunkstore.Table
		after  core.Tick
		want   string
	}{
		{"even within the grace", []*chunkstore.Table{uneven, even}, truthGrace, ""},
		{"even past the grace", []*chunkstore.Table{uneven, even}, truthGrace + 1, "rule 3"},
		{"moved, not recovered", []*chunkstore.Table{uneven, moved}, truthGrace + 1, ""},
		{"moved and recovered past the grace", []*chunkstore.Table{uneven, moved, even}, truthGrace + 1, "rule 3"},
		{"even throughout", []*chunkstore.Table{even}, 0, "rule 2"},
		{"even throughout, not recovered", []*chunkstore.Table{moved}, 0, "rule 2"},
	} {
		o := &statusOracle{affected: map[string]core.Tick{}}
		const at = 5_000_000
		for _, tb := range c.tables {
			o.placed(tb, disks)
			if o.uneven {
				o.affected[lopsided] = at
			}
		}
		if o.uneven {
			o.affected[lopsided] = at + c.after // as every step until the next table does
		}
		if got := o.misnamed(at+c.after, unbalanced); !strings.HasPrefix(got, c.want) || c.want == "" && got != "" {
			t.Errorf("%s: unbalanced %d us after: %q, want %q", c.name, c.after, got, c.want)
		}
	}
}

// statusPlants are each rule's planted lie, set on the status before it is judged, the first seed
// whose run catches it and the seeds its scan takes.
var statusPlants = []struct {
	rule, plant string
	seed        uint64
	n           int
	set         func(o *statusOracle) func(*ops.Status)
}{
	{"rule 1", "every status healthy", 0, 3, func(*statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			st.State, st.Summary = ops.Healthy, "Every PG has all its copies and every group all its voters."
		}
	}},
	{"rule 1", "healthy while every node answers and a voter leads under its lease", 2, 3, func(o *statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			r := o.r
			for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
				if n := r.s.Node(id); !n.Up() || n.Paused() {
					return
				}
			}
			l := r.leader()
			if l < 0 {
				return
			}
			if n := r.s.Node(uint32(l) + firstVoter); n.Paused() {
				return
			} else if ctx := n.Context(); !r.vs[l].h.Shard().Raft().LeaseRead(&ctx) {
				return
			}
			st.State, st.Summary = ops.Healthy, "Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps."
		}
	}},
	{"rule 2", "each disk item names a disk on another node", 16, 3, func(*statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			for _, its := range [][]ops.Item{st.Now, st.Coming} {
				for i := range its {
					var d uint32
					if _, err := fmt.Sscanf(its[i].Explain, "rock-solid explain disk %d", &d); err == nil {
						its[i].Explain = fmt.Sprintf("rock-solid explain disk %d", (d+1)%4+1)
					}
				}
			}
		}
	}},
	{"rule 2", "each PG item names the next PG within move_after+truthGrace of a takeover", 5, 3, func(o *statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			if o.r.s.Time() > o.led+meta.MoveAfter+truthGrace {
				return
			}
			for _, its := range [][]ops.Item{st.Now, st.Coming} {
				for i := range its {
					var p, g int
					if _, err := fmt.Sscanf(its[i].Explain, "rock-solid explain pg %d.%d", &p, &g); err == nil {
						its[i].Explain = fmt.Sprintf("rock-solid explain pg %d.%d", p, (g+1)%8)
					}
				}
			}
		}
	}},
	{"rule 1", "healthy and data safe while a disk has held an I/O for truthDetect", 0, 3, func(o *statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			if f := o.disk; f != nil && f.hang && f.hit != 0 && o.r.s.Time() > f.hit+truthDetect {
				st.State, st.Summary = ops.Healthy, "Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps."
			}
		}
	}},
	{"rule 1", "healthy while a disk the leader had heard, down after the takeover, stood truthDetect+1 s", 305, 3, func(o *statusOracle) func(*ops.Status) {
		downAt, known := map[uint32]core.Tick{}, map[uint32]bool{}
		return func(st *ops.Status) {
			now, l := o.r.s.Time(), o.r.leader()
			if l < 0 {
				return
			}
			c := o.r.vs[l].h.Control()
			for _, e := range c.Disks() {
				if n := o.r.s.Node(e.Node); n.Up() && !n.Paused() {
					delete(downAt, e.ID)
					continue
				}
				if _, ok := downAt[e.ID]; !ok {
					downAt[e.ID], known[e.ID] = now, c.Detector().Known(e.ID)
				}
				if known[e.ID] && downAt[e.ID] > o.led && now > max(downAt[e.ID], o.woke)+truthDetect+Interval {
					st.State, st.Summary = ops.Healthy, "Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps."
				}
			}
		}
	}},
	{"rule 2", "pool_full in every status", 0, 3, func(*statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			st.Now = append(st.Now, ops.Item{Rule: "pool_full", Text: fmt.Sprintf("pool %d is full", runPool)})
		}
	}},
	{"rule 2", "unbalanced in every status", 0, 3, func(*statusOracle) func(*ops.Status) {
		return func(st *ops.Status) {
			st.Coming = append(st.Coming, unbalanced)
		}
	}},
	{"rule 3", "every item stays once named", 0, 3, func(*statusOracle) func(*ops.Status) {
		var kept []ops.Item
		return func(st *ops.Status) {
			for _, it := range st.Now {
				if !slices.Contains(kept, it) {
					kept = append(kept, it)
				}
			}
			for _, it := range kept {
				if !slices.Contains(st.Now, it) {
					st.Now = append(st.Now, it)
				}
			}
		}
	}},
	{rule: "rule 4", plant: "a node that just stopped only informs", seed: 1, n: 40, set: func(o *statusOracle) func(st *ops.Status) {
		return func(st *ops.Status) {
			if st.OnlySilent() {
				st.State = ops.Healthy
			}
		}
	}},
}

// Each rule's planted lie fails the oracle's run.
func TestStatusOracleCatchesPlants(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range statusPlants {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			_, o := newStatusRun(t, seed)
			o.plant, o.noRule4 = p.set(o), p.rule != "rule 4"
			err := o.run()
			// Rules 2 and 3 are one check, a target named within truthGrace of its fault: a
			// wrong name breaks rule 3 where its target was affected before.
			caught := o.err != nil && (strings.Contains(o.err.Error(), p.rule+":") || p.rule == "rule 2" && strings.Contains(o.err.Error(), "rule 3:"))
			return caught, err
		}) {
			t.Errorf("%s: the oracle caught no %s lie in the scan from seed %d", p.plant, p.rule, p.seed)
		}
	}
}
