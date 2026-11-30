package fsclient

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lease/leasetest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	nodepkg "github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invCloseToOpen  = "a read in a handle opened after a close, or after its node's lease ran out and that close, sees the bytes that close covers"
	invInodeNew     = "an inode ID is never handed out twice"
	invMtime        = "no file's mtime goes backwards"
	invSlot         = "a file's entry is in its directory's slot"
	invAncestor     = "no directory is its own ancestor"
	invErrno        = "every system call of the run succeeds, or fails EIO under a fault injected while it ran"
	invLive         = "once faults heal, no system call or request waits longer than liveWait, or than that past the end of the purge it may wait for"
	invSettled      = "once faults heal, no purge entry stays pending longer than purgeWait after its last cut"
	invIDs          = "a fenced session's chunk client numbers its requests above every ID the old one took"
	invReadErr      = "a Read answered with an error that lasts fails its request, and one answered with any other goes again"
	invOrphanOpen   = "an orphaned inode is never freed while a live session has it open"
	invLapsedWrite  = "no chunk write is first sent while its daemon's session lease has lapsed"
	invWriteSession = "no chunk write is sent under a session other than its handle's"
	invTimeout      = "no entry or attribute timeout a reply gives reaches past its daemon's session lease"
	invLapsedServe  = "no request the kernel queued is served while its daemon's session lease has lapsed"
	invResumeTrust  = "after a resume the kernel trusts the attributes of no file its mount holds open"
)

const (
	runGroup  = 5
	runBlocks = 1 << 18
	runFor    = core.Tick(30_000_000)
	// faultGap is the most time between two daemon crashes, and between two reboots, and fenceGap
	// between two fences.
	faultGap = core.Tick(8_000_000)
	fenceGap = core.Tick(1_000_000)
	// stableEnd is when a reboot or a pause may first take down the shard's leader, and churnGap
	// the most time between two of daemon 0's unlinks while its processes run.
	stableEnd = runFor / 2
	churnGap  = core.Tick(1_000_000)
	// moveFrom is when the shard's leader first hands its leadership to another replica, and moveGap
	// the most time from a move's end to the next; a move waits for a daemon to hold the leader's
	// answer to an open, or after moveWait for a process holding a file. It ends moveFor after it
	// starts, and lingerFor is the most a handle it lingers waits before each call.
	moveFrom  = runFor / 6
	moveGap   = core.Tick(3_000_000)
	moveWait  = core.Tick(1_000_000)
	moveFor   = core.Tick(2_000_000)
	lingerFor = core.Tick(3_000_000)
	// fenceLag is the most time the devices wait for the session table of a fence the daemon takes
	// at once. In a fence the devices are handed first, the daemon takes its new session up to
	// takeLag past ClientRetryAfter, so the old client sends a refused write again, or, one time
	// in four, up to takeLag past the fence.
	fenceLag = 3 * chunkstore.ClientRetryAfter
	takeLag  = 4 * chunkstore.ClientRetryAfter
	// routerTimer is the client loop's router's timer.
	routerTimer core.TimerID = 0x66737274
	// readTimer is the client loop's timer for held reads, and readLatency the most a read is held
	// before it is sent, drawn for each.
	readTimer   core.TimerID = 0x66737264
	readLatency              = core.Tick(1000)
	// answerLatency is the most the daemon holds one Read answer in answerOdds, and what its
	// connection brings after it, before it takes them, so a fetch answered before another node's
	// commit may come in after a later LOOKUP.
	answerLatency = core.Tick(5000)
	answerOdds    = 4
	// realtime is the wall clock's reading at CLOCK_BOOTTIME 0, in nanoseconds.
	realtime = int64(1_700_000_000_000_000_000)
	// liveWait is how long, at the end of the quiet time, a system call or a request in a machine
	// may have waited.
	liveWait = core.Tick(100_000)
	// purgeWait is how long a purge entry may be pending after its last cut, from settleFrom.
	purgeWait = core.Tick(100_000)
	// runLease is a daemon's session lease from its last renewal, maxCut the longest it is cut off
	// from renewing, and leaseTimer its timer for the cut's end.
	runLease                = core.Tick(1_000_000)
	maxCut                  = 2 * runLease
	leaseTimer core.TimerID = 0x66736c73
)

// fsRun is two nodes' mounts of one volume, one on a client-only node and one on a storage node,
// against a three-replica MetaStore shard and three chunk devices. Nodes 0 to 2 each run a
// meta.Shard replica on loop 1, its Txns and Reads served over the meta wire, and renew node-pair
// leases with each other; nodes 3 to 5 each run a node.Device, whose placement table puts four PGs
// of one member on them. Daemon 0 on client-only node 6 and daemon 1 on loop 0 of node 2, beside
// replica 2, each run the Mount that ships, behind a sim.Mount, a kernel of its own, whose
// processes open the root directory's two files by name, read, read through a mapping, write the
// whole file and fsync, one writer of a file at a time across both nodes, so each node's reads
// follow the other's closes. Faults: partitions; up to faultGap apart until rebootsEnd a replica's
// node rebooted, so leaders change, and a replica's or a daemon's node paused; and each daemon
// crashed, also within 3 ms of a chunk write it sends, half the time for a file's first and one
// time in 32 for another; daemon 1's crash takes replica 2 down with it. Until stableEnd no other
// fault takes down the shard's leader, but from moveFrom to rebootsEnd it hands its leadership on
// while handles are open (see transfer); each new leader's grace period waits for both daemons to
// re-register, and an owner's ask to evict a session fences it. A daemon restarts in a new session;
// daemon 0's, before its processes start, creates each file not yet made and, with even odds,
// unlinks and creates each other again, while daemon 1's processes go on, and while its processes
// run it unlinks a file and creates it again up to churnGap apart. The replicas take each session
// table once the devices hold it, acknowledged, as a storage node's server does, but for a new
// session a daemon has yet to take only one time in four, and a new owner's ask is answered with
// it then. While a daemon's processes run, until runFor: its session fenced up to fenceGap apart,
// and within 1 ms of one write in 16, but never while it is cut off, half the time handed to the
// devices before the daemon takes it (see fence), so they refuse the old session's writes while
// its client is live; one allocation in allocOdds refused; one Read in readErrOdds answered with
// an error, half of them lasting; and until rebootsEnd, a daemon cut off from renewing its session
// lease for up to maxCut, up to faultGap apart, its lease ending runLease after its last renewal
// (see renew). A system call such a fault overlaps
// may fail EIO, a read may come back short, and the process goes on. The devices do not crash: a
// restarted primary asks the control plane, which the run does not have, for a new interval.
//
// Each daemon holds each read's send for up to readLatency, so requests arrive during fetches and
// the machine's stale-attribute rule runs, and one Read answer in answerOdds for up to
// answerLatency, with what its connection brings after it, so a fetch answered before another
// node's commit may come in after a later LOOKUP.
type fsRun struct {
	t     testing.TB
	s     *sim.Scheduler
	rng   *core.Rand
	plant plants
	hist  *sim.History
	inv   sim.Invariants
	reps  [3]*metaRep
	devs  [3]*devRep
	ds    [clientNodes]*daemon
	files [2]runFile
	// incs counts the daemons' starts, clients the history's clients and ids the writing handles;
	// nodeOf is each client's daemon.
	incs, ids  uint64
	clients    uint32
	nodeOf     []int
	maxApplied uint64
	// last is, per inode, the last chunk the daemon called a write of.
	last    map[uint64]uint64
	creates map[uint64]string
	// sizes are, per inode, the most any writer of it wrote.
	sizes  map[uint64]int64
	mtimes map[uint64]int64
	// rebootAt is when a replica's node reboots next, and pauseAt when a node is paused. moveAt is
	// when the leader moves next, and moved the old leader's node while moveEnd, when the move ends,
	// is set; movedAt is when it started, movedTerm the old leader's term, and calm set while it
	// fences no session. reopens counts the files re-registered, and late the asks to re-register
	// that came while the daemon held the old owner's answer to an open.
	rebootAt, pauseAt, moveAt, moveEnd, movedAt core.Tick
	// cutAt is when a daemon is next cut off from renewing its lease, and lapses are, per client
	// node, from when its lease ran out to when it ran again, 0 until it did.
	cutAt  core.Tick
	lapses [clientNodes][][2]core.Tick
	// lapsing runs, up to runLease apart, cuts and suspends of a client node of at least
	// ResumeThreshold, whose readers linger, also at a raise of alloc_end (see lapseAtRaise), and
	// no fence but, half the time, one of the lapsed session once its lease has run out.
	lapsing bool
	// tableAt is when the devices may take the session table: half the time a daemon takes its new
	// session at its fence, up to fenceLag later, unless an earlier fence's wait runs. ownerFences counts the daemons
	// that took a new session as an owner refused their old one, and lateTables the fences taken
	// with chunk writes in flight before the devices held the table.
	tableAt                 core.Tick
	ownerFences, lateTables int
	lapsedErr, sessionErr   error
	timeoutErr, servedErr   error
	trustErr                error
	// lapseFences counts the daemons fenced while their lease had lapsed that took a new session,
	// and heldTaken the chunk writes held at a take.
	lapseFences, heldTaken int
	// resumeHeld counts the requests a resume's dry read held that came while the mount still held
	// the lease from before the resume.
	resumeHeld int
	moved      uint32
	movedTerm  uint64
	// calm is set while a move fences no session, and crashes no daemon unless crashCalm; anyMove
	// lets the next move start while a daemon restarts.
	calm, crashCalm, anyMove bool
	reopens, late            int
	crashes                  int
	// session is the last session a client node took: each start and each fence takes the next.
	// version is the session table's, which each start and each fence moves on, and next is above
	// every session taken.
	session, version, next uint64
	// faultAt are, per client node, the times of the faults that may fail a system call in flight
	// with EIO: fences, refused allocations and Reads answered with an error that lasts.
	faultAt [clientNodes][]core.Tick
	// takes are, per client node, the times its daemon took a new session: a handle opened before
	// one fails EIO after it. untaken are the times from each fence the replicas may have been
	// handed before the daemon took its new session to that take, 0 until it did.
	takes   [clientNodes][]core.Tick
	untaken [clientNodes][][2]core.Tick
	// gaps are, per name, the times from each of setup's unlinks of it being sent to its create's
	// reply, the name gone between them, a gap a crash cut short left open.
	gaps map[string][][2]core.Tick
	// abandons counts fences with chunk I/O in flight, lasting and transient the Read errors the
	// mount took of each kind, refused the writes the devices refused a fenced session's live
	// client and retried those it sent again.
	abandons, lasting, transient, refused, retried int
	// inodes are the current state's inodes at the last check, orphaned the orphans seen not yet
	// freed, and frees the orphans freed.
	inodes, orphaned map[uint64]bool
	frees            int
	// ended is set for the check at the end of the quiet time.
	ended bool
	// idErr, errnoErr, purgeErr, readErr and idsErr are the first inode handed out twice, system
	// call failed, chunk a crash left past alloc_end and the purge entry, Read error handled
	// against its kind and fenced session's chunk client numbering below the old one's.
	idErr, errnoErr, purgeErr, readErr, idsErr error
	scan                                       meta.ScanResult
	// truncating runs the truncate workload and the purger, whose ghost state tg holds.
	truncating bool
	tg         truncGhost
}

// runFile is a name of the root directory: its inode and the handle writing it.
type runFile struct {
	name   string
	ino    uint64
	writer *runProc
}

// quietFor is the run's time without faults after them, long enough for the followers of a leader
// a partition cut off at runFor to see its lease end, an election, and the router's wait to retry a
// Txn it held for one.
var quietFor = lease.DefaultConfig.Lease + core.Tick(3_000_000)

// rebootsEnd is when replicas' nodes stop rebooting: one rebooted then is down a heartbeat and
// grants no vote for its restart wait, so a quorum votes again from runFor.
// settleFrom is when the purges settled checks begin: a leader cut off at runFor has lost its
// lease, so an election, whose new owner's grace period holds drains, has had its time, and a
// router that held a Txn for it, a truncate's that its own node's drain waits for, has retried.
var settleFrom = runFor + lease.DefaultConfig.Lease + raftshard.ElectionTick*raftshard.TickInterval

var rebootsEnd = runFor - sim.Heartbeat - lease.DefaultConfig.Lease

// clientNodes is the number of daemons, each on its node of clientAt: client-only node
// firstClient, and node 2, a storage node, whose loop 0 runs the daemon beside replica 2 on loop 1
// as a mount on a storage node does; nodes 0 to 2 run the shard's replicas.
const firstClient, clientNodes = 6, 2

var clientAt = [clientNodes]uint32{firstClient, 2}

// daemonOf is the daemon whose node is id, -1 for none.
func daemonOf(id uint32) int { return slices.Index(clientAt[:], id) }

// devAt is the loop of chunk device i.
func devAt(i int) core.NodeID { return core.NodeID{Node: uint32(3 + i)} }

// storageClock starts the replicas' nodes' clocks past a lease, so a new group's grantors, which
// start at 0, have no restart wait left.
var storageClock = sim.Clock{Now: 5_000_000, Raw: 5_000_226}

func newFSRun(t testing.TB, seed uint64, p plants) *fsRun {
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	set.PartitionNum, set.PartitionDen = 1, 4000
	r := &fsRun{t: t, s: sim.New(seed, set), rng: core.NewRand(seed), plant: p, last: map[uint64]uint64{},
		creates: map[uint64]string{}, sizes: map[uint64]int64{}, mtimes: map[uint64]int64{}, gaps: map[string][][2]core.Tick{},
		inodes: map[uint64]bool{}, orphaned: map[uint64]bool{}}
	r.files = [2]runFile{{name: "a"}, {name: "b"}}
	r.rebootAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.pauseAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.cutAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.moveAt = moveFrom
	r.hist = sim.NewHistory(r.s, 1<<14)
	r.inv.Register("driver contract", r.s.DriverContract)
	r.inv.Register(invInodeNew, func() error { return r.idErr })
	r.inv.Register(invErrno, func() error { return r.errnoErr })
	r.inv.Register(invMtime, r.mtimeKept)
	r.inv.Register(invSlot, r.slotsKept)
	r.inv.Register(invAncestor, r.noCycle)
	r.inv.Register(invPurgeMisses, func() error { return r.purgeErr })
	r.inv.Register(invLive, r.live)
	r.inv.Register(invSettled, r.settled)
	r.inv.Register(invReadErr, func() error { return r.readErr })
	r.inv.Register(invIDs, func() error { return r.idsErr })
	r.inv.Register(invOrphanOpen, r.orphansKept)
	r.inv.Register(invLapsedWrite, func() error { return r.lapsedErr })
	r.inv.Register(invWriteSession, func() error { return r.sessionErr })
	r.inv.Register(invTimeout, func() error { return r.timeoutErr })
	r.inv.Register(invLapsedServe, func() error { return r.servedErr })
	r.inv.Register(invResumeTrust, func() error { return r.trustErr })
	r.inv.Register(invTruncCut, func() error { return r.tg.err })
	r.inv.Register(invCloseToOpen, func() error {
		if r.truncating {
			return nil
		}
		ops, at := r.reopened(r.unfaulted())
		if i, broken := sim.CloseToOpen(ops); broken {
			return fmt.Errorf("operation %d: %+v", at[i], r.hist.Ops()[at[i]])
		}
		return nil
	})
	for i := range 3 {
		r.reps[i] = &metaRep{r: r, i: i, sv: meta.NewServer()}
		r.s.AddNode(storageClock, []sim.DiskSpec{{Blocks: 16, Settings: sim.DefaultDiskSettings()}}, r.reps[i].boot)
	}
	for i := range 3 {
		r.devs[i] = &devRep{r: r, i: i}
		r.s.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: runBlocks, Settings: sim.DefaultDiskSettings()}}, func(n *sim.Node) {
			r.devs[i].boot(n)
			n.Start(sim.MachineFunc(sink), nil)
		})
	}
	r.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) { r.bootDaemon(n, 0) })
	return r
}

// sink is the loop the devices report to, which drops what it gets.
func sink(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	if ev.Kind == core.EvNetRecv && ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	return out
}

// run steps the run under its faults for runFor, then heals every partition and runs quietFor
// more without faults, Step's own partitions included, checking the invariants every 2,000 steps and at the end.
func (r *fsRun) run() error {
	for steps := 0; ; steps++ {
		now := r.s.Time()
		if now >= runFor+quietFor {
			break
		}
		for _, d := range r.ds {
			if d.takeAt != 0 && d.takeOnOpen && d.registering() && d.n.Up() {
				r.take(d)
				r.ds[0].churnAt = now
			}
			if d.takeAt != 0 && now >= d.takeAt && d.n.Up() {
				r.take(d)
			}
		}
		if now < runFor {
			r.faults()
			if !r.s.Step() {
				break
			}
		} else {
			for a := range uint32(firstClient + 1) {
				for b := range uint32(firstClient + 1) {
					r.s.Heal(a, b)
				}
			}
			r.move()
			cs := r.s.Choices()
			if len(cs) == 0 {
				break
			}
			r.s.Take(cs[r.rng.Below(uint64(len(cs)))])
		}
		r.tend()
		if steps%2000 == 1999 {
			if err := r.inv.Check(); err != nil {
				return err
			}
		}
	}
	r.ended = true
	return r.inv.Check()
}

// live checks, at the end of the quiet time, that no process's system call and no request in
// the daemons' machines has waited longer than liveWait.
func (r *fsRun) live() error {
	if !r.ended {
		return nil
	}
	now := r.s.Time()
	for _, d := range r.ds {
		if !d.n.Up() {
			continue
		}
		for _, pr := range d.procs {
			if !pr.p.Busy() {
				continue
			}
			op := r.hist.Ops()[pr.op]
			k := op.Input[0] & 0xff
			if from, ok := r.waitFrom(op.Input[0]>>8, k == sim.FileWrite || k == sim.FileFsync || k == sim.FileClose || k == sim.FileTruncate, op.Invoke); ok && now-from > liveWait {
				return fmt.Errorf("client %d's system call %+v has waited %d µs", pr.client, op, now-from)
			}
		}
		at := realtime + int64(d.n.Context().Now)*1000
		for _, o := range d.g.m.ops {
			c := o.req.Opcode
			from, ok := r.waitFrom(o.req.NodeID, c == fuseproto.OpSetattr || c == fuseproto.OpWrite || c == fuseproto.OpFsync || c == fuseproto.OpFlush, 0)
			if waited := min(at-o.now, int64(now-from)*1000); o.req.Opcode < opDrain && ok && waited > int64(liveWait)*1000 {
				return fmt.Errorf("node %d's request %+v at step %d has waited %d µs, with %d Txns in flight", d.n.ID(), o.req, o.step, waited/1000, len(d.g.txns))
			}
		}
	}
	return nil
}

// waitFrom is when a call or request on ino that began at from has waited since, as live counts
// it: one that may wait for the file's purge, purges, from the end of the file's last purge, and
// not at all, false, while a purge is pending, as settled bounds that.
func (r *fsRun) waitFrom(ino uint64, purges bool, from core.Tick) (core.Tick, bool) {
	cs := r.tg.cuts[ino]
	if !purges || len(cs) == 0 {
		return from, true
	}
	c := cs[len(cs)-1]
	return max(from, c.purged), c.purged != 0
}

// settled checks that no purge entry of a file a process or a name holds, cut from settleFrom on,
// was pending longer than purgeWait after its last cut.
func (r *fsRun) settled() error {
	if r.tg.slow != nil || !r.ended {
		return r.tg.slow
	}
	check := func(ino uint64) error {
		if cs := r.tg.cuts[ino]; len(cs) > 0 && cs[len(cs)-1].purged == 0 && r.s.Time()-max(cs[len(cs)-1].at, settleFrom) > purgeWait {
			return fmt.Errorf("inode %x's purge from %d has been pending since %d", ino, cs[len(cs)-1].size, cs[len(cs)-1].at)
		}
		return nil
	}
	for _, f := range r.files {
		if err := check(f.ino); err != nil {
			return err
		}
	}
	for _, d := range r.ds {
		for _, pr := range d.procs {
			if err := check(pr.ino); err != nil {
				return err
			}
		}
	}
	return nil
}

// faults crashes each daemon at its crashAt, but while a move is calm unless crashCalm, checking
// the chunks written first, fences its session at its fenceAt while it injects faults, and before rebootsEnd reboots a replica's node
// at rebootAt and pauses a replica's or a daemon's node at pauseAt, each drawn again up to
// faultGap, or fenceGap, later.
func (r *fsRun) faults() {
	now := r.s.Time()
	for _, d := range r.ds {
		if d.stopFor != 0 && d.Ready() && d.n.Up() && !d.n.Paused() && !r.steady(d.n.ID()) && now < rebootsEnd {
			r.s.Pause(d.n.ID(), d.stop, d.stopFor, d.stopLost)
			d.stopFor = 0
		}
		if d.n.Up() && now >= d.crashAt && r.steady(d.n.ID()) {
			d.crashAt = now + core.Tick(r.rng.Below(uint64(faultGap)))
		}
		if d.n.Up() && now >= d.crashAt && (!r.calm || r.crashCalm) {
			r.crashed()
			// A setup request the crash left in flight may still apply, after the next start's: the
			// file goes on under a new name, which only the next start touches.
			if d.waiting {
				r.rename(d.steps[d.step-1].Name)
			}
			r.s.CrashRandom(d.n.ID())
		}
		if d.n.Up() && d.injects() && now >= d.fenceAt && !r.calm && now >= d.cutUntil && !r.lapsing {
			d.fenceAt = now + core.Tick(r.rng.Below(uint64(fenceGap)))
			r.evict(d)
		}
		if d.fenceLapse && d.n.Up() && d.injects() && d.takeAt == 0 && d.live != 0 && (d.leaseEnd == 0 || d.n.Clock().Read(now).Boot >= d.leaseEnd) {
			r.version++
			d.live, d.fenceLapse, d.lapseFenced = 0, false, true
			r.faultAt[d.k] = append(r.faultAt[d.k], now)
			r.untaken[d.k] = append(r.untaken[d.k], [2]core.Tick{now, 0})
		}
		if d.k == 0 && d.n.Up() && d.injects() && !d.waiting && now >= d.churnAt {
			d.churnAt = now + core.Tick(r.rng.Below(uint64(churnGap)))
			r.churn(d, &r.files[r.rng.Below(2)])
		}
	}
	r.move()
	if now >= r.cutAt && now < rebootsEnd {
		gap := faultGap
		if r.lapsing {
			gap = runLease
		}
		r.cutAt = now + core.Tick(r.rng.Below(uint64(gap)))
		if d := r.ds[r.rng.Below(clientNodes)]; d.n.Up() {
			switch {
			case !r.lapsing:
				d.cutUntil = now + 1 + core.Tick(r.rng.Below(uint64(maxCut)))
			case !d.n.Paused() && !r.steady(d.n.ID()) && r.rng.Chance(1, 2):
				d.stop = clock.Suspend
				if r.rng.Chance(1, 2) {
					d.stop = clock.Restore
				}
				d.stopFor, d.stopLost = core.ResumeThreshold+core.Tick(r.rng.Below(uint64(runLease))), r.rng.Chance(1, 2)
				if r.rng.Chance(1, 2) {
					r.s.Pause(d.n.ID(), d.stop, d.stopFor, d.stopLost)
					d.stopFor = 0
				}
			default:
				d.cutUntil = now + 1 + core.Tick(r.rng.Below(uint64(maxCut)))
			}
			for _, pr := range d.procs {
				pr.linger = runLease
				if r.lapsing && pr.id == 0 {
					pr.left = max(pr.left, 3)
				}
			}
			if r.lapsing {
				d.fenceLapse = r.rng.Chance(1, 2)
			}
		}
	}
	if now >= r.rebootAt && now < rebootsEnd {
		r.rebootAt = now + core.Tick(r.rng.Below(uint64(faultGap)))
		if i := uint32(r.rng.Below(3)); r.s.Node(i).Up() && !r.steady(i) {
			if daemonOf(i) >= 0 {
				r.crashed()
			}
			r.s.Reboot(i)
		}
	}
	if now >= r.pauseAt && now < rebootsEnd {
		r.pauseAt = now + core.Tick(r.rng.Below(uint64(faultGap)))
		id := uint32(r.rng.Below(4))
		if id == 3 {
			id = firstClient
		}
		if n := r.s.Node(id); n.Up() && !n.Paused() && !r.steady(id) {
			stop := pauseStops[r.rng.Below(uint64(len(pauseStops)))]
			r.s.Pause(id, stop, 1+core.Tick(r.rng.Below(uint64(min(maxPause, rebootsEnd-now)))), r.rng.Chance(1, 2))
		}
	}
}

// move has the shard's leader hand its leadership to another replica at moveAt, while both daemons
// run, or for one move in eight while either restarts, and a process holds a file or an open is in flight, before rebootsEnd, so the new owner's ask
// finds files to re-register; the move lasts until moveEnd, when a
// transfer that did not take, as when its MsgTimeoutNow was lost, is made again, as the shard's
// own transfers are, since the old leader serves no lease read in its term once one left.
func (r *fsRun) move() {
	now := r.s.Time()
	if r.moveEnd != 0 && now >= r.moveEnd {
		r.moveEnd, r.moveAt, r.calm, r.anyMove = 0, now+core.Tick(r.rng.Below(uint64(moveGap))), false, r.rng.Chance(1, 8)
		if m := r.reps[r.moved]; m.s != nil && r.s.Node(r.moved).Up() && m.s.Raft().Leader() == uint64(r.moved)+1 && m.s.Raft().Term() == r.movedTerm {
			r.transfer(int(r.moved))
		}
	}
	if r.moveEnd != 0 || now < r.moveAt || now >= rebootsEnd {
		return
	}
	if !r.anyMove && slices.ContainsFunc(r.ds[:], func(d *daemon) bool { return d == nil || !d.ready || !d.n.Up() }) {
		return
	}
	for i, m := range r.reps {
		if m.s == nil || !r.s.Node(uint32(i)).Up() || m.s.Raft().Leader() != uint64(i)+1 {
			continue
		}
		answered := slices.ContainsFunc(r.ds[:], func(d *daemon) bool { return d != nil && d.answered(uint32(i)) })
		if answered || now >= r.moveAt+moveWait && slices.ContainsFunc(r.ds[:], func(d *daemon) bool { return d != nil && d.holds() }) {
			r.transfer(i)
		}
		return
	}
}

// transfer has leader i hand its leadership to another replica, as the target's MsgTransferLeader
// would. Each daemon holds the old leader's Read answers until a new owner asks it to re-register,
// or the move ends, so the old owner's answer to an open comes in after the ask. The move's file,
// that open's or else one a reader holds, daemon 0 unlinks, its readers and the opens in flight
// linger, and no session is fenced meanwhile, nor, but in one move in four, a daemon crashed: a
// mount that skips the file at its re-registration, or hands out the open on the old owner's
// answer, lets the new owner free it under a handle.
func (r *fsRun) transfer(i int) {
	m := r.reps[i]
	r.moved, r.movedTerm, r.movedAt, r.moveEnd = uint32(i), m.s.Raft().Term(), r.s.Time(), r.s.Time()+moveFor
	to := uint64(i+1+int(r.rng.Below(2)))%3 + 1
	var msg core.Msg
	msg.Body[0] = core.ProtoGroup
	binary.LittleEndian.PutUint64(msg.Body[1:], runGroup)
	n, err := (&raftpb.Message{Type: raftpb.MsgTransferLeader, From: to, To: uint64(i) + 1, Term: r.movedTerm}).MarshalTo(msg.Body[10:])
	if err != nil {
		panic(err)
	}
	msg.Len, msg.Buf = uint16(10+n), core.NoBuf
	r.s.Node(uint32(i)).Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		m.out.Reset()
		m.s.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: uint32(to - 1)}, Msg: msg}, &m.out)
		return m.finish(ctx, acts)
	})
	var k meta.Key
	victim := uint64(0)
	for _, d := range r.ds {
		for j := range d.held {
			h := &d.held[j]
			if !h.recv || h.ev.Peer.Node != r.moved {
				continue
			}
			h.at = max(h.at, d.n.Context().Now+moveFor)
			_, _, tok, _ := meta.Peek(&h.ev.Msg)
			if s, ok := d.g.reads[tok]; ok && s.rd.Reg == meta.RegOpen && meta.DecodeKey(s.rd.Start, &k) == nil {
				victim = k.Inode
			}
		}
	}
	for _, d := range r.ds {
		for _, pr := range d.procs {
			if victim == 0 && pr.open && pr.id == 0 {
				victim = pr.ino
			}

		}
	}
	f := slices.IndexFunc(r.files[:], func(f runFile) bool { return f.ino == victim })
	if c := r.ds[0]; f < 0 || victim == 0 || !c.ready || !c.n.Up() {
		return
	}
	r.calm, r.crashCalm = true, r.rng.Chance(1, 4)
	for _, d := range r.ds {
		for _, pr := range d.procs {
			if pr.open && (pr.ino == 0 || pr.ino == victim && pr.id == 0) {
				pr.linger, pr.left = lingerFor, max(pr.left, 3)
			}
		}
	}
	r.churn(r.ds[0], &r.files[f])
}

// steady reports whether node id runs the shard's leader before stableEnd, which no fault the run
// injects takes down then; a move does.
func (r *fsRun) steady(id uint32) bool {
	if r.s.Time() >= stableEnd || id >= 3 {
		return false
	}
	m := r.reps[id]
	return m.s != nil && r.s.Node(id).Up() && m.s.Raft().Leader() == uint64(id)+1
}

// rename gives the file named name a new name and no inode, so a request that may still apply to
// the old one touches no file the processes open; it returns the new name, or "" for none.
func (r *fsRun) rename(name []byte) string {
	for i := range r.files {
		if f := &r.files[i]; f.name == string(name) {
			f.name, f.ino = f.name+"'", 0
			return f.name
		}
	}
	return ""
}

// churn has daemon d unlink file f and create it again, as setup does, while processes of both
// daemons may have it open.
func (r *fsRun) churn(d *daemon, f *runFile) {
	if f.ino == 0 {
		return
	}
	d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(f.name)}, createStep(f.name))
	if !d.waiting {
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, d.next) })
	}
}

// createStep is setup's CREATE of name in the root directory.
func createStep(name string) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644)}
}

// pauseStops are the stops a pause draws: every kind but a stop in place on kvm-clock, which no
// lease survives; maxPause is the longest pause.
var pauseStops = []clock.Stop{clock.Suspend, clock.PauseCounted, clock.Restore, clock.HeldMigration}

const maxPause = core.Tick(2_000_000)

// runTable places pool 1's four PGs, of one member each, on disks 1, 2, 3 and 1.
func runTable() chunkstore.Table {
	t := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1}}}
	for i := range 4 {
		t.Pools[0].PGs = append(t.Pools[0].PGs, chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: uint32(i%3) + 1}}, Interval: 1, Activated: 1})
	}
	return t
}

// tend hands each opened device that has not had them since it started or a client node took a
// session the membership of all three, a session table with each client node's session live, and
// the placement table.
func (r *fsRun) tend() {
	for _, dv := range r.devs {
		if dv.log == 0 || r.s.Time() < r.tableAt {
			return
		}
	}
	ds := make([]meta.DiskAddr, 3)
	tbl := runTable()
	for i, dv := range r.devs {
		ds[i] = meta.DiskAddr{Disk: uint32(i) + 1, Log: dv.log, At: devAt(i), Blocks: runBlocks, Reserve: dv.reserve}
	}
	t := r.sessions()
	for i, dv := range r.devs {
		n := r.s.Node(devAt(i).Node)
		if !n.Up() || !dv.opened || dv.table == r.key() {
			continue
		}
		dv.table = r.key()
		o := nodepkg.Output{Member: true, Disks: ds, Table: &tbl,
			Hands: []nodepkg.Hand{{Device: uint64(i) + 1, Table: chunkstore.SessionTable{Version: t.Version, Next: t.Next, Live: t.Live}}}}
		n.Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			dv.out.Reset()
			dv.d.Take(ctx, &o, &dv.out)
			return dv.finish(acts)
		})
	}
	r.ack()
}

// sessions is the session table: each daemon's session live, on its node, from when the daemon
// takes it until its fence, and Next above every session taken.
func (r *fsRun) sessions() chunkstore.SessionTable {
	t := chunkstore.SessionTable{Version: r.version, Next: r.next}
	ds := slices.Clone(r.ds[:])
	slices.SortFunc(ds, func(a, b *daemon) int { return cmp.Compare(a.live, b.live) })
	for _, d := range ds {
		if d.live != 0 {
			t.Live, t.Nodes = append(t.Live, d.live), append(t.Nodes, clientAt[d.k])
		}
	}
	return t
}

// key names the session table: its version, and the starts it knows.
func (r *fsRun) key() uint64 { return r.version<<32 | r.next }

// acked is the session table every device holds, acknowledged, though a daemon may not have taken
// its new session yet, so that its owner refuses the old one's opens.
func (r *fsRun) acked() (chunkstore.SessionTable, bool) {
	for _, d := range r.ds {
		if d == nil || d.takeAt != 0 && !d.ownersFirst {
			return chunkstore.SessionTable{}, false
		}
	}
	for _, dv := range r.devs {
		if dv.table != r.key() {
			return chunkstore.SessionTable{}, false
		}
	}
	t := r.sessions()
	t.Acked = t.Version
	return t, true
}

// ack hands each up replica's server, as a storage node does, the acknowledged session table: the
// opens of the sessions it fenced close.
func (r *fsRun) ack() {
	t, ok := r.acked()
	if !ok {
		return
	}
	for _, m := range r.reps {
		if n := r.s.Node(uint32(m.i)); n.Up() && m.s != nil && m.sess != r.key() {
			m.sess = r.key()
			n.Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
				m.sv.SetSessions(&t, 0)
				m.out.Reset()
				return m.finish(ctx, acts)
			})
		}
	}
}

// current is the state of an up replica that has applied every entry any replica has, if any.
func (r *fsRun) current() *meta.Shard {
	for _, m := range r.reps {
		if m.s == nil || !r.s.Node(uint32(m.i)).Up() {
			continue
		}
		if idx, _ := m.s.Applied(); idx >= r.maxApplied {
			return m.s
		}
	}
	return nil
}

// crashed checks, at a daemon's crash, the chunks written against the current state, and counts it.
func (r *fsRun) crashed() {
	if err := r.purged(); err != nil && r.purgeErr == nil {
		r.purgeErr = err
	}
	r.crashes++
}

// purged checks the chunks the daemon called writes of against the current state; a truncate
// lowers alloc_end below them, which the truncate run's own checks cover.
func (r *fsRun) purged() error {
	s := r.current()
	if s == nil || r.truncating {
		return nil
	}
	return purgeMisses(s.Scan, r.last)
}

// each calls f with each of the current state's keys decoded, as long as f returns nil.
func (r *fsRun) each(f func(k *meta.Key, v []byte) error) error {
	s := r.current()
	if s == nil {
		return nil
	}
	if err := s.Scan(nil, nil, 1<<20, &r.scan); err != nil {
		return err
	}
	for _, kv := range r.scan.KVs {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) != nil || k.Space != meta.SpaceFS {
			continue
		}
		if err := f(&k, kv.Value); err != nil {
			return err
		}
	}
	return nil
}

func (r *fsRun) mtimeKept() error {
	return r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeAttr || k.Inode&(1<<meta.SeqBits-1) == 0 {
			return nil
		}
		var a meta.Attr
		if err := meta.DecodeAttr(v, &a); err != nil {
			return err
		}
		if old, ok := r.mtimes[k.Inode]; ok && a.Mtime < old {
			return fmt.Errorf("inode %x's mtime went from %d to %d", k.Inode, old, a.Mtime)
		}
		r.mtimes[k.Inode] = a.Mtime
		return nil
	})
}

func (r *fsRun) slotsKept() error {
	return r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeEntry {
			return nil
		}
		ino, mode, err := meta.DecodeEntry(v)
		if err != nil {
			return err
		}
		if mode != meta.ModeDir && ino>>meta.SeqBits != k.Inode>>meta.SeqBits {
			return fmt.Errorf("file %x has its entry %q in directory %x", ino, k.Name, k.Inode)
		}
		return nil
	})
}

func (r *fsRun) noCycle() error {
	up := map[uint64]uint64{}
	if err := r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeParent {
			return nil
		}
		p, err := meta.DecodeParent(v)
		up[k.Inode] = p
		return err
	}); err != nil {
		return err
	}
	for _, dir := range slices.Sorted(maps.Keys(up)) {
		d := dir
		for range len(up) + 1 {
			if d = up[d]; d == dir {
				return fmt.Errorf("directory %x is its own ancestor", dir)
			}
		}
	}
	return nil
}

// metaRep is a storage node's MetaStore replica: its shard, the server answering the daemon's
// Txns, and the rounds its disk made durable, which a restart replays.
type metaRep struct {
	r      *fsRun
	i      int
	loop   core.NodeID
	s      *meta.Shard
	sv     *meta.Server
	pair   *leasetest.Pair
	out    meta.Output
	recs   [][]byte
	flight []byte
	// sess is the version of the last session table its server took.
	sess uint64
	// pc sends the punches of the purger it runs while it leads, under its term.
	pc      *chunkstore.Client
	pterm   uint64
	pcout   chunkstore.ClientOutput
	punches []meta.PurgePunch
}

func (m *metaRep) boot(n *sim.Node) {
	if m.s != nil {
		m.s.Close()
	}
	st := raftshard.NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}); err != nil {
		m.r.t.Fatal(err)
	}
	for _, rec := range m.recs {
		if err := st.Replay(disklog.BlobRaftState, append([]byte{1}, rec...)); err != nil {
			m.r.t.Fatal(err)
		}
	}
	rng := n.Fork()
	first := m.s == nil
	m.flight, m.sv, m.sess, m.pc = nil, meta.NewServer(), 0, nil
	// The faults end at runFor, which is as long as recall_timeout.
	m.sv.Recall = meta.SessionLease
	if m.r.plant.noDrain {
		m.sv.PlantNoDrain()
	}
	// Loop 0 of a node hosts no MetaStore replica.
	if k := daemonOf(n.ID()); k >= 0 {
		m.r.bootDaemon(n, k)
	} else {
		n.Start(sim.MachineFunc(sink), nil)
	}
	m.loop = n.Start(sim.MachineFunc(m.onEvent), n.Disk(0))
	n.Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		// A new group's grantors have granted nothing, so they start with no restart wait.
		start := lease.Now(ctx)
		if first {
			start = lease.Time{}
		}
		h, g := lease.NewHolder(lease.DefaultConfig), lease.NewGrantor(lease.DefaultConfig, rng.Uint64(), start)
		cfg := meta.Config{Raft: raftshard.Config{Group: runGroup, ID: uint64(m.i) + 1, Storage: st, Seed: rng.Uint64(), Timer: 1, Holder: h, Grantor: g},
			Tree: lsm.Config{MaxPiece: 64 << 10}}
		var peers []core.NodeID
		for j := range 3 {
			at := core.NodeID{Node: uint32(j), Loop: 1}
			cfg.Raft.Peers = append(cfg.Raft.Peers, raftshard.Peer{ID: uint64(j) + 1, Node: at})
			if j != m.i {
				peers = append(peers, at)
			}
		}
		m.pair = leasetest.New(h, g, peers, rng)
		var err error
		if m.s, err = meta.NewShard(cfg); err != nil {
			m.r.t.Fatal(err)
		}
		m.out.Reset()
		m.s.Start(ctx, &m.out)
		return m.finish(ctx, acts)
	})
}

func (m *metaRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	acts, isLease := m.pair.OnEvent(ctx, ev, acts)
	_, kind, _, _ := meta.Peek(&ev.Msg)
	switch {
	case isLease:
		return acts
	case m.pc != nil && (ev.Kind == core.EvNetRecv && !ev.Msg.Group() || ev.Kind == core.EvTimer && ev.Timer == chunkstore.ClientTimer):
		m.pcout.Reset()
		m.pc.OnEvent(ctx, ev, &m.pcout)
		acts = m.punched(acts)
	case ev.Kind == core.EvNetRecv && !ev.Msg.Group():
		return sink(ctx, ev, acts)
	case ev.Kind == core.EvNetRecv && kind == meta.KindTxn:
		acts = m.sv.Serve(ctx, ev, m.s, &m.out, acts)
	case ev.Kind == core.EvNetRecv && kind == meta.KindRead && m.r.injects(ev.Peer.Node) && m.r.rng.Chance(1, readErrOdds):
		acts = m.r.answerErr(ctx, ev, acts)
	case ev.Kind == core.EvNetRecv && kind == meta.KindRead:
		acts = m.sv.ServeRead(ctx, ev, m.s, acts)
	case ev.Kind == core.EvDiskDone:
		if ev.Err != core.DiskOK {
			panic(ev.Err)
		}
		m.recs, m.flight = append(m.recs, m.flight), nil
		m.s.Durable(ctx, uint64(ev.IO), &m.out)
	default:
		if ev.Kind == core.EvTimer {
			acts = m.pair.Tick(ctx, acts)
		}
		m.s.OnEvent(ctx, ev, &m.out)
	}
	return m.finish(ctx, acts)
}

// readErrOdds is the odds against a replica answering a Read of the processes' with an error.
const readErrOdds = 200

// readErrs are the errors a Read may be answered with, the first two lasting.
var readErrs = [...]error{meta.ErrMalformed, meta.ErrTooLarge, meta.ErrOverloaded, meta.ErrHalted}

// answerErr answers Read ev with one of readErrs.
func (r *fsRun) answerErr(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	group, _, token, _ := meta.Peek(&ev.Msg)
	err := readErrs[r.rng.Below(uint64(len(readErrs)))]
	if lasting(err) {
		k := daemonOf(ev.Peer.Node)
		r.faultAt[k] = append(r.faultAt[k], r.s.Time())
	}
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	if err := meta.EncodeReadAnswer(ctx.Pool, group, &meta.ReadAnswer{Token: token, Err: err}, &a.Msg); err != nil {
		panic(err)
	}
	return append(acts, a)
}

// finish replies the answers, answers the server's ask for a session table once the table is
// acknowledged, proposes the frees, and fences each session the server asks to evict.
func (m *metaRep) finish(ctx *core.Context, acts []core.Action) []core.Action {
	acts = m.sv.Reply(ctx, m.out.Answers, acts)
	m.out.Answers = m.out.Answers[:0]
	if ask := m.sv.FetchSessions(); ask != 0 {
		if t, ok := m.r.acked(); ok {
			m.sv.SetSessions(&t, ask)
		}
	}
	acts = m.sv.Free(ctx, m.s, &m.out, acts)
	if m.r.truncating {
		m.punches = m.sv.Purge(ctx, m.s, &m.out, m.punches[:0])
		acts = m.punch(ctx, acts)
	}
	for _, id := range m.sv.Evictions(nil) {
		for _, d := range m.r.ds {
			if d.live == id && d.n.Up() {
				m.r.evict(d)
			}
		}
	}
	acts = m.sv.Reply(ctx, m.out.Answers, acts)
	acts = append(acts, m.out.Raft.Actions...)
	if f := m.out.Raft.Flush; f != 0 {
		m.flight = raftshard.AppendRound(nil, &m.out.Raft.Round)
		acts = append(acts, core.Action{Kind: core.ActDiskFsync, IO: core.IOID(f)})
	}
	if idx, _ := m.s.Applied(); idx > m.r.maxApplied {
		m.r.maxApplied = idx
	}
	if m.r.truncating {
		m.r.observe()
	}
	return acts
}

// devRep is a storage node's chunk device, its log and reserve noted once it opened.
type devRep struct {
	r       *fsRun
	i       int
	loop    core.NodeID
	d       *nodepkg.Device
	out     nodepkg.DeviceOutput
	log     uint64
	reserve uint64
	opened  bool
	// table is the key of the session table the device was handed.
	table uint64
}

func (dv *devRep) boot(n *sim.Node) {
	dv.opened, dv.table = false, 0
	rng := n.Fork()
	dv.loop = n.Start(sim.MachineFunc(dv.onEvent), n.Disk(0))
	n.Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		cfg := storetest.Config()
		cfg.Log.NoReserve = false
		dv.out.Reset()
		dv.d = nodepkg.NewDevice(ctx, nodepkg.DeviceConfig{Device: uint64(dv.i) + 1, Blocks: runBlocks, Class: "ssd", Loop: 0, Store: cfg,
			Seed: rng.Uint64(), Group: 1, Ctl: core.NodeID{Node: devAt(dv.i).Node, Loop: 1}}, &dv.out)
		return dv.finish(acts)
	})
}

func (dv *devRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	dv.out.Reset()
	dv.d.OnEvent(ctx, ev, &dv.out)
	return dv.finish(acts)
}

func (dv *devRep) finish(acts []core.Action) []core.Action {
	if o := dv.out.Opened; o != nil {
		dv.log, dv.reserve, dv.opened = o.Log, o.Reserve, true
	}
	if dv.out.Failed {
		panic(fmt.Sprintf("device %d failed", dv.i))
	}
	return append(acts, dv.out.Actions...)
}

// daemon is one start of daemon k, on node clientAt[k]: the Mount serving the sim.Mount, whose
// processes start once setup's requests, sent through the same Mount after the Txn that creates
// the root, have unlinked and created the files again.
type daemon struct {
	r      *fsRun
	n      *sim.Node
	k      int
	loop   core.NodeID
	g      *Mount
	out    MountOutput
	mount  *sim.Mount
	frames [][]byte
	ready  bool
	procs  []*runProc
	// steps are setup's requests in order, step the next to send, and advance set once its last
	// reply is in.
	steps   []fuseproto.Request
	step    int
	advance bool
	// waiting is set while setup's last request sent has no reply, and churnAt is when daemon 0 next
	// unlinks a file while its processes run.
	waiting bool
	churnAt core.Tick
	frame   []byte
	// rc sends the root's Txn under rootTok, from a client of its own on the same loop.
	rc      *meta.Client
	rout    meta.RouterOutput
	root    meta.FS
	rootTok uint64
	ans     meta.ReadAnswer
	txn     meta.Txn
	upd     chunkstore.Update
	rp      chunkstore.Response
	held    []heldSend
	// askedAt is when a new owner last asked the daemon to re-register.
	askedAt core.Tick
	// armed is set while readTimer is set, for armedAt.
	armed   bool
	armedAt core.Tick
	ctx     *core.Context
	acts    []core.Action
	// crashAt is when the daemon crashes next and fenceAt when its session is fenced. session is
	// the node's, takeAt when the daemon takes one the devices have first, 0 if none waits, or
	// earlier, while an open's registration is in flight, if takeOnOpen; ownersFirst whether the
	// replicas hold the table that fences the old session before then, so an owner may refuse it
	// first; and refusedIDs the IDs of the writes the devices refused the old session's client since.
	crashAt, fenceAt, takeAt core.Tick
	takeOnOpen, ownersFirst  bool
	// fenceLapse is set when the lapse run fences the daemon once its lease has run out in the
	// lapse it is in, and lapseFenced from that fence until the daemon takes a new session, which
	// it does when it would renew, as a node's renewal learns of its fence.
	fenceLapse, lapseFenced bool
	session                 uint64
	refusedIDs              map[core.RequestID]bool
	// live is the session it took, live in the session table until its fence, 0 from then until it
	// takes the next.
	live uint64
	// leaseEnd is when its session lease ends on CLOCK_BOOTTIME, 0 once it ran out, withheld from
	// when it tells the mount its lease has run out, before it has, until the next renewal, lastPass
	// the time of its last pass, cutUntil until when it cannot renew, and maxWrite the highest chunk
	// write ID it sent.
	leaseEnd, withheld, lastPass, cutUntil core.Tick
	maxWrite                               core.RequestID
	// stopFor is how long the lapse run stops its node, as stop, breaking its connections if
	// stopLost, once a request the kernel queued waits unread, so a resume's dry read finds it.
	stopFor  core.Tick
	stop     clock.Stop
	stopLost bool
	// renewing is set from a resume until its leaseTimer, whose pass renews the lease, as a node's
	// renewal is answered in a pass of its own, after which the mount takes the lease.
	renewing bool
	// resumed is set by a resume until its pass ends, when the run checks the kernel's trust.
	resumed bool
}

// answered reports a Read answer d holds from node id to an open's registration.
func (d *daemon) answered(id uint32) bool {
	return slices.ContainsFunc(d.held, func(h heldSend) bool {
		_, _, tok, _ := meta.Peek(&h.ev.Msg)
		s, ok := d.g.reads[tok]
		return h.recv && h.ev.Peer.Node == id && ok && s.rd.Reg == meta.RegOpen
	})
}

// holds reports a process of d's holding a file, or an open of d's mount in flight.
func (d *daemon) holds() bool {
	return d.ready && (d.registering() || slices.ContainsFunc(d.procs, func(pr *runProc) bool { return pr.open && pr.ino != 0 }))
}

// registering reports an OPEN of d's mount whose registration is in flight.
func (d *daemon) registering() bool {
	return d.g.m != nil && slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.req.Opcode == fuseproto.OpOpen && o.step == 1 })
}

// heldSend is a Read's send, or with recv a Read's answer, that the daemon holds until at.
type heldSend struct {
	a    core.Action
	ev   core.Event
	recv bool
	at   core.Tick
}

// setupUnique is where setup's request uniques start, above any the kernel takes.
const setupUnique = 1 << 40

// metaDisk is the disk of replica i's node, which the shard map names its voter by.
func metaDisk(i int) uint32 { return uint32(11 + i) }

func (r *fsRun) bootDaemon(n *sim.Node, k int) {
	r.incs++
	r.session++
	r.version++
	r.next = r.session + 1
	d := &daemon{r: r, n: n, k: k, g: NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 2*r.incs),
		session: r.session, live: r.session, refusedIDs: map[core.RequestID]bool{}}
	d.crashAt = r.s.Time() + core.Tick(r.rng.Below(uint64(faultGap)))
	d.fenceAt = r.s.Time() + core.Tick(r.rng.Below(uint64(fenceGap)))
	d.churnAt = r.s.Time() + core.Tick(r.rng.Below(uint64(churnGap)))
	router, err := meta.NewRouter(&meta.ShardMap{Groups: []meta.Group{{ID: 1}, {ID: runGroup, Start: []byte{meta.SpaceCtl + 1}, Voters: []meta.Replica{{ID: 1, Node: 0}, {ID: 2, Node: 1}, {ID: 3, Node: 2}}}}}, routerTimer)
	if err != nil {
		r.t.Fatal(err)
	}
	d.rc = meta.NewClient(router, 2*r.incs+1)
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := make([]meta.DiskAddr, 0, 6)
	for i := range 3 {
		d.rc.SetLoop(uint32(i), runGroup, 1)
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: uint32(i) + 1, At: devAt(i)}, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
	}
	// The kernel counts its timeouts in jiffies, which follow CLOCK_MONOTONIC.
	d.mount = sim.NewMount(func() core.Tick { return n.Clock().Read(r.s.Time()).Mono }, r.hist)
	r.ds[k] = d
	for i := range r.files {
		if f := &r.files[i]; k == 0 && (f.ino == 0 || r.rng.Chance(1, 2)) {
			if f.ino != 0 {
				d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(f.name)})
			}
			d.steps = append(d.steps, createStep(f.name))
		}
	}
	d.loop = n.Start(sim.MachineFunc(d.onEvent), nil)
	n.AddActor(d.loop, d)
	for range 4 {
		r.clients++
		r.nodeOf = append(r.nodeOf, k)
		pr := &runProc{d: d, p: d.mount.Process(r.clients - 1), client: r.clients - 1}
		d.procs = append(d.procs, pr)
		n.AddActor(d.loop, pr)
	}
	n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			d.leaseEnd, d.lastPass = d.ctx.Now+runLease, r.s.Time()
			d.g.SetSession(d.ctx, d.session, runLease, &d.out)
			d.g.m.plant, d.g.plant = r.plant, r.plant
			// lastingMissing goes on the second mount only, whose opens' ENOENT the run may excuse.
			d.g.plant.lastingMissing = r.plant.lastingMissing && k == 1
			d.g.SetMembership(d.ctx, []meta.Group{{ID: 1}, plan}, disks, &d.out)
			tbl := runTable()
			d.g.SetTable(d.ctx, &tbl, nil, &d.out)
			d.root.Volume = vol
			if err := d.root.Root(&rootAttr); err != nil {
				panic(err)
			}
			d.sendRoot()
		})
	})
}

// pass runs f as one pass of the daemon's loop, with the pool the mount allocates from, flushes
// what the mount emitted and returns the actions it took.
func (d *daemon) pass(ctx *core.Context, acts []core.Action, f func()) []core.Action {
	c := *ctx
	c.Pool = runPool{BufPool: ctx.Pool, d: d}
	d.ctx, d.acts = &c, acts
	d.out.Reset()
	f()
	d.flush()
	if d.resumed {
		d.resumed = false
		for _, ino := range d.g.m.held {
			if d.mount.Trusts(ino) && d.r.trustErr == nil {
				d.r.trustErr = fmt.Errorf("daemon %d's kernel trusts inode %d's attributes after a resume", d.k, ino)
			}
		}
	}
	if d.g.Fenced() != 0 && d.takeAt != 0 {
		now := d.r.s.Time()
		d.takeAt = now
		d.r.ownerFences++
		d.r.faultAt[d.k] = append(d.r.faultAt[d.k], now)
	}
	for d.advance {
		d.advance = false
		d.out.Reset()
		d.next()
		d.flush()
	}
	for fr, ok := d.mount.Read(); ok; fr, ok = d.mount.Read() {
		d.frames = append(d.frames, fr)
	}
	return d.acts
}

// flush hands each opener the credentials of a process that holds only its request's, writes the
// mount's replies and makes its actions.
func (d *daemon) flush() {
	d.g.Flush(d.ctx, &d.out, func(uint32) *Creds { return &Creds{} }, d.reply)
	for i := range d.out.Actions {
		d.act(&d.out.Actions[i])
	}
}

// act makes action a, holding a Read's send for up to readLatency, and notes the inodes a Txn
// creates and the chunks a write goes to.
func (d *daemon) act(a *core.Action) {
	if a.Kind == core.ActNetSend {
		switch _, kind, _, ok := meta.Peek(&a.Msg); {
		case ok && kind == meta.KindRead && a.Msg.Buf == core.NoBuf:
			d.hold(heldSend{a: *a, at: d.ctx.Now + core.Tick(d.r.rng.Below(uint64(readLatency)))})
			return
		case ok && kind == meta.KindTxn:
			d.created(&a.Msg)
			d.lapseAtRaise()
		case !ok && a.Peer.Node >= devAt(0).Node && a.Peer.Node < firstClient:
			d.wrote(&a.Msg)
		}
	}
	d.acts = append(d.acts, *a)
}

// lapseAtRaise has the lapse run's daemon, one time in two that it sends a WRITE's raise of
// alloc_end, cut off from renewing past its lease's end and, from the next pass, tell the mount no
// lease is left, so the WRITE's chunk write is held. The lease itself runs on to runLease past its
// last renewal: the mount gave the kernel timeouts that reach that far, and a fence waits for it.
func (d *daemon) lapseAtRaise() {
	r, now := d.r, d.r.s.Time()
	if !r.lapsing || now >= rebootsEnd || now < d.cutUntil || d.leaseEnd == 0 || d.ctx.Now >= d.leaseEnd ||
		!slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.req.Opcode == fuseproto.OpWrite && o.step == writeRaise }) || !r.rng.Chance(1, 2) {
		return
	}
	d.cutUntil, d.withheld = now+runLease+1+core.Tick(r.rng.Below(uint64(maxCut-runLease))), d.ctx.Now+1
	d.fenceLapse = r.rng.Chance(1, 2)
}

// created checks that no inode a Txn creates was created by a request of another replay key.
func (d *daemon) created(msg *core.Msg) {
	r := d.r
	if err := meta.DecodeTxn(d.ctx.Pool, msg, &d.txn); err != nil {
		panic(err)
	}
	if d.txn.Replay == nil {
		return
	}
	for _, op := range d.txn.Ops {
		var k meta.Key
		if op.Kind != meta.OpPut || meta.DecodeKey(op.Key, &k) != nil || k.Tag != meta.InodeEntry {
			continue
		}
		ino, _, err := meta.DecodeEntry(op.Value)
		if prev, ok := r.creates[ino]; err == nil && ok && prev != string(d.txn.Replay) && r.idErr == nil {
			r.idErr = fmt.Errorf("inode %x created by request %x and by %x", ino, prev, d.txn.Replay)
		}
		r.creates[ino] = string(d.txn.Replay)
	}
}

// wrote notes the chunk a write goes to and, half the time for a file's first and one time in 32
// for another, crashes the daemon within 3 ms; one time in 16 it fences its session within 1 ms,
// while the write is in flight.
func (d *daemon) wrote(msg *core.Msg) {
	r := d.r
	frame, data := chunkstore.Frame(d.ctx.Pool, msg)
	if kind, err := chunkstore.Peek(frame); err != nil || kind != chunkstore.KindWrite {
		return
	}
	if err := chunkstore.DecodeUpdate(frame, data, &d.upd); err != nil {
		panic(err)
	}
	ino, last := uint64(d.upd.Chunk.Inode), uint64(d.upd.Chunk.Index)
	l, ok := r.last[ino]
	if !ok || l < last {
		r.last[ino] = last
	}
	if r.rng.Chance(1, 32) || !ok && r.rng.Chance(1, 2) {
		d.crashAt = min(d.crashAt, r.s.Time()+core.Tick(r.rng.Below(3000)))
	}
	if r.rng.Chance(1, 16) {
		d.fenceAt = min(d.fenceAt, r.s.Time()+core.Tick(r.rng.Below(1000)))
	}
	if d.upd.ID > d.maxWrite {
		d.maxWrite = d.upd.ID
		if d.left() == 0 && r.lapsedErr == nil {
			r.lapsedErr = fmt.Errorf("daemon %d sent write %d of session %d with no lease left", d.k, d.upd.ID, d.upd.Session)
		}
	}
	if d.takeAt != 0 && d.refusedIDs[d.upd.ID] {
		delete(d.refusedIDs, d.upd.ID)
		r.retried++
	}
	if data == 0 || r.sessionErr != nil {
		return
	}
	id := binary.LittleEndian.Uint64(d.ctx.Pool.Bytes(msg.Buf)[d.upd.Off%core.BlockSize:]) >> 32
	i := slices.IndexFunc(d.procs, func(pr *runProc) bool { return pr.id == id })
	if r.truncating {
		i = -1
		if w := r.tg.writes[id]; w != nil {
			c := r.hist.Ops()[w.op].Client
			i = slices.IndexFunc(d.procs, func(pr *runProc) bool { return pr.client == c })
		}
	}
	if i >= 0 {
		if h := d.g.m.handles[d.procs[i].p.Fh()]; h != nil && h.session != d.upd.Session {
			r.sessionErr = fmt.Errorf("daemon %d sent write %d of a handle of session %d under session %d", d.k, d.upd.ID, h.session, d.upd.Session)
		}
	}
}

// asked takes a new owner's ask to re-register: the old leader's Read answers held for a move come
// in soon after it, so an owner that failed may answer an open after its re-registration.
func (d *daemon) asked() {
	d.askedAt = d.r.s.Time()
	if d.r.moveEnd == 0 || d.r.movedAt > d.askedAt {
		return
	}
	if d.answered(d.r.moved) {
		d.r.late++
	}
	held := d.held
	d.held, d.armed = nil, false
	for _, h := range held {
		if h.recv && h.ev.Peer.Node == d.r.moved {
			h.at = min(h.at, d.ctx.Now+1+core.Tick(d.r.rng.Below(uint64(answerLatency))))
		}
		d.hold(h)
	}
}

// heldFrom reports whether the daemon holds a message from peer, and until when the last: a
// connection delivers in order, so what comes after it is held as long.
func (d *daemon) heldFrom(peer core.NodeID) (core.Tick, bool) {
	var at core.Tick
	held := false
	for _, h := range d.held {
		if h.recv && h.ev.Peer == peer {
			at, held = max(at, h.at), true
		}
	}
	return at, held
}

// release takes every message held from peer, in order, before its connection's loss.
func (d *daemon) release(peer core.NodeID) {
	held := d.held
	d.held = nil
	for _, h := range held {
		if h.recv && h.ev.Peer == peer {
			_, _, tok, _ := meta.Peek(&h.ev.Msg)
			d.answer(&h.ev, tok)
		} else {
			d.held = append(d.held, h)
		}
	}
}

// hold keeps h until its time, arming readTimer for it if the timer is not armed sooner.
func (d *daemon) hold(h heldSend) {
	d.held = append(d.held, h)
	if !d.armed || h.at < d.armedAt {
		d.armed, d.armedAt = true, h.at
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: readTimer, At: h.at})
	}
}

// sendRoot sends the Txn that creates the volume's root, whose failed check on a later start says
// it is there.
func (d *daemon) sendRoot() {
	d.rout.Reset()
	tok, err := d.rc.Txn(d.ctx, &d.root.Txn, &d.rout)
	if err != nil {
		panic(err)
	}
	d.rootTok = tok
	d.routedRoot()
}

// routedRoot makes the root client's actions and, once the root's Txn is answered, sends setup's
// first request, or the Txn again for an answer that promises nothing.
func (d *daemon) routedRoot() {
	d.acts = append(d.acts, d.rout.Actions...)
	for _, a := range d.rout.Answers {
		switch {
		case a.Token != d.rootTok:
		case errResend(a.Err):
			d.sendRoot()
		default:
			d.advance = true
		}
	}
}

// next sends setup's next request, or once none is left lets the processes start, the files
// written by the node's processes of an earlier start left without a writer.
func (d *daemon) next() {
	r := d.r
	if d.step == len(d.steps) {
		if d.ready {
			return
		}
		d.ready = true
		for i := range r.files {
			if f := &r.files[i]; f.writer != nil && f.writer.d.k == d.k {
				f.writer = nil
			}
		}
		return
	}
	d.step++
	d.waiting = true
	rq := d.steps[d.step-1]
	for _, f := range r.files {
		if rq.Opcode == fuseproto.OpUnlink && f.name == string(rq.Name) {
			r.gaps[f.name] = append(r.gaps[f.name], [2]core.Tick{r.s.Time(), 0})
		}
	}
	rq.Unique = setupUnique + 2*uint64(d.step)
	d.frame = fuseproto.AppendRequest(d.frame[:0], &rq)
	if err := d.g.Request(d.ctx, d.realtime(), d.frame, &d.out); err != nil {
		panic(err)
	}
}

// left is the lease's time left that the daemon tells the mount.
func (d *daemon) left() core.Tick {
	if d.withheld != 0 && d.ctx.Now >= d.withheld {
		return 0
	}
	return remaining(d.leaseEnd, d.ctx.Now)
}

func (d *daemon) realtime() int64 { return realtime + int64(d.ctx.Now)*1000 }

// renew hands the mount its session and the lease's time left, counts the daemon's session lease as
// its node's session client would, hands the mount the session and the lease's time left again,
// then a Resumed, reading the kernel's queue dry first, as a node's loop does: the lease runs
// runLease from the daemon's last pass, renewed at each of its passes but while it is cut off from
// the control plane, and ends on a Resumed, renewed no sooner than the next pass, as a renewal is
// a round trip, in a pass of its own. It notes in lapses from when the lease ran out to when it ran again, and arms
// leaseTimer for a cut's end or a resume's next pass, at which it renews.
func (d *daemon) renew(resumed bool) {
	r, now := d.r, d.r.s.Time()
	d.g.SetSession(d.ctx, d.g.session, d.left(), &d.out)
	before := d.g.until > d.ctx.Now
	if d.leaseEnd != 0 && (resumed || d.ctx.Now >= d.leaseEnd) {
		at := now
		if t, ok := d.n.Clock().When(d.lastPass, d.leaseEnd); ok && !resumed {
			at = min(t, now)
		}
		r.lapses[d.k] = append(r.lapses[d.k], [2]core.Tick{at, 0})
		d.leaseEnd = 0
	}
	switch {
	case now < d.cutUntil:
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: d.ctx.Now + d.cutUntil - now})
	case d.lapseFenced:
		if d.takeAt == 0 {
			d.takeAt = now
		}
	case resumed:
		d.renewing = true
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: d.ctx.Now + 1})
	case d.renewing:
	case d.leaseEnd == 0:
		if l := r.lapses[d.k]; len(l) > 0 && l[len(l)-1][1] == 0 {
			l[len(l)-1][1] = now
		}
		fallthrough
	default:
		d.leaseEnd, d.withheld = d.ctx.Now+runLease, 0
	}
	d.lastPass = now
	d.g.SetSession(d.ctx, d.g.session, d.left(), &d.out)
	if resumed {
		n := len(d.g.waiting)
		d.dry()
		if before {
			r.resumeHeld += len(d.g.waiting) - n
		}
		d.g.Resumed(&d.out)
		d.resumed = d.g.m != nil
	}
}

func (d *daemon) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	return d.pass(ctx, acts, func() {
		if ev.Kind == core.EvTimer && ev.Timer == leaseTimer {
			d.renewing = false
		}
		d.renew(ev.Kind == core.EvResumed)
		_, _, tok, _ := meta.Peek(&ev.Msg)
		switch {
		case ev.Kind == core.EvTimer && ev.Timer == leaseTimer:
		case ev.Kind == core.EvTimer && ev.Timer == readTimer:
			d.armed = false
			held := d.held
			d.held = nil
			for _, h := range held {
				switch {
				case h.at > d.ctx.Now:
					d.hold(h)
				case h.recv:
					_, _, tok, _ := meta.Peek(&h.ev.Msg)
					d.answer(&h.ev, tok)
				default:
					d.acts = append(d.acts, h.a)
				}
			}
		case ev.Kind == core.EvTimer && ev.Timer == routerTimer, ev.Kind == core.EvNetRecv && ev.Msg.Group() && tok>>32 == d.rootTok>>32:
			d.rout.Reset()
			d.rc.OnEvent(d.ctx, ev, &d.rout)
			d.routedRoot()
		case ev.Kind == core.EvPeerLost:
			d.release(ev.Peer)
			d.rout.Reset()
			d.rc.OnEvent(d.ctx, ev, &d.rout)
			d.routedRoot()
			d.g.OnEvent(d.ctx, ev, &d.out)
		default:
			if ev.Kind == core.EvNetRecv {
				at, held := d.heldFrom(ev.Peer)
				_, kind, _, ok := meta.Peek(&ev.Msg)
				if ok && kind == meta.KindReadAnswer && d.r.rng.Chance(1, answerOdds) {
					at, held = max(at, d.ctx.Now+1+core.Tick(d.r.rng.Below(uint64(answerLatency)))), true
				}
				if ok && kind == meta.KindReadAnswer && d.r.moveEnd != 0 && ev.Peer.Node == d.r.moved && d.askedAt < d.r.movedAt {
					at, held = max(at, d.ctx.Now+d.r.moveEnd-d.r.s.Time()), true
				}
				if ok && kind == meta.KindReclaim {
					d.asked()
				}
				if held {
					d.hold(heldSend{ev: *ev, recv: true, at: at})
					return
				}
			}
			d.answer(ev, tok)
		}
	})
}

// dry hands the mount every request the kernel queued, as the frontend reads the device dry
// before a resume and a meta answer.
func (d *daemon) dry() {
	for fr, ok := d.mount.Read(); ok; fr, ok = d.mount.Read() {
		d.frames = append(d.frames, fr)
	}
	for _, fr := range d.frames {
		d.request(fr)
	}
	d.frames = d.frames[:0]
}

// request hands the mount a request the kernel queued, checking that it waits while the daemon's
// lease has lapsed.
func (d *daemon) request(fr []byte) {
	n := len(d.g.waiting)
	if err := d.g.Request(d.ctx, d.realtime(), fr, &d.out); err != nil {
		panic(err)
	}
	if d.left() == 0 && len(d.g.waiting) == n && fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) != fuseproto.OpInit && d.r.servedErr == nil {
		d.r.servedErr = fmt.Errorf("daemon %d served request %d of session %d with no lease left", d.k, binary.LittleEndian.Uint64(fr[8:]), d.g.session)
	}
}

// answer hands the mount ev, the kernel's queue read dry first if it is a meta answer, checking
// that a Read answered with an error that lasts fails its request and one answered with any other
// stays in hand to go again.
func (d *daemon) answer(ev *core.Event, tok uint64) {
	r := d.r
	if ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		d.dry()
	}
	if ev.Kind == core.EvNetRecv && d.takeAt != 0 && ev.Peer.Node >= devAt(0).Node && ev.Peer.Node < firstClient {
		frame, data := chunkstore.Frame(d.ctx.Pool, &ev.Msg)
		if chunkstore.DecodeResponse(frame, data, &d.rp) == nil && d.rp.Kind == chunkstore.KindReply && d.rp.Status == chunkstore.StatusRefused {
			d.refusedIDs[d.rp.ID] = true
			r.refused++
		}
	}
	_, kind, _, _ := meta.Peek(&ev.Msg)
	h, sent := d.g.reads[tok]
	if sent && h.group != 0 {
		if h.rd.Reg == meta.RegReopen {
			r.reopens++
		}
		d.g.OnEvent(d.ctx, ev, &d.out)
		return
	}
	if ev.Kind != core.EvNetRecv || kind != meta.KindReadAnswer || !sent || meta.DecodeReadAnswer(d.ctx.Pool, &ev.Msg, &d.ans) != nil || d.ans.Err == nil {
		d.g.OnEvent(d.ctx, ev, &d.out)
		return
	}
	mt, err := h.token, d.ans.Err
	d.g.OnEvent(d.ctx, ev, &d.out)
	if _, still := d.g.reads[tok]; still {
		return
	}
	_, waits := d.g.m.waits[mt]
	switch {
	case waits == lasting(err) && r.readErr == nil:
		r.readErr = fmt.Errorf("a Read answered %v left its request waiting: %v", err, waits)
	case waits:
		r.transient++
	default:
		r.lasting++
	}
}

// reply writes a reply to the mount, or takes a setup reply and sends setup's next request.
func (d *daemon) reply(frame []byte) {
	if binary.LittleEndian.Uint64(frame[8:]) < setupUnique {
		// Setup's requests, which the kernel never sent, open files it may not hold.
		if err := d.mount.Write(frame); err != nil && !errors.Is(err, sim.ErrNoInode) {
			panic(fmt.Sprintf("the mount refused a reply: %v", err))
		}
		if t, left := d.mount.Longest(), remaining(d.leaseEnd, d.ctx.Now); t > left && d.r.timeoutErr == nil {
			d.r.timeoutErr = fmt.Errorf("daemon %d gave a timeout of %d µs with %d µs of its lease left", d.k, t, left)
		}
		return
	}
	h, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		panic(err)
	}
	d.waiting, d.advance = false, true
	rq := d.steps[d.step-1]
	if h.Error != 0 && d.ready {
		// A fault failed a churn request, which may still apply.
		if name := d.r.rename(rq.Name); name != "" {
			d.steps = append(d.steps[:d.step], createStep(name))
		}
		return
	}
	if rq.Opcode == fuseproto.OpCreate {
		if h.Error != 0 {
			panic(fmt.Sprintf("setup's create of %q failed with errno %d", rq.Name, -h.Error))
		}
		e, err := fuseproto.DecodeEntry(body[:min(len(body), 128)])
		if err != nil {
			panic(err)
		}
		if g := d.r.gaps[string(rq.Name)]; len(g) > 0 && g[len(g)-1][1] == 0 {
			g[len(g)-1][1] = d.r.s.Time()
		}
		for i := range d.r.files {
			if f := &d.r.files[i]; f.name == string(rq.Name) {
				f.ino = e.NodeID
			}
		}
		o, err := fuseproto.DecodeOpen(body[128:])
		if err != nil {
			panic(err)
		}
		d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, Fh: o.Fh})
	}
}

// Ready reports a request the kernel queued, which the daemon reads in order.
func (d *daemon) Ready() bool { return len(d.frames) > 0 }

func (d *daemon) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return d.pass(ctx, acts, func() {
		d.renew(false)
		if len(d.frames) == 0 {
			return
		}
		fr := d.frames[0]
		d.frames = d.frames[1:]
		d.request(fr)
	})
}

// injects reports whether faults that fail system calls are injected on the daemon now: while its
// processes run, before the quiet time.
func (d *daemon) injects() bool { return d.ready && d.r.s.Time() < runFor }

// injects reports whether faults that fail system calls are injected now on node id's daemon, if
// it runs one.
func (r *fsRun) injects(id uint32) bool {
	k := daemonOf(id)
	return k >= 0 && r.ds[k].injects()
}

// fence fences d's session: half the time the daemon takes a new one at once and tend hands the
// devices the table after, half of those times up to fenceLag later, and half the time tend hands
// the devices the table first, and one time in four the replicas too, and the daemon takes a new
// session up to takeLag past ClientRetryAfter, or one time in four past the fence, half of those times at an open's registration
// in flight, or once an owner refuses the old session as fenced, if either comes first.
func (r *fsRun) fence(d *daemon) {
	r.version++
	d.live = 0
	if r.rng.Chance(1, 2) {
		if d.takeAt == 0 {
			r.untaken[d.k] = append(r.untaken[d.k], [2]core.Tick{r.s.Time(), 0})
			wait := chunkstore.ClientRetryAfter
			if r.rng.Chance(1, 4) {
				wait = 0
			}
			d.takeAt = r.s.Time() + 1 + wait + core.Tick(r.rng.Below(uint64(takeLag)))
			d.takeOnOpen, d.ownersFirst = r.rng.Chance(1, 2), r.rng.Chance(1, 4)
		}
		return
	}
	if r.rng.Chance(1, 2) && r.tableAt <= r.s.Time() {
		r.tableAt = r.s.Time() + 1 + core.Tick(r.rng.Below(uint64(fenceLag)))
	}
	r.take(d)
}

// evict fences d's session: at once, or in the truncate run as the control plane does, once the
// daemon, cut off from renewing until past its lease's end, has let its lease run out, since a
// drain that ends at the fence relies on the fenced daemon committing nothing after it.
func (r *fsRun) evict(d *daemon) {
	if !r.truncating {
		r.fence(d)
		return
	}
	d.cutUntil = max(d.cutUntil, r.s.Time()+runLease+1+core.Tick(r.rng.Below(uint64(maxCut-runLease))))
	d.fenceLapse = true
}

// take hands daemon d its node's session, abandoning the old one's chunk client.
func (r *fsRun) take(d *daemon) {
	if u := r.untaken[d.k]; d.takeAt != 0 && len(u) > 0 && u[len(u)-1][1] == 0 {
		u[len(u)-1][1] = r.s.Time()
	}
	r.session++
	if d.lapseFenced {
		r.lapseFences++
	}
	d.takeAt, d.session, d.live, d.lapseFenced, r.next = 0, r.session, r.session, false, r.session+1
	clear(d.refusedIDs)
	r.faultAt[d.k] = append(r.faultAt[d.k], r.s.Time())
	r.takes[d.k] = append(r.takes[d.k], r.s.Time())
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			if d.g.cl.Pending() > 0 {
				r.abandons++
			}
			old := d.g.cl.LastID()
			r.heldTaken += len(d.g.writes)
			if d.g.cl.Pending() > 0 && r.s.Time() < r.tableAt {
				r.lateTables++
			}
			d.g.SetSession(d.ctx, d.session, d.left(), &d.out)
			if d.leaseEnd == 0 {
				d.renew(false)
			}
			if d.g.cl.LastID() < old && r.idsErr == nil {
				r.idsErr = fmt.Errorf("session %d's chunk client starts at ID %d, below the old one's %d", d.session, d.g.cl.LastID(), old)
			}
		})
	})
}

// runProc is a process of the mount: it opens a file, reads it, reads it through a mapping, or as
// the file's one writer writes it whole and fsyncs, then closes it, idle up to 2 ms between calls.
type runProc struct {
	d             *daemon
	p             *sim.Process
	open, closing bool
	file          int
	id            uint64
	written, size int64
	// writing is set while its last call is a write, whose bytes that did not land go again.
	writing bool
	left    int
	wake    core.Tick
	// client is its number in the history, op the index of its last call, and failed set once a
	// call failed, after which it stops. name and ino are the name it opened and the inode of the
	// file it holds, and openAt when it sent that open.
	client uint32
	op     int
	failed bool
	name   string
	ino    uint64
	openAt core.Tick
	// linger is the most a lingering handle waits before each call.
	linger core.Tick
	// truncAt is when its last truncate of the file it holds returned.
	truncAt core.Tick
}

func (pr *runProc) Ready() bool {
	return pr.d.ready && !pr.failed && !pr.p.Busy() && pr.d.n.Context().Now >= pr.wake
}

func (pr *runProc) Wake() (core.Tick, bool) { return pr.wake, pr.d.ready && !pr.failed && !pr.p.Busy() }

func (pr *runProc) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return pr.d.pass(ctx, acts, func() {
		before := len(pr.d.r.hist.Ops())
		pr.next()
		if len(pr.d.r.hist.Ops()) > before {
			pr.op = before
		}
		pr.wake = ctx.Now + core.Tick(pr.d.r.rng.Below(2000))
		if pr.linger != 0 && pr.open {
			pr.wake += core.Tick(pr.d.r.rng.Below(uint64(pr.linger)))
		}
	})
}

func (pr *runProc) next() {
	r, p := pr.d.r, pr.p
	if pr.writing {
		op := r.hist.Ops()[pr.op]
		pr.written, pr.writing = int64(op.Input[1]), false
		if p.Errno == 0 {
			pr.written += int64(op.Output[1])
		}
	}
	if pr.open && pr.ino == 0 && p.Errno == 0 {
		pr.ino = r.hist.Ops()[pr.op].Output[1]
		if pr.id != 0 {
			pr.size = max(pr.size, r.sizes[pr.ino])
		}
	}
	if p.Errno != 0 {
		op := r.hist.Ops()[pr.op]
		if !r.excused(pr, op, p.Errno) {
			if r.errnoErr == nil {
				r.errnoErr = fmt.Errorf("client %d's system call %+v failed with errno %d", pr.client, op, p.Errno)
			}
			pr.failed = true
			return
		}
		pr.failedUnder(op)
	}
	if pr.closing {
		if f := &r.files[pr.file]; f.writer == pr {
			f.writer = nil
		}
		pr.open, pr.closing, pr.id, pr.ino = false, false, 0, 0
	}
	if r.truncating {
		pr.truncNext()
		return
	}
	rng := r.rng
	switch {
	case !pr.open:
		pr.file, pr.open, pr.left = int(rng.Below(2)), true, int(rng.Range(1, 4))
		f := &r.files[pr.file]
		if f.ino == 0 {
			pr.open = false
			return
		}
		flags := uint32(0)
		if f.writer == nil && rng.Chance(1, 2) {
			r.ids++
			f.writer, pr.id, pr.written, flags = pr, r.ids, 0, 2
			pr.size = 8 * int64(rng.Range(1, 1536))
		}
		pr.name, pr.openAt, pr.linger = f.name, r.s.Time(), 0
		if r.lapsing && flags == 0 && r.s.Time() < pr.d.cutUntil {
			pr.linger = runLease
		}
		p.Open(f.name, flags)
	case pr.id != 0 && pr.written < pr.size && (pr.left == 0 || rng.Chance(3, 4)):
		n := min(pr.size-pr.written, 8*int64(rng.Range(1, 1024)))
		p.Write(pr.written, words(pr.id, pr.written, int(n)))
		pr.written, pr.writing = pr.written+n, true
		r.sizes[pr.ino] = max(r.sizes[pr.ino], pr.written)
	case pr.left > 0:
		pr.left--
		off, n := 8*int64(rng.Below(uint64(r.sizes[pr.ino]+sim.PageSize)/8)), 8*int(rng.Range(1, 1024))
		switch k := rng.Below(5); {
		case k == 0 && pr.id != 0:
			p.Fsync()
		case k < 2:
			p.MapRead(off, n)
		default:
			p.Read(off, n)
		}
	default:
		p.Close()
		pr.closing = true
	}
}

// failedUnder takes back an open that failed under a fault: the process holds no file. A process
// whose handle fails as its daemon took a new session since its open closes it next.
func (pr *runProc) failedUnder(op sim.Op) {
	r := pr.d.r
	if op.Input[0]&0xff == sim.FileOpen {
		if f := &r.files[pr.file]; f.writer == pr {
			f.writer = nil
		}
		pr.open, pr.id, pr.ino = false, 0, 0
	}
	if pr.open && r.fenced(pr, op) {
		pr.size, pr.left = pr.written, 0
	}
}

// fenced reports a call on a handle opened before its daemon last took a new session, which fails.
func (r *fsRun) fenced(pr *runProc, op sim.Op) bool {
	return within(r.takes[pr.d.k], pr.openAt, op.Complete)
}

// excused reports a call that failed with errno under a fault the run injected: EIO under a fault
// on the process's node or on a handle its daemon's new session fenced; EIO or ENOENT on a file
// unlinked since its open while the replicas may hold a fence its daemon has not taken, as its
// owner may free the file while the daemon still serves it; and, for daemon 1, which runs no
// setup, ENOENT from an open overlapping a gap of the name it opened.
func (r *fsRun) excused(pr *runProc, op sim.Op, errno int32) bool {
	k := pr.d.k
	if errno == int32(EIO) && (r.faulted(k, op.Invoke, op.Complete) || r.fenced(pr, op)) {
		return true
	}
	if (errno == int32(EIO) || errno == int32(ENOENT)) && slices.ContainsFunc(r.untaken[k], func(u [2]core.Tick) bool {
		return u[0] <= op.Complete && (u[1] == 0 || u[1] >= op.Invoke)
	}) && slices.ContainsFunc(r.gaps[pr.name], func(g [2]core.Tick) bool {
		return g[0] <= op.Complete && (g[1] == 0 || g[1] >= pr.openAt)
	}) {
		return true
	}
	if errno != int32(ENOENT) {
		return false
	}
	if op.Input[0]&0xff != sim.FileOpen {
		return false
	}
	for _, g := range r.gaps[pr.name] {
		if g[0] <= op.Complete && (g[1] == 0 || g[1] >= op.Invoke) {
			return true
		}
	}
	return false
}

// unfaulted is the history with each read that succeeded asking for what it got if a fault on its
// node overlapped it or its daemon took a new session since its handle's open, as either may cut
// it short, every word it returned still checked; and with each close of a handle its daemon's
// new session fenced failed, as the writes the fence failed did not land, though a close with
// nothing to flush reaches no daemon to fail.
func (r *fsRun) unfaulted() []sim.Op {
	ops := slices.Clone(r.hist.Ops())
	opened := make([]core.Tick, r.clients)
	for i := range ops {
		op := &ops[i]
		k := r.nodeOf[op.Client]
		switch kind := op.Input[0] & 0xff; {
		case kind == sim.FileOpen:
			opened[op.Client] = op.Invoke
		case (kind == sim.FileRead || kind == sim.FileMapRead) && op.Output[0] == 0 &&
			(r.faulted(k, op.Invoke, op.Complete) || within(r.takes[k], opened[op.Client], op.Complete)):
			op.Input[2] = op.Output[1]
		case kind == sim.FileClose && within(r.takes[k], opened[op.Client], op.Complete):
			op.Output[0] = uint64(EIO)
		}
	}
	return ops
}

// reopened is ops with an open of a handle's file put in before each read of it that a lapse of
// its node's lease bounds, and each operation's index in ops. No timeout the kernel holds reaches
// past the lease's end, nor, through a resume's drop, past a suspend, and every attribute reply
// it takes after that the daemon fetched once the lease ran again. So a read invoked after the
// lease ran out, through a handle whose open returned before, sees every close before it was
// invoked or the lease ran again, whichever came first, as a handle opened then would. Handles
// that wrote, and handles opened before their daemon took a new session, which fail, are left as
// they are, and mapped reads through a mapping made before such an open are dropped: the kernel
// serves a mapping's cached pages without asking the daemon (fuse_file_vm_ops' filemap_fault), as
// the design's exception for mapped pages says, while a mapping made after it is sized by an fstat
// that revalidates the attributes, and so drops changed pages, as a read does.
func (r *fsRun) reopened(ops []sim.Op) ([]sim.Op, []int) {
	type handle struct {
		ino                       uint64
		open, done, since, mapped core.Tick
		wrote                     bool
	}
	out, at := make([]sim.Op, 0, len(ops)), make([]int, 0, len(ops))
	hs := map[uint32]*handle{}
	for i, op := range ops {
		k, h := r.nodeOf[op.Client], hs[op.Client]
		switch op.Input[0] & 0xff {
		case sim.FileOpen:
			delete(hs, op.Client)
			if op.Done && op.Output[0] == 0 {
				hs[op.Client] = &handle{ino: op.Output[1], open: op.Invoke, done: op.Complete, since: op.Invoke}
			}
		case sim.FileWrite:
			if h != nil {
				h.wrote = true
			}
		case sim.FileClose:
			delete(hs, op.Client)
		case sim.FileMapRead:
			if h != nil && h.mapped == 0 {
				h.mapped = op.Invoke
			}
			if h != nil && h.since > h.open && h.mapped < h.since {
				continue
			}
		case sim.FileRead:
			if h == nil || h.wrote || within(r.takes[k], h.open, op.Invoke) {
				break
			}
			var b core.Tick
			for _, l := range r.lapses[k] {
				if l[0] > max(h.since, h.done) && l[0] <= op.Invoke {
					b = op.Invoke
					if l[1] != 0 {
						b = min(b, l[1])
					}
				}
			}
			if b > h.since {
				h.since = b
				out = append(out, sim.Op{Client: op.Client, Invoke: b, Complete: b, Done: true, Input: [sim.OpWords]uint64{sim.FileOpen}, Output: [sim.OpWords]uint64{0, h.ino}})
				at = append(at, i)
			}
		}
		out, at = append(out, op), append(at, i)
	}
	return out, at
}

// faulted reports whether a fault that may fail a system call was injected on client node k from
// invoke to complete.
func (r *fsRun) faulted(k int, invoke, complete core.Tick) bool {
	return within(r.faultAt[k], invoke, complete)
}

// within reports whether any of ts, in order, falls in [from, to].
func within(ts []core.Tick, from, to core.Tick) bool {
	i, _ := slices.BinarySearch(ts, from)
	return i < len(ts) && ts[i] <= to
}

// orphansKept checks that no file a process of a running daemon holds, not closing, is freed while
// the mount counts its handle under the mount's session. It counts the orphans freed.
func (r *fsRun) orphansKept() error {
	if r.current() == nil {
		return nil
	}
	clear(r.inodes)
	if err := r.each(func(k *meta.Key, v []byte) error {
		switch k.Tag {
		case meta.InodeAttr:
			r.inodes[k.Inode] = true
		case meta.SlotOrphan:
			r.orphaned[k.ID] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for ino := range r.orphaned {
		if !r.inodes[ino] {
			delete(r.orphaned, ino)
			r.frees++
		}
	}
	for _, d := range r.ds {
		if d == nil || !d.n.Up() || d.g.m == nil {
			continue
		}
		m := d.g.m
		for _, pr := range d.procs {
			if !pr.open || pr.closing || pr.ino == 0 || r.inodes[pr.ino] {
				continue
			}
			if h := m.handles[pr.p.Fh()]; h != nil && h.session == m.cfg.Session && h.session == d.live {
				return fmt.Errorf("at %d inode %x was freed while daemon %d's client %d has it open", r.s.Time(), pr.ino, d.k, pr.client)
			}
		}
	}
	return nil
}

// words is n bytes at off as a handle id writes them for CloseToOpen.
func words(id uint64, off int64, n int) []byte {
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], id<<32|uint64(off+int64(i))/8)
	}
	return b
}

// runPool is the pool the daemon's mount allocates from. While the run injects faults it refuses
// one allocation in allocOdds, and it frees a buffer only after copying it into each send of it still
// in the network.
type runPool struct {
	core.BufPool
	d *daemon
}

// allocOdds is the odds against an allocation being refused.
const allocOdds = 100

func (p runPool) Alloc(n int) (core.IOBuf, error) {
	if r := p.d.r; p.d.injects() && r.rng.Chance(1, allocOdds) {
		r.faultAt[p.d.k] = append(r.faultAt[p.d.k], r.s.Time())
		return core.NoBuf, &core.PoolExhaustedError{Requested: n}
	}
	return p.BufPool.Alloc(n)
}

func (p runPool) Free(b core.IOBuf) {
	p.d.r.s.Detach(p.d.n.ID(), b)
	p.BufPool.Free(b)
}

// The processes of two mounts, one on a client-only node and one on storage node 2, against a
// three-replica shard and three chunk replicas, across partitions, storage nodes rebooted, nodes
// paused and the daemons crashed and restarted: histories of opens by path keep close-to-open
// across the nodes, every system call succeeds, no inode is handed out twice, no mtime goes
// backwards, every file's entry is in its directory's slot, no directory is its own ancestor, at
// each daemon crash every chunk it wrote lies below alloc_end or in its purge entry, no orphan is
// freed while a process holds it through a handle of its daemon's session, and at the end of the
// quiet time no system call or request has waited past liveWait. Every ten seeds take each fault
// path 100 times, but the devices refuse a fenced session's live client 75 writes and the old
// client sends 20 of them again: a handle a fence leaves behind fails and its process closes it, so
// few writes are in flight at a fence; the checks see 20 orphans freed; across the leader moves the
// mounts re-register 25 open files, 15 times an open the old owner answered comes in after the new
// owner's ask, 10 times an owner refuses a fenced session the daemon has not yet left, and 50 times
// a daemon takes its new session with chunk writes in flight before the devices hold the table that
// fences the old one, so the new session's writes wait for it. The floors count twenty seeds, since
// how many files are open at a move swings from one ten to the next by half.
func TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes(t *testing.T) {
	var abandons, lasting, transient, refused, retried, frees, reopens, late, ownerFences, lateTables int
	seeds.Run(t, 1, 20, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if n := len(r.hist.Ops()); n < 200 || r.crashes == 0 {
			t.Fatalf("seed %d: %d operations, %d daemon crashes", seed, n, r.crashes)
		}
		abandons, lasting, transient = abandons+r.abandons, lasting+r.lasting, transient+r.transient
		refused, retried, frees = refused+r.refused, retried+r.retried, frees+r.frees
		reopens, late = reopens+r.reopens, late+r.late
		ownerFences, lateTables = ownerFences+r.ownerFences, lateTables+r.lateTables
	})
	if seeds.Default() && (abandons < 200 || lasting < 200 || transient < 200 || refused < 150 || retried < 40 || frees < 40 || reopens < 50 || late < 30 || ownerFences < 20 || lateTables < 100) {
		t.Fatalf("%d fences abandoned chunk I/O in flight, %d Reads failed and %d went again; devices refused a fenced session's live client %d writes, %d sent again; %d orphans freed; %d files re-registered, %d opens answered by an old owner after an ask; %d owners refused a session first; %d new sessions took with writes in flight before the devices held their table", abandons, lasting, transient, refused, retried, frees, reopens, late, ownerFences, lateTables)
	}
}

// Planted, each of the mount's bugs under the fault that reaches it fails the run: a fenced
// session's chunk client numbering from 0, whose requests late answers to the old one's match;
// the old client's parts left in flight, and the chunks of a call the chunk client refused left
// uncompleted, either leaving a request waiting; a Read answered with an error that lasts sent
// again; a regular file's entry cached, so an open on one node skips the LOOKUP that brings
// the other's close; attributes fetched before another node's commit written for a LOOKUP
// read after it, their answer held up behind that LOOKUP; on the second mount, a Read answered
// with an error that lasts taken as finding no key, an open failing ENOENT outside any gap of its
// name; an open not registered at the owner, an open holding its inode only behind a release in
// flight, an open handed out though registered under a session the mount has since left, a new
// owner's ask to re-register answered with no file, and an open the old owner answered before a
// leader move handed out on that answer, each letting the owner free an orphan a process holds
// through a handle of its daemon's session; and a handle of a session the mount left still served,
// whose read finds its file freed and fails ENOENT.
func TestPlantedMountBugsFailTheMountsRun(t *testing.T) {
	for _, c := range []struct {
		p    plants
		seed uint64
		inv  string
	}{
		{plants{noIDBase: true}, 1, invIDs},
		{plants{noAbandon: true}, 3, invLive},
		{plants{dropRefused: true}, 16, invLive},
		{plants{retryLasting: true}, 1, invReadErr},
		{plants{entryCached: true}, 3, invCloseToOpen},
		{plants{staleKept: true}, 24, invCloseToOpen},
		{plants{lastingMissing: true}, 1, invErrno},
		{plants{noRegister: true}, 2, invOrphanOpen},
		{plants{openUnheld: true}, 5, invOrphanOpen},
		{plants{handOutStale: true}, 63, invOrphanOpen},
		{plants{noReclaim: true}, 11, invOrphanOpen},
		{plants{handOutFirst: true}, 7, invOrphanOpen},
		{plants{fencedServed: true}, 4, invErrno},
	} {
		r := newFSRun(t, c.seed, c.p)
		r.inv.Only(c.inv)
		if err := r.run(); err == nil || !strings.Contains(err.Error(), c.inv) {
			t.Errorf("planted %+v, seed %d: %v", c.p, c.seed, err)
		}
	}
}

// Planted, a raise of alloc_end after the chunk write past it leaves, at a daemon crash between
// them, a chunk that neither alloc_end nor the purge entry of its file covers; seed 1 catches it.
func TestARaiseAfterItsChunkWriteFailsTheMountsRun(t *testing.T) {
	r := newFSRun(t, 1, plants{raiseAfterWrite: true})
	r.inv.Only(invPurgeMisses)
	if err := r.run(); err == nil || !strings.Contains(err.Error(), invPurgeMisses) {
		t.Fatalf("the planted run gave %v", err)
	}
}

// The mount's run with its client nodes' session leases lapsing up to runLease apart, a daemon cut
// off from renewing or its node suspended, also as it raises a file's alloc_end, while the cut
// node's readers hold their files across the lapse and the other node writes them, and half the
// time the lapsed session fenced, the daemon taking a new one when it would renew: every invariant
// holds, close-to-open counting each read through a handle opened before a lapse as opened when it
// ended or was read, whichever came first. Over its ten seeds 20 daemons are fenced in a lapse, a
// take finds 3 chunk writes held, and a resume's dry read holds a request read while the mount
// held lease from before the resume, the node's stop drawn half the time to start while a request
// waits unread.
func TestTheMountsLapseRunKeepsItsInvariants(t *testing.T) {
	var fences, held, resumed int
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.lapsing = true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		fences, held, resumed = fences+r.lapseFences, held+r.heldTaken, resumed+r.resumeHeld
	})
	if seeds.Default() && (fences < 20 || held < 3 || resumed < 1) {
		t.Fatalf("%d daemons fenced in a lapse, %d held chunk writes at a take, %d requests held by a resume's dry read under the lease from before it", fences, held, resumed)
	}
}

// Planted, each of the lease's rules fails the lapse run: a timeout given past the lease's end, so
// a cut node's kernel would serve pages older than a close another node made before its read
// (recall's neg-attr-past-lease); no drop of the kernel's cache on a resume, so a suspended node's
// kernel, whose timeouts stood still, trusts the attributes of an open file; and a chunk write
// sent while the lease lapsed.
func TestPlantedLeaseBugsFailTheLapseRun(t *testing.T) {
	for _, c := range []struct {
		p    plants
		seed uint64
		inv  string
	}{
		{plants{attrPastLease: true}, 2, invTimeout},
		{plants{keepOnResume: true}, 1, invResumeTrust},
		{plants{writeLapsed: true}, 1, invLapsedWrite},
	} {
		r := newFSRun(t, c.seed, c.p)
		r.lapsing = true
		r.inv.Only(c.inv)
		if err := r.run(); err == nil || !strings.Contains(err.Error(), c.inv) {
			t.Errorf("planted %+v, seed %d: %v", c.p, c.seed, err)
		}
	}
}

// A router output that carries both a Read's answer and a Txn's hands out both, though the Read's
// answer, an UNLINK's entry found, moves the UNLINK on to a call whose own pass through the router
// takes an output of its own.
func TestOneRouterOutputHandsOutAReadsAnswerAndATxns(t *testing.T) {
	r := newFSRun(t, 2, plants{})
	var tok, ino uint64
	var key []byte
	for tok == 0 {
		if r.s.Time() >= runFor {
			t.Fatal("no setup UNLINK read its entry")
		}
		r.faults()
		r.s.Step()
		r.tend()
		g := r.ds[0].g
		for _, k := range slices.Sorted(maps.Keys(g.reads)) {
			h := g.reads[k]
			if w, ok := g.m.waits[h.token]; ok && w.o.req.Opcode == fuseproto.OpUnlink {
				for _, f := range r.files {
					if f.name == string(w.o.req.Name) {
						tok, ino, key = k, f.ino, bytes.Clone(h.rd.Start)
					}
				}
			}
		}
	}
	const other = ^uint64(0)
	d := r.ds[0]
	g := d.g
	g.txns[other] = other
	before := len(g.reads) + len(g.txns)
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			g.routed(d.ctx, func(o *meta.RouterOutput) {
				o.Reads = append(o.Reads, meta.ReadAnswer{Token: tok, KVs: []meta.KV{{Key: key, Value: meta.AppendEntry(nil, ino, meta.ModeFile)}}})
				o.Answers = append(o.Answers, meta.Answer{Token: other, Result: meta.Result{FailedCheck: -1}})
			})
		})
	})
	if _, ok := g.txns[other]; ok {
		t.Fatal("the Txn's answer was lost")
	}
	if after := len(g.reads) + len(g.txns); after < before-1 {
		t.Fatalf("the UNLINK went on to nothing: %d reads and Txns in flight, %d before", after, before)
	}
}
