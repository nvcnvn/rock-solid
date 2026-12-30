package sim

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/salt"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Machine is a sans-IO state machine the scheduler drives on one loop of a node.
type Machine interface {
	OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action
}

// MachineFunc adapts a function, such as a wrapper over a machine with its own output type, to Machine.
type MachineFunc func(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action

// OnEvent calls f.
func (f MachineFunc) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	return f(ctx, ev, out)
}

// Rounder is a Machine whose disk writes and flushes belong to numbered rounds, which their trace records carry.
type Rounder interface {
	Round(a *core.Action) uint64
}

// Actor is a client, worker job or event loop the scheduler steps on behalf of one loop, interleaved with the machines' events.
type Actor interface {
	// Ready reports whether the actor has an operation to take now.
	Ready() bool
	// Next takes the actor's next operation, appending the actions its loop's machine emits for it.
	Next(ctx *core.Context, out []core.Action) []core.Action
}

// Sleeper is an Actor that becomes ready by itself at a time on its node's CLOCK_BOOTTIME, as an event loop does at its earliest timer, so the scheduler moves time there when nothing else is due.
type Sleeper interface {
	Wake() (core.Tick, bool)
}

// Boot starts a node's machines and actors, at its first start and at every restart.
type Boot func(n *Node)

// Clock is where a node's CLOCK_BOOTTIME and CLOCK_MONOTONIC_RAW readings start, in ticks.
type Clock struct {
	Now core.Tick
	Raw core.Tick
}

// DefaultClock starts Now at 1,000 and Raw at 1,226, so a machine that mixes the clocks up reads the wrong one.
var DefaultClock = Clock{Now: 1000, Raw: 1226}

const (
	second = core.Tick(1_000_000)
	// Heartbeat is the least time a rebooted node stays down.
	Heartbeat = second
	// rateWindow is how long a node's clocks run before its raw rate may step, so that holders have bounded it first.
	rateWindow = 10 * second
	maxPause   = 5 * second
	maxDrift   = clock.Unit / 25
	// rebootDrift is the most a reboot changes the raw rate by.
	rebootDrift = clock.Unit / 50
	// maxStep is lease_drift / 2 at the default lease_drift of 1%.
	maxStep    = clock.Unit / 200
	maxSlew    = 226_000_000
	chronySlew = 83_333_333
)

// Settings are the scheduler's tunables; each chance is num/den, and a den of 0 means never.
type Settings struct {
	PoolBytes int
	// LinkQueue is the bytes of the sender's pool one end may have on their way on a connection, at which its next send
	// breaks it as the TCP driver's maxQueued does; 0 for no limit.
	LinkQueue int
	PoolLive  int
	// PoolReserve is the bytes each node's pool holds past PoolBytes that only AllocReserved hands out.
	PoolReserve int
	// PoolCleaning is the bytes past those that only AllocCleaning hands out.
	PoolCleaning int
	// PoolOn raises a node's PoolBytes, by node ID.
	PoolOn map[uint32]int
	// Pools gives a node a pool of its own size in place of all of these, by node ID.
	Pools map[uint32]PoolSize
	// NetDelay is every message's least delay and NetJitter the most a seeded draw adds per message.
	NetDelay  core.Tick
	NetJitter core.Tick
	// SlowIn has one message in so many take up to SlowBy longer, which holds back those behind it on its connection
	// alone; 0 for none.
	SlowIn uint64
	SlowBy core.Tick
	// Drop loses a message and breaks its connection; Dup delivers a message twice in a row.
	DropNum uint64
	DropDen uint64
	DupNum  uint64
	DupDen  uint64
	// FailAfter is the most a broken connection takes to fail with PeerLost at both ends; 0 means it
	// never does, so a pair whose connection a drop or partition broke stays cut, Heal or not, and the
	// buffers sent on it stay held, until one end restarts.
	FailAfter core.Tick
	StaleNum  uint64
	StaleDen  uint64
	// Each step, with these chances, a node crashes, reboots or pauses, a partition is cut or healed, or a node's slew or raw rate changes.
	CrashNum     uint64
	CrashDen     uint64
	RebootNum    uint64
	RebootDen    uint64
	PauseNum     uint64
	PauseDen     uint64
	PartitionNum uint64
	PartitionDen uint64
	// With ClockDen above 0 every node's raw clock also runs within ±4% of real time.
	ClockNum uint64
	ClockDen uint64
	// Use is the TCP driver's Config.Use: a message that finds only room kept from it waits on its link with those behind it, and breaks it after useWait.
	Use func(inline []byte) core.BufUse
	// KeepFree is what each node's pool keeps from clients' writes and from members' copies (core.Pool.KeepFree).
	KeepFree [2]int
	// MsgType names a message in the trace, read from the pool its buffer is in; nil names it by its first byte.
	MsgType func(pool core.BufPool, m *core.Msg) uint64
	// RebootInstantly plants a reboot that takes no time, for a run that must catch it.
	RebootInstantly bool
	// ReadsFirst plants a loop that, in its first pass after a pause, handles the messages it marks before the others, for a run that must catch it.
	ReadsFirst func(m *core.Msg) bool
}

// DefaultSettings are a 4 MiB pool per node, 50 µs network delay, connections that fail within 1 ms of breaking, no faults, and a stale Timer for one replaced or fired timer in 8.
func DefaultSettings() Settings {
	return Settings{PoolBytes: 4 << 20, LinkQueue: 32 << 20, NetDelay: 50, FailAfter: 1000, StaleNum: 1, StaleDen: 8}
}

// DupOdds is the odds against a run's seed that DrawDups draws duplicating messages.
const DupOdds = 3

// DrawDups has a run, in one seed of DupOdds, deliver one message in 50 twice, as a client's resend
// that the transport never dedupes does; it draws from core.NewRand(draw), a source of its own, so a
// seed that draws none keeps its schedule, and a run picks draw so the seeds it pins draw none.
func (s *Settings) DrawDups(draw uint64) bool {
	if !core.NewRand(draw).Chance(1, DupOdds) {
		return false
	}
	s.DupNum, s.DupDen = 1, 50
	return true
}

// SlewClocks draws the seeded runs' clock faults, one step in 2000: a node's time daemon slews CLOCK_BOOTTIME by up to ±22.6% of its raw clock, or its raw rate steps once a boot, each raw clock running within ±4% of real time.
func (s *Settings) SlewClocks() { s.ClockNum, s.ClockDen = 1, 2000 }

// ChoiceKind is what a step does.
type ChoiceKind uint8

// Choice kinds.
const (
	ChooseDisk ChoiceKind = iota + 1
	ChooseDeliver
	ChooseTimer
	ChooseActor
	ChooseRestart
	ChoosePeerLost
	ChooseResume
)

// Choice is one step the scheduler could take now: a disk action's completion, a message delivery, a due timer, an actor's operation, a connection failure reaching one end, or a node's restart or resume.
type Choice struct {
	Kind   ChoiceKind
	Node   uint32
	Loop   uint32
	From   core.NodeID
	Action core.Action
	Stale  bool
	ref    int
}

// Scheduler runs simulated nodes, their disks, actors and messages in one goroutine from one seed, in simulated time.
type Scheduler struct {
	seed     uint64
	set      Settings
	root     *core.Rand
	rand     *core.Rand
	now      core.Tick
	nodes    []*Node
	items    []item
	conns    []conn
	connID   uint64
	cuts     []link
	queues   []link
	late     lateCopies
	choices  []Choice
	out      []core.Action
	trace    []byte
	steps    uint64
	contract error
	full     int
	history  *History
	faults   *Tape
	onDup    func(from core.NodeID, m *core.Msg)
}

// OnDup has f see each message the network sends twice as it sends the copy, with the node and loop that sent it.
func (s *Scheduler) OnDup(f func(from core.NodeID, m *core.Msg)) { s.onDup = f }

type item struct {
	kind    ChoiceKind
	node    uint32
	loop    uint32
	act     core.Action
	issued  core.Tick
	at      core.Tick
	disk    *Disk
	linked  bool
	link    core.IOID
	failed  bool
	stale   bool
	from    core.NodeID
	fromGen uint64
	conn    uint64
	data    []byte
	// msgType names the message in the trace, read once at its send, while its buffer was the sender's.
	msgType uint64
	// reserve is set on a recovery's image (core.Action.Reserve), which the receiver takes into its
	// pool's reserve.
	reserve bool
	held    core.Tick // when the message first found only room kept from it, 0 for never
	// late is set on a late copy (LateCopies), on no connection.
	late bool
}

// Node is one simulated node: its clocks, disks and buffer pool, and the loops and actors of its current incarnation.
type Node struct {
	s        *Scheduler
	id       uint32
	rand     *core.Rand
	boot     Boot
	clock    *clock.Model
	clockAt  core.Tick
	stepped  bool
	rebooted bool
	up       bool
	until    core.Tick
	paused   bool
	lossy    bool
	unlisted bool
	// unlistedLoops are the loops no other node holds the address of, as Unlist makes the node.
	unlistedLoops map[uint32]bool
	gen           uint64
	pool          *Pool
	// received is the buffers messages brought this incarnation's pool, some freed since.
	received []core.IOBuf
	disks    []*Disk
	loops    []loop
	passes   []uint64
	actors   []actor
	msgType  func(m *core.Msg) uint64
	// pausedAt is CLOCK_BOOTTIME as the node's latest pause began, stood as its latest pause of at
	// least core.StopAfter on that clock ended, which its loops' contexts carry as Stood.
	pausedAt, stood core.Tick
}

type loop struct {
	m    Machine
	disk *Disk
	last core.Clocks
	spent
}

type actor struct {
	loop uint32
	a    Actor
}

// New makes a scheduler whose source and every node's are forked from seed's, the scheduler's first.
func New(seed uint64, set Settings) *Scheduler {
	if set.PoolBytes <= 0 {
		panic(fmt.Sprintf("sim: pool of %d bytes", set.PoolBytes))
	}
	root := core.NewRand(seed)
	return &Scheduler{seed: seed, set: set, root: root, rand: core.NewRand(Salted(root.Uint64()))}
}

// Salted is the seed of a source that picks a run's steps, another under each -seeds.salt; a run that takes its
// steps itself, not through a Scheduler, seeds its source with it. What a test draws once from its seed alone,
// such as which faults a run has, needs none.
func Salted(seed uint64) uint64 { return salt.Seed(seed) }

// DiskSpec is a disk a node is made with, which outlives its crashes; its seed is drawn from the node's source in place of Settings.Seed.
type DiskSpec struct {
	Blocks   uint64
	Settings DiskSettings
}

// AddNode adds a node with the next ID, forking its source from the run's, makes its disks and boots it; with clock faults on, its raw rate is drawn from the scheduler's source.
func (s *Scheduler) AddNode(c Clock, disks []DiskSpec, boot Boot) *Node {
	rate := uint64(clock.Unit)
	if s.set.ClockDen > 0 {
		rate = clock.Unit - maxDrift + s.rand.Below(2*maxDrift+1)
	}
	n := &Node{s: s, id: uint32(len(s.nodes)), rand: s.root.Fork(), boot: boot, clockAt: s.now}
	n.clock = clock.New(s.now, core.Clocks{Boot: c.Now, Raw: c.Raw, Mono: c.Now}, rate)
	if s.set.MsgType != nil {
		n.msgType = func(m *core.Msg) uint64 { return s.set.MsgType(n.pool, m) }
	}
	s.nodes = append(s.nodes, n)
	for _, d := range disks {
		set := d.Settings
		set.Seed = n.rand.Uint64()
		n.disks = append(n.disks, NewDiskWith(d.Blocks, set))
	}
	n.start()
	return n
}

// Node returns node id.
func (s *Scheduler) Node(id uint32) *Node { return s.nodes[id] }

// Seed is the seed the scheduler was made from.
func (s *Scheduler) Seed() uint64 { return s.seed }

// Time is the run's simulated time, which starts at 0 and only steps advance.
func (s *Scheduler) Time() core.Tick { return s.now }

// Steps is the number of steps taken.
func (s *Scheduler) Steps() uint64 { return s.steps }

// Trace is the run's trace, one trace.Record line per event delivered and action emitted.
func (s *Scheduler) Trace() []byte { return s.trace }

// Choices lists the steps the scheduler could take now, in a fixed order, first moving time to the next one when none is due; the list is valid until the next step.
func (s *Scheduler) Choices() []Choice {
	for {
		var wake core.Tick
		s.choices, wake = s.collect(s.choices[:0])
		if len(s.choices) > 0 || wake == 0 {
			return s.choices
		}
		s.now = wake
	}
}

// Next is the time the next step falls due, now if one is due, without moving time; 0 when nothing is pending.
func (s *Scheduler) Next() core.Tick {
	var wake core.Tick
	s.choices, wake = s.collect(s.choices[:0])
	if len(s.choices) > 0 {
		return s.now
	}
	return wake
}

// Advance moves time to t, which no pending step falls due before.
func (s *Scheduler) Advance(t core.Tick) {
	if next := s.Next(); next != 0 && next < t || t < s.now {
		panic(fmt.Sprintf("sim: advancing to %d past a step due at %d, now %d", t, next, s.now))
	}
	s.now = t
}

// Idle reports, without moving time, whether nothing is pending but timers periodic accepts: no message, disk action, other timer, restart, resume or ready actor.
func (s *Scheduler) Idle(periodic func(core.TimerID) bool) bool {
	for i := range s.items {
		if it := &s.items[i]; it.kind != ChooseTimer || !periodic(it.act.Timer) {
			return false
		}
	}
	for _, n := range s.nodes {
		if !n.up || n.paused || n.owes() || slices.ContainsFunc(n.actors, func(a actor) bool { return a.a.Ready() }) {
			return false
		}
	}
	return true
}

// collect lists the choices due now and the earliest later time one falls due, 0 for none.
func (s *Scheduler) collect(cs []Choice) ([]Choice, core.Tick) {
	var wake core.Tick
	later := func(t core.Tick) {
		if wake == 0 || t < wake {
			wake = t
		}
	}
	s.flush(later)
	for i := range s.items {
		it := &s.items[i]
		n := s.nodes[it.node]
		if n.paused || n.blocked(it.loop, later) {
			continue
		}
		switch it.kind {
		case ChooseTimer:
			if n.clock.Read(s.now).Boot < it.act.At {
				if t, ok := n.clock.When(s.now, it.act.At); ok {
					later(t)
				}
				continue
			}
		case ChooseDisk:
			if it.disk.hung || it.linked && s.writePending(it) {
				continue
			}
		case ChooseDeliver, ChoosePeerLost:
			if !s.head(i) {
				continue
			}
			if it.at > s.now {
				later(it.at)
				continue
			}
		}
		cs = append(cs, Choice{Kind: it.kind, Node: it.node, Loop: it.loop, From: it.from, Action: it.act, Stale: it.stale, ref: i})
	}
	for _, n := range s.nodes {
		switch {
		case !n.up || n.paused:
			if n.until > s.now {
				later(n.until)
				continue
			}
			kind := ChooseRestart
			if n.up {
				kind = ChooseResume
			}
			cs = append(cs, Choice{Kind: kind, Node: n.id})
		default:
			for i, a := range n.actors {
				if a.a.Ready() {
					cs = append(cs, Choice{Kind: ChooseActor, Node: n.id, Loop: a.loop, ref: i})
				} else if sl, ok := a.a.(Sleeper); ok {
					if at, ok := sl.Wake(); ok {
						if t, ok := n.clock.When(s.now, at); ok {
							later(t)
						}
					}
				}
			}
		}
	}
	return cs, wake
}

func (s *Scheduler) writePending(fsync *item) bool {
	for i := range s.items {
		it := &s.items[i]
		if it.kind == ChooseDisk && it.act.Kind == core.ActDiskWrite && it.node == fsync.node && it.loop == fsync.loop && it.act.IO == fsync.link {
			return true
		}
	}
	return false
}

// Step takes one step chosen from the run's source, or a fault with the settings' chances, and reports false once nothing is pending.
func (s *Scheduler) Step() bool {
	if s.fault() {
		return true
	}
	cs := s.Choices()
	if len(cs) == 0 {
		return false
	}
	s.Take(cs[s.rand.Below(uint64(len(cs)))])
	return true
}

func (s *Scheduler) chance(num, den uint64) bool { return den > 0 && s.rand.Chance(num, den) }

// fault draws the settings' faults, reporting true for one that is a step of its own.
func (s *Scheduler) fault() bool {
	if s.chance(s.set.CrashNum, s.set.CrashDen) {
		if id, ok := s.pick(false); ok {
			s.CrashRandom(id)
			return true
		}
	}
	if s.chance(s.set.RebootNum, s.set.RebootDen) {
		if id, ok := s.pick(false); ok {
			s.Reboot(id)
			return true
		}
	}
	if s.chance(s.set.PauseNum, s.set.PauseDen) {
		if id, ok := s.pick(true); ok {
			stop := clock.Stop(1 + s.rand.Below(uint64(clock.HeldMigration)))
			s.Pause(id, stop, 1+core.Tick(s.rand.Below(uint64(maxPause))), s.rand.Chance(1, 2))
			return true
		}
	}
	if s.chance(s.set.PartitionNum, s.set.PartitionDen) && len(s.nodes) > 1 {
		if len(s.cuts) > 0 && s.rand.Chance(1, 2) {
			c := s.cuts[s.rand.Below(uint64(len(s.cuts)))]
			s.Heal(c.from, c.to)
		} else {
			a := uint32(s.rand.Below(uint64(len(s.nodes))))
			b := (a + 1 + uint32(s.rand.Below(uint64(len(s.nodes)-1)))) % uint32(len(s.nodes))
			s.Partition(a, b, s.rand.Chance(1, 2))
		}
	}
	if s.chance(s.set.ClockNum, s.set.ClockDen) {
		if id, ok := s.pick(false); ok {
			s.clockFault(s.nodes[id])
		}
	}
	return false
}

// pick draws a running node, one not paused when unpaused is set.
func (s *Scheduler) pick(unpaused bool) (uint32, bool) {
	var ids []uint32
	for _, n := range s.nodes {
		if n.up && !(unpaused && n.paused) {
			ids = append(ids, n.id)
		}
	}
	if len(ids) == 0 {
		return 0, false
	}
	return ids[s.rand.Below(uint64(len(ids)))], true
}

// clockFault steps the node's raw rate once per boot, after rateWindow, or else gives its time daemon a new slew: none, chrony's 8.33% either way, or any up to ±22.6%.
func (s *Scheduler) clockFault(n *Node) {
	if !n.stepped && s.now-n.clockAt >= rateWindow && s.rand.Chance(1, 2) {
		n.stepped = true
		d := 1 + s.rand.Below(maxStep)
		r := n.clock.Rate()
		if s.rand.Chance(1, 2) {
			r += d
		} else {
			r -= d
		}
		n.clock.SetRate(s.now, r)
		if s.faults != nil {
			s.faults.Record(0, 0, int(n.id), "node %d's raw clock steps to %+.2f%% of real time", n.id, float64(int64(r)-clock.Unit)/clock.Unit*100)
		}
		return
	}
	var slew int64
	switch s.rand.Below(3) {
	case 1:
		slew = chronySlew
		if s.rand.Chance(1, 2) {
			slew = -slew
		}
	case 2:
		slew = int64(s.rand.Below(2*maxSlew+1)) - maxSlew
	}
	switch {
	case s.faults == nil || slew == n.clock.Slew():
	case slew == 0:
		s.faults.Record(0, 0, int(n.id), "node %d's time daemon stops slewing CLOCK_BOOTTIME", n.id)
	default:
		s.faults.Record(0, 0, int(n.id), "node %d's time daemon slews CLOCK_BOOTTIME by %+.3f%%", n.id, float64(slew)/clock.Unit*100)
	}
	n.clock.SetSlew(s.now, slew)
}

// Run takes up to max steps and returns how many it took.
func (s *Scheduler) Run(max int) int {
	for i := range max {
		if !s.Step() {
			return i
		}
	}
	return max
}

// Take takes a step from the latest Choices.
func (s *Scheduler) Take(c Choice) {
	s.steps++
	switch c.Kind {
	case ChooseDisk:
		s.complete(s.remove(c.ref))
	case ChooseDeliver:
		s.deliver(s.remove(c.ref), c.ref)
	case ChoosePeerLost:
		s.peerLost(s.remove(c.ref))
	case ChooseTimer:
		s.fire(s.remove(c.ref))
	case ChooseActor:
		n := s.nodes[c.Node]
		a := n.actors[c.ref]
		n.pass(a.loop, nil, a.a.Next)
	case ChooseRestart:
		s.Restart(c.Node)
	case ChooseResume:
		s.resume(s.nodes[c.Node])
	default:
		panic(fmt.Sprintf("sim: choice %+v", c))
	}
}

func (s *Scheduler) remove(i int) item {
	it := s.items[i]
	s.items = slices.Delete(s.items, i, i+1)
	return it
}

func (s *Scheduler) complete(it item) {
	n := s.nodes[it.node]
	var ev core.Event
	lat := core.Tick(0)
	if it.failed {
		ev = core.Event{Kind: core.EvDiskDone, IO: it.act.IO, Err: core.DiskIO}
	} else {
		ev, lat = it.disk.ExecuteTimed(n.pool, &it.act)
	}
	if it.act.Kind == core.ActDiskWrite && ev.Err != core.DiskOK {
		for i := range s.items {
			f := &s.items[i]
			if f.kind == ChooseDisk && f.linked && f.node == it.node && f.loop == it.loop && f.link == it.act.IO {
				f.failed = true
			}
		}
	}
	n.finish(it.loop, it.issued+lat, ev)
}

func (s *Scheduler) fire(it item) {
	if !it.stale && s.set.StaleDen > 0 && s.rand.Chance(s.set.StaleNum, s.set.StaleDen) {
		dup := it
		dup.stale = true
		s.items = append(s.items, dup)
	}
	ev := core.Event{Kind: core.EvTimer, Timer: it.act.Timer}
	s.nodes[it.node].feed(it.loop, &ev)
}

// Crash crashes node id, dropping its loops, actors, timers, pending disk actions and connections, and lands the i-th block write of a disk, completed and unflushed then issued and not completed, only if landed says so.
func (s *Scheduler) Crash(id uint32, landed func(disk, i int, lba core.LBA) bool) {
	n := s.down(id, true)
	for d, disk := range n.disks {
		disk.Crash(func(i int, lba core.LBA) bool { return landed(d, i, lba) })
	}
}

// CrashRandom crashes node id with each block write unflushed or not yet completed landing from the scheduler's source.
func (s *Scheduler) CrashRandom(id uint32) { s.crashRandom(id, true) }

func (s *Scheduler) crashRandom(id uint32, sent bool) *Node {
	n := s.down(id, sent)
	for _, disk := range n.disks {
		disk.CrashRandom(s.rand)
	}
	return n
}

// CrashFor crashes node id as CrashRandom does and keeps it down for d.
func (s *Scheduler) CrashFor(id uint32, d core.Tick) {
	n := s.crashRandom(id, true)
	n.until = s.now + d
}

// Reboot crashes node id as CrashRandom does, losing what it sent that is still in the network as a power loss or kernel panic loses its socket buffers, and keeps it down for at least a heartbeat; it comes back with its clocks restarted near 0 and its raw rate changed by up to 2%.
func (s *Scheduler) Reboot(id uint32) {
	n := s.crashRandom(id, false)
	n.rebooted = true
	n.until = s.now + Heartbeat
	if s.set.RebootInstantly {
		n.until = s.now
	}
}

// down stops node id; with sent, its connections still deliver what it sent, as its kernel sends a crashed process's socket data.
func (s *Scheduler) down(id uint32, sent bool) *Node {
	n := s.nodes[id]
	if !n.up {
		panic(fmt.Sprintf("sim: crashing node %d, which is down", id))
	}
	s.steps++
	for i := range s.items {
		it := &s.items[i]
		if it.kind == ChooseDisk && it.node == id && it.act.Kind == core.ActDiskWrite {
			it.disk.inFlight(n.pool, &it.act)
		}
		if sent && it.kind == ChooseDeliver && it.from.Node == id && it.fromGen == n.gen && it.data == nil && n.pool.Valid(it.act.Msg.Buf) {
			it.data = slices.Clone(n.pool.Bytes(it.act.Msg.Buf))
		}
	}
	now := n.Context().Now
	if s.faults != nil {
		s.faults.Record(0, 0, int(id), "node %d crashes", id)
	}
	for l := range n.loops {
		n.passes[l]++
		s.record(n, uint32(l), now, trace.Record{Name: trace.EvCrash})
	}
	if n.paused {
		n.clock.Resume(s.now)
	}
	n.up, n.paused, n.lossy, n.until = false, false, false, s.now
	s.closeConns(id, sent)
	s.items = slices.DeleteFunc(s.items, func(it item) bool { return it.node == id })
	n.gen++
	n.loops = nil
	n.actors = nil
	n.pool = nil
	return n
}

// Restart boots node id again with a fresh pool and its disks as the crash left them; a process restart keeps its clocks running, a reboot restarts them.
func (s *Scheduler) Restart(id uint32) {
	n := s.nodes[id]
	if n.up || s.now < n.until {
		panic(fmt.Sprintf("sim: restarting node %d, up %v, at %d before %d", id, n.up, s.now, n.until))
	}
	n.start()
}

func (n *Node) start() {
	s := n.s
	if n.rebooted {
		r := n.clock.Rate() + s.rand.Below(2*rebootDrift+1) - rebootDrift
		r = min(max(r, clock.Unit-maxDrift), clock.Unit+maxDrift)
		boot := second + core.Tick(s.rand.Below(uint64(second)))
		start := core.Clocks{Boot: boot, Raw: second + core.Tick(s.rand.Below(uint64(second))), Mono: boot}
		n.clock = clock.New(s.now, start, r)
		n.clockAt, n.stepped, n.rebooted = s.now, false, false
	}
	n.up = true
	size := s.set.poolOf(n.id)
	n.pool, n.received = NewPool(size.Bytes+size.Reserve+size.Cleaning, s.set.PoolLive), n.received[:0]
	n.pool.ReserveCleaning(size.Reserve, size.Cleaning)
	n.pool.KeepFree(s.set.KeepFree[0], s.set.KeepFree[1])
	n.boot(n)
}

// Pause stands node id still for d from now, its clocks as stop says; the messages sent to it wait for it, or with lost are lost and break their connections.
// A connection whose other end's clocks pass core.PeerTimeout within the pause fails then, as the driver's user timeout ends it: that end's PeerLost comes then, and the paused end's after what was already on its way to it.
func (s *Scheduler) Pause(id uint32, stop clock.Stop, d core.Tick, lost bool) {
	n := s.nodes[id]
	if !n.up || n.paused || stop == clock.Running {
		panic(fmt.Sprintf("sim: pausing node %d, up %v, paused %v, with stop %d", id, n.up, n.paused, stop))
	}
	s.steps++
	r := trace.Record{Name: trace.EvPause, Fields: [trace.MaxFields]uint64{uint64(stop), 0, uint64(d)}}
	if lost {
		r.Fields[1] = 1
	}
	now := n.Context().Now
	for l := range n.loops {
		n.passes[l]++
		s.record(n, uint32(l), now, r)
	}
	n.paused, n.lossy, n.until, n.pausedAt = true, lost, s.now+d, now
	if s.faults != nil {
		s.faults.Record(0, 0, int(id), "node %d stands still for %d ticks, a %s (messages to it lost %v)", id, d, stopNames[stop], lost)
	}
	n.clock.Stop(s.now, stop)
	if lost {
		s.breakConns(id)
	} else {
		s.expire(id, s.now+d)
	}
}

// resume ends the node's pause and, as its loop's first pass would, delivers every message that arrived while it stood still, in arrival order.
func (s *Scheduler) resume(n *Node) {
	n.clock.Resume(s.now)
	n.paused, n.lossy = false, false
	now := n.Context().Now
	if now >= n.pausedAt+core.StopAfter {
		n.stood = now
	}
	for l := range n.loops {
		n.passes[l]++
		s.record(n, uint32(l), now, trace.Record{Name: trace.EvResume})
	}
	for n.up && !n.paused {
		i := s.arrived(n.id)
		if i < 0 {
			return
		}
		s.Take(Choice{Kind: s.items[i].kind, ref: i})
	}
}

// ID is the node's number, its place in node order.
func (n *Node) ID() uint32 { return n.id }

// Up reports whether the node is running.
func (n *Node) Up() bool { return n.up }

// Paused reports whether the node stands still.
func (n *Node) Paused() bool { return n.paused }

// Unlist makes the node one whose address no other node holds, as no storage node holds a
// client's: a connection to it opens only from its side, and a send to it on none fails as a dial
// with no address does.
func (n *Node) Unlist() { n.unlisted = true }

// UnlistLoop makes loop l of the node one whose address no other node holds, as Unlist does the
// whole node: a client daemon sharing a node with a storage node's loops.
func (n *Node) UnlistLoop(l uint32) {
	if n.unlistedLoops == nil {
		n.unlistedLoops = map[uint32]bool{}
	}
	n.unlistedLoops[l] = true
}

// unlisted reports whether no other node holds the address of loop id.
func (s *Scheduler) unlisted(id core.NodeID) bool {
	n := s.nodes[id.Node]
	return n.unlisted || n.unlistedLoops[id.Loop]
}

// Pool is the buffer pool of the node's current incarnation.
func (n *Node) Pool() *Pool { return n.pool }

// Received counts the buffers messages brought the node's current incarnation that it still holds,
// 0 while it is down.
func (n *Node) Received() int {
	if n.pool == nil {
		return 0
	}
	n.prune()
	return len(n.received)
}

func (n *Node) prune() {
	n.received = slices.DeleteFunc(n.received, func(b core.IOBuf) bool { return !n.pool.Valid(b) })
}

// Clock is the model of the node's clocks, which a test may slew or step; a reboot replaces it.
func (n *Node) Clock() *clock.Model { return n.clock }

// Fork returns the next child of the node's source, one per machine or actor in the order the node creates them.
func (n *Node) Fork() *core.Rand { return n.rand.Fork() }

// Disk returns the node's i-th disk.
func (n *Node) Disk(i int) *Disk { return n.disks[i] }

// Context is the node's context now: its two clocks and its pool. Slept jitters by a microsecond, up and
// down, as a loop reads its two clocks one after the other.
func (n *Node) Context() core.Context {
	c := n.clock.Read(n.s.now)
	return core.Context{Now: c.Boot, Raw: c.Raw, Pool: n.pool, Stood: n.stood, Slept: c.Boot - c.Mono + c.Boot&1, Marker: c.Marker}
}

// Start runs m on the node's next loop, its disk actions going to disk, and returns the loop's ID.
func (n *Node) Start(m Machine, disk *Disk) core.NodeID {
	n.loops = append(n.loops, loop{m: m, disk: disk, last: n.clock.Read(n.s.now)})
	l := uint32(len(n.loops) - 1)
	if len(n.loops) > len(n.passes) {
		n.passes = append(n.passes, 0)
	}
	if n.gen > 0 {
		if l == 0 && n.s.faults != nil {
			n.s.faults.Record(0, 0, int(n.id), "node %d restarts", n.id)
		}
		n.passes[l]++
		n.s.record(n, l, n.Context().Now, trace.Record{Name: trace.EvRestart})
	}
	return core.NodeID{Node: n.id, Loop: l}
}

// AddActor adds an actor whose operations the scheduler takes on behalf of loop id, until the node crashes.
func (n *Node) AddActor(id core.NodeID, a Actor) {
	n.checkLoop(id)
	n.actors = append(n.actors, actor{loop: id.Loop, a: a})
}

// Call runs f now as one pass of loop id, as a driver calling into the machine, and executes the actions it appends.
func (n *Node) Call(id core.NodeID, f func(ctx *core.Context, out []core.Action) []core.Action) {
	n.checkLoop(id)
	n.pass(id.Loop, nil, f)
}

// Feed hands loop id an event now, outside any pending step.
func (n *Node) Feed(id core.NodeID, ev core.Event) {
	n.checkLoop(id)
	n.feed(id.Loop, &ev)
}

// Output records r, an output the machine on loop id hands its owner, in the loop's current pass.
func (n *Node) Output(id core.NodeID, r trace.Record) {
	n.checkLoop(id)
	if r.Name.Kind() != trace.KindOutput {
		panic(fmt.Sprintf("sim: output record %v", r.Name))
	}
	n.s.record(n, id.Loop, n.Context().Now, r)
}

func (n *Node) checkLoop(id core.NodeID) {
	if !n.up || id.Node != n.id || int(id.Loop) >= len(n.loops) {
		panic(fmt.Sprintf("sim: node %d has no running loop %+v", n.id, id))
	}
}

func (n *Node) feed(l uint32, ev *core.Event) {
	n.pass(l, ev, nil)
}

// pass is one pass of loop l: Resumed first if core.Resumed sees a suspend or marker change since the loop's last pass, then ev or f.
// Each one's actions are taken before the next runs, as loop.Deliver executes them, so a buffer
// Resumed sends may be freed by ev.
func (n *Node) pass(l uint32, ev *core.Event, f func(ctx *core.Context, out []core.Action) []core.Action) {
	s := n.s
	n.passes[l]++
	ctx := n.Context()
	lp := &n.loops[l]
	n.stand(l, &ctx)
	cur := n.clock.Read(s.now)
	if core.Resumed(lp.last, cur, core.ResumeThreshold) {
		resumed := core.Event{Kind: core.EvResumed}
		s.record(n, l, ctx.Now, trace.EventRecord(&resumed, n.msgType))
		n.take(l, &ctx, lp.m.OnEvent(&ctx, &resumed, s.out[:0]))
	}
	lp.last = cur
	if ev != nil {
		if ev.Kind == core.EvPeerLost {
			s.DetachPeer(core.NodeID{Node: n.id, Loop: l}, ev.Peer)
		}
		s.record(n, l, ctx.Now, trace.EventRecord(ev, n.msgType))
		n.take(l, &ctx, lp.m.OnEvent(&ctx, ev, s.out[:0]))
	} else {
		n.take(l, &ctx, f(&ctx, s.out[:0]))
	}
}

// take records and absorbs the actions loop l output.
func (n *Node) take(l uint32, ctx *core.Context, out []core.Action) {
	s := n.s
	s.out = out
	rounder, _ := n.loops[l].m.(Rounder)
	for i := range s.out {
		r := trace.ActionRecord(&s.out[i], n.msgType)
		if rounder != nil && (r.Name == trace.ActDiskWrite || r.Name == trace.ActDiskFsync) {
			r.Fields[0] = rounder.Round(&s.out[i])
		}
		s.record(n, l, ctx.Now, r)
	}
	n.emit(l, s.out)
}

func (n *Node) absorb(l uint32, acts []core.Action) {
	s := n.s
	for i := range acts {
		a := acts[i]
		it := item{node: n.id, loop: l, act: a, issued: s.now}
		switch a.Kind {
		case core.ActDiskRead, core.ActDiskWrite, core.ActDiskFsync, core.ActDiskTrim:
			it.kind = ChooseDisk
			it.disk = n.loops[l].disk
			if it.disk == nil {
				panic(fmt.Sprintf("sim: loop %d.%d has no disk for %+v", n.id, l, a))
			}
			it.act.Vec = slices.Clone(a.Vec)
			if a.Kind == core.ActDiskFsync && a.Linked {
				if i == 0 || acts[i-1].Kind != core.ActDiskWrite {
					panic(fmt.Sprintf("sim: loop %d.%d links flush io%d to no write", n.id, l, a.IO))
				}
				it.linked, it.link = true, acts[i-1].IO
			}
		case core.ActNetSend:
			if s.history != nil {
				s.history.sent(n.pool, &a)
			}
			s.send(n, l, &a)
			continue
		case core.ActSetTimer:
			it.kind = ChooseTimer
			s.replaceTimer(n.id, l, a.Timer)
		default:
			panic(fmt.Sprintf("sim: loop %d.%d emits %+v", n.id, l, a))
		}
		s.items = append(s.items, it)
	}
}

func (s *Scheduler) replaceTimer(node, l uint32, t core.TimerID) {
	for i := range s.items {
		it := &s.items[i]
		if it.kind != ChooseTimer || it.stale || it.node != node || it.loop != l || it.act.Timer != t {
			continue
		}
		if s.set.StaleDen > 0 && s.rand.Chance(s.set.StaleNum, s.set.StaleDen) {
			it.stale = true
		} else {
			s.items = slices.Delete(s.items, i, i+1)
		}
		return
	}
}

func (s *Scheduler) record(n *Node, l uint32, now core.Tick, r trace.Record) {
	r.Tick = now
	r.Pass = n.passes[l]
	r.Node = n.id
	r.Loop = uint16(l)
	r.Sim = true
	s.trace = r.Append(s.trace)
	s.trace = append(s.trace, '\n')
}
