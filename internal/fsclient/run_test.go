package fsclient

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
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
	invDirs         = "each directory's P names the one directory holding its entry, and its nlink is 2 plus its subdirectories"
	invErrno        = "every system call of the run succeeds, or fails EIO under a fault injected while it ran, or, a read or copy, since its handle opened, or, writing back, any call but an open or a write that does not sync ENOSPC under a refused flush since its handle opened or last failed"
	invLossReported = "a write lost after it was acknowledged fails the next fsync or close of each handle of its file open on its node then, and the next fsync of one opened before an fsync reported it"
	invLive         = "once faults heal, no system call or request waits longer than liveWait, or than that past the end of the purge it may wait for or the file's last change, or than callWait in all"
	invSettled      = "once faults heal, no purge entry stays pending longer than purgeWait after its last cut"
	invIDs          = "a fenced session's chunk client numbers its requests above every ID the old one took"
	invReadErr      = "a Read answered with an error that lasts fails its request, and one answered with any other goes again"
	invOrphanOpen   = "an orphaned inode is never freed while a live session has it open"
	invLapsedWrite  = "no chunk write is first sent while its daemon's session lease has lapsed"
	invWriteSession = "no chunk write is sent under a session other than its handle's"
	invTimeout      = "no entry or attribute timeout a reply gives reaches past its daemon's session lease"
	invLapsedServe  = "no request the kernel queued is served while its daemon's session lease has lapsed"
	invResumeTrust  = "after a resume the kernel trusts the attributes of no file its mount holds open"
	invWedged       = "no notification a daemon writes waits on a request it has not answered"
	invOwnWrites    = "a read on a node returns, over the bytes a write on that node returned before it, that write's words or a later writer's"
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
	// callWait is how long a system call or a request may wait from settleFrom, whatever purges end
	// meanwhile.
	callWait = core.Tick(1_000_000)
	// runLease is a daemon's session lease from its last renewal, maxCut the longest it is cut off
	// from renewing, and leaseTimer its timer for the cut's end.
	runLease                = core.Tick(1_000_000)
	maxCut                  = 2 * runLease
	leaseTimer core.TimerID = 0x66736c73
)

// daemonLease is a daemon's session lease as its holder counts it, on both clocks: runLease less
// lease_drift from a renewal, renewed every tenth of it, its first bound a microsecond after a
// start or a resume. Resume is 0: the run's only stops are its own, past core.ResumeThreshold.
var daemonLease = lease.Config{Lease: runLease, Heartbeat: runLease / 10, RateGap: 1, Window: lease.DefaultConfig.Window,
	Drift: lease.DefaultConfig.Drift, MaxMargin: lease.DefaultConfig.MaxMargin}

// leaseGrantor is the grantor a daemon's holder names; the daemon grants itself at once, on its raw clock.
var leaseGrantor core.NodeID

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
	// unready plants a mount set up in the last 5 s of the faults, or after, that never becomes ready.
	unready bool
	// kernel is the release every mount plays, and adversary, when set, the source of the
	// liberties each takes (sim.Mount.Adversary), both drawn from the seed apart from rng.
	kernel    sim.Kernel
	adversary *core.Rand
	// tape records the run's calls and faults, for the steps a failure names.
	tape *sim.Tape
	// conform, when set, keeps the daemons' file steps for scripts/conform.sh.
	conform *fileTrace
	// writeBack has the daemons buffer WRITEs under a grant they never use up.
	writeBack bool
	// short is an inode whose writes and punches the devices refuse, 0 for none.
	short uint64
	// restored has the shard map say a metadata restore came after every file the run makes, so each
	// clears the chunks it adds.
	restored bool
	// silent has every other close send no FLUSH (sim.Process.CloseSilent).
	silent bool
	// zeroOwed has the devices take a granted flush of a file every handle of it on the node owes a
	// refusal's loss on as zeros and answer it done: a flush that succeeded, lost, though each
	// handle that might have written it fails its next fsync or close. Such a run makes no synced write,
	// which would report the refusal before another flush comes.
	zeroOwed bool
	// wideLossExcuse excuses any short read through a handle holding a loss, as the check did before
	// issue #30 narrowed it to reads the kernel cut at a failed READ.
	wideLossExcuse bool
	hist           *sim.History
	inv            sim.Invariants
	reps           [3]*metaRep
	devs           [3]*devRep
	ds             []*daemon
	files          [2]runFile

	// copying has each writer copy its file's bytes too, copyErr the first read back that missed them.
	copying bool
	copyErr error
	// dirs has both daemons make and move directories across each other (see dirStep), and
	// dirMoves counts the moves across directories that succeeded.
	dirs bool
	// fileCalls has both daemons set an xattr of the files and link them (see fileCall).
	fileCalls bool
	// rooted is set once the volume's root is there, which the makers wait for, and dirMoves is as dirs has it.
	making
	rooted   bool
	dirMoves int
	// incs counts the daemons' starts, clients the history's clients and ids the writing handles;
	// nodeOf is each client's daemon.
	incs, ids  uint64
	clients    uint32
	nodeOf     []int
	maxApplied uint64
	// last is, per inode, the chunks the daemon called writes of.
	last map[uint64]map[uint64]bool
	// freed is the purge entry each deleted file had when the purger could first run it.
	freed   map[uint64]meta.Purge
	creates map[uint64]string
	// sizes are, per inode, the most any writer of it wrote.
	sizes  map[uint64]int64
	mtimes map[uint64]int64
	// rebootAt is when a replica's node reboots next, and pauseAt when a node is paused. moveAt is
	// when the leader moves next, and moved the old leader's node while moveEnd, when the move ends,
	// is set; movedAt is when it started, movedTerm the old leader's term, and calm set while it
	// fences no session. reopens counts the re-registrations of a file answered, and late the asks
	// to re-register that came while the daemon held the old owner's answer to an open.
	rebootAt, pauseAt, moveAt, moveEnd, movedAt core.Tick
	// cutAt is when a daemon is next cut off from renewing its lease, and lapses are, per client
	// node, from when its lease ran out to when it ran again, 0 until it did.
	cutAt  core.Tick
	lapses [maxClients][][2]core.Tick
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
	trustErr, wedgedErr     error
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
	// readyDown counts the daemons started while a replica's node was down that were ready before
	// it was back.
	crashes, readyDown int
	// session is the last session a client node took: each start and each fence takes the next.
	// version is the session table's, which each start and each fence moves on, and next is above
	// every session taken.
	session, version, next uint64
	// faultAt are, per client node, the times of the faults that may fail a system call in flight
	// with EIO: fences, refused allocations and Reads answered with an error that lasts.
	faultAt [maxClients][]core.Tick
	// refusedAt are, per client node in a run writing back and per inode, the times a device
	// refused a flush of the file's for space, which loses the flush's acknowledged bytes.
	refusedAt [maxClients]map[uint64][]core.Tick
	// untoldWin are, per client node and inode, the windows from and to (0 while open) in which the
	// node's machine failed cached READs of the file for another handle's untold loss.
	untoldWin [maxClients]map[uint64][][2]core.Tick
	// refusals are, per client node, the windows in which its mount said it refuses changes (Refusing).
	refusals [maxClients][][2]core.Tick
	// refusedRange are the file's bytes each refusal of refusedAt lost, from and to.
	refusedRange [maxClients]map[uint64][][2]uint64
	// refusing is, per client node and chunk write ID, whether devices refuse that write: decided
	// at its first arrival, so that no resend of a refused write lands.
	refusing [maxClients]map[core.RequestID]bool
	// ownCommits are, per daemon, the times its mount committed a file on its own, for a lock or a
	// handle it let go of, to 0 while it does: also as a successor settles its predecessor's, in no call.
	ownCommits [maxClients][]ownCommitted
	// takes are, per client node, the times its daemon took a new session: a handle opened before
	// one fails EIO after it. untaken are the times from each fence the replicas may have been
	// handed before the daemon took its new session to that take, 0 until it did (endFences). aborts are the
	// times its daemon or node went down with no successor to take its mount: its processes and buffer die.
	takes, aborts [maxClients][]core.Tick
	untaken       [maxClients][][2]core.Tick
	// held are, per client node, the files its processes held at each abort, with their committed
	// size then: the abort lost the writes past it.
	held [maxClients][]heldSize
	// gaps are, per name, the times from each of setup's unlinks of it being sent to its create's
	// reply, the name gone between them, a gap a crash cut short left open.
	gaps map[string][][2]core.Tick
	// names are the name each inode setup created was created under.
	names map[uint64]string
	// freedReads are the history's indexes of the reads that succeeded on a file its owner may
	// have freed meanwhile (freedUnder): a READ that fails past a read's first page cuts it short.
	freedReads map[int]bool
	// droppedReads are the history's indexes of the reads during which the kernel discarded an
	// attribute answer their process waited for that showed a change (attrsDropped).
	droppedReads map[int]bool
	// abandons counts fences with chunk I/O in flight, lasting and transient the Read errors the
	// mount took of each kind, refused the writes the devices refused a fenced session's live
	// client and retried those it sent again.
	abandons, lasting, transient, refused, retried int
	// inodes are the current state's inodes at the last check, orphaned the orphans seen not yet
	// freed, and frees the orphans freed.
	inodes, orphaned map[uint64]bool
	// stored are the sizes that each file had, each with the ctime it had then, and unheld the first pair that a
	// node held and the file never had.
	stored map[storedPair]bool
	unheld error
	frees  int
	// ended is set for the check at the end of the quiet time, dumped once the run has logged its
	// state at -seeds.dump-at.
	ended, dumped bool
	// idErr, errnoErr, purgeErr, readErr and idsErr are the first inode handed out twice, system
	// call failed, chunk a crash left past alloc_end and the purge entry, Read error handled
	// against its kind and fenced session's chunk client numbering below the old one's.
	idErr, errnoErr, purgeErr, readErr, idsErr error
	// lossErr is the first fsync or close that missed a lost write's EIO.
	lossErr, unreadErr error
	scan               meta.ScanResult
	// truncating runs the truncate workload, whose ghost state tg holds, and purging the purger: from
	// the start then, else once a daemon settles a file.
	truncating, purging bool
	// recreates has the truncate workload truncate by a CREATE with O_TRUNC too, and unlinks no
	// file, so a process's name stays its file's.
	recreates bool
	tg        truncGhost
	// mix runs the mixed clients' profiles, whose state it holds.
	mix *mixRun
	adoptRun
	sizeRun
	swapRun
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

// maxClients is the most daemons a run has, each on its node of clientAt: client-only node
// firstClient, node 2, a storage node, whose loop 0 runs the daemon beside replica 2 on loop 1
// as a mount on a storage node does, and, in the mixed run, client-only nodes after firstClient;
// nodes 0 to 2 run the shard's replicas.
const firstClient, maxClients = 6, 4

var clientAt = [maxClients]uint32{firstClient, 2, firstClient + 1, firstClient + 2}

// nodes is the number of the run's nodes: the replicas', the devices' and the daemons'.
func (r *fsRun) nodes() uint32 { return firstClient + uint32(len(r.ds)) - 1 }

// ctlGroup is the control plane's group ID: the data group's less it and one is the map's generation.
func (r *fsRun) ctlGroup() uint64 {
	if r.restored {
		return runGroup - 2
	}
	return runGroup - 1
}

// daemonOf is the daemon whose node is id, -1 for none.
func daemonOf(id uint32) int { return slices.Index(clientAt[:], id) }

// devAt is the loop of chunk device i.
func devAt(i int) core.NodeID { return core.NodeID{Node: uint32(3 + i)} }

// storageClock starts the replicas' nodes' clocks past a lease, so a new group's grantors, which
// start at 0, have no restart wait left.
var storageClock = sim.Clock{Now: 5_000_000, Raw: 5_000_226}

func newFSRun(t testing.TB, seed uint64, p plants) *fsRun { return newFSRunJitter(t, seed, p, 0) }

// newFSRunJitter is newFSRun with each message's delay drawn up to jitter past the network's least.
func newFSRunJitter(t testing.TB, seed uint64, p plants, jitter core.Tick) *fsRun {
	return newFSRunOn(t, seed, p, jitter, drawKernel, 0)
}

// newFSRunOn is newFSRunJitter with the mounts' kernel and adversary drawn by draw, over a volume of size bytes, 0 for none.
func newFSRunOn(t testing.TB, seed uint64, p plants, jitter core.Tick, draw func(seed uint64) (sim.Kernel, *core.Rand), size uint64) *fsRun {
	set := sim.DefaultSettings()
	set.NetJitter = jitter
	set.PoolBytes = 64 << 20
	set.PartitionNum, set.PartitionDen = 1, 4000
	set.SlewClocks()
	r := &fsRun{t: t, s: sim.New(seed, set), rng: core.NewRand(sim.Salted(seed)), plant: p, last: map[uint64]map[uint64]bool{}, freed: map[uint64]meta.Purge{},
		creates: map[uint64]string{}, sizes: map[uint64]int64{}, mtimes: map[uint64]int64{}, gaps: map[string][][2]core.Tick{}, names: map[uint64]string{}, freedReads: map[int]bool{}, droppedReads: map[int]bool{},
		inodes: map[uint64]bool{}, orphaned: map[uint64]bool{}, stored: map[storedPair]bool{}, sizeRun: sizeRun{sizing: size != 0, volSize: size}}
	r.files = [2]runFile{{name: "a"}, {name: "b"}}
	r.ds = make([]*daemon, 2)
	r.kernel, r.adversary = draw(seed)
	r.rebootAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.pauseAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.cutAt = core.Tick(r.rng.Below(uint64(faultGap)))
	r.moveAt = moveFrom
	r.hist = sim.NewHistory(r.s, 1<<14)
	r.inv.Dump(r.dump)
	r.inv.Register("driver contract", r.s.DriverContract)
	r.inv.Register(invInodeNew, func() error { return r.idErr })
	r.inv.Register(invErrno, func() error { return r.errnoErr })
	r.inv.Register(invLossReported, func() error { return r.lossErr })
	r.inv.Register(invLossUnread, func() error { return r.unreadErr })
	r.inv.Register(invMtime, r.mtimeKept)
	r.inv.Register(invSlot, r.slotsKept)
	r.inv.Register(invAncestor, r.noCycle)
	r.inv.Register(invDirs, r.dirsKept)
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
	r.inv.Register(invWedged, func() error { return r.wedgedErr })
	r.inv.Register(invTruncCut, func() error { return r.tg.err })
	r.inv.Register(invHeldStored, func() error { return r.unheld })
	r.inv.Register(invAdopted, r.adoptedErr)
	r.inv.Register(invForgotten, r.noneForgotten)
	r.inv.Register(invExportCheck, r.exportChecked)
	r.inv.Register(invCloseToOpen, r.closeToOpen)
	r.inv.Register(invOwnWrites, r.ownWrites)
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
	r.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) { r.bootDaemon(n, 0) }).Unlist()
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
func (r *fsRun) run() (err error) {
	defer r.dumpOnPanic()
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w (kernel %s, adversary %t)", err, r.kernel.Name, r.adversary != nil)
		}
	}()
	// A kernel that cannot resend has no adoption to test: a daemon restart there needs a remount.
	r.adopting = r.adopting && r.kernel.Resends()
	for steps := 0; ; steps++ {
		r.dumpAt()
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
		r.settle()
		if now < runFor {
			r.faults()
			if !r.s.Step() {
				break
			}
		} else {
			// A flush cut in the last step before runFor makes its crash due after faults ends.
			for _, d := range r.ds {
				if d.cutDone && d.n.Up() {
					r.crash(d)
				}
				// A create the last churn parked goes once the locks of the session the mount
				// left are let go of, or the processes would find its file gone for the rest of the run.
				if d.parked && d.n.Up() && !d.waiting && len(d.g.m.leftLocks) == 0 {
					if i := slices.IndexFunc(r.files[:], func(f runFile) bool { return f.ino == 0 }); i >= 0 {
						r.churn(d, &r.files[i])
					}
				}
			}
			for a := range r.nodes() {
				for b := range r.nodes() {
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
		r.sized()
		if steps%2000 == 1999 {
			if err := r.inv.Check(); err != nil {
				return err
			}
		}
	}
	r.ended = true
	return r.inv.Check()
}

// live checks, at the end of the quiet time, that every running daemon's mount is ready, for its
// processes make no call until it is, and that no process's system call and no request in the
// daemons' machines has waited longer than liveWait. One for a lock counts from LockPollMax past the file's
// last let-go, as a SETLKW another session held out may sleep that long before it reads the keys again.
func (r *fsRun) live() error {
	if !r.ended {
		return nil
	}
	now := r.s.Time()
	var calls sim.Calls
	for i, op := range r.hist.Ops() {
		if op.Done {
			calls.Open(1<<63+uint64(i), "system call", op.Invoke)
			calls.Answer(1<<63 + uint64(i))
		}
	}
	requests := uint64(0)
	for _, d := range r.ds {
		if !d.n.Up() {
			continue
		}
		if !d.ready {
			calls.Open(1<<62+uint64(d.k), fmt.Sprintf("the setup of the mount of node %d,", d.n.ID()), runFor)
		}
		for _, pr := range d.procs {
			if !pr.p.Busy() {
				continue
			}
			op := r.hist.Ops()[pr.op]
			k := op.Input[0] & 0xff
			from, ok := r.waitFrom(op.Input[0]>>8, k == sim.FileWrite || k == sim.FileFsync || k == sim.FileClose || k == sim.FileTruncate, op.Invoke)
			if k == sim.FileLock {
				from = max(from, r.lockMoved(op.Input[0]>>8)+LockPollMax)
			}
			if ok {
				calls.Open(uint64(pr.client), fmt.Sprintf("system call %+v of client", op), from)
			}
		}
		at := realtime + int64(d.n.Context().Now)*1000
		for _, o := range d.g.m.ops {
			c := o.req.Opcode
			from, ok := r.waitFrom(o.req.NodeID, c == fuseproto.OpSetattr || c == fuseproto.OpWrite || c == fuseproto.OpFsync || c == fuseproto.OpFlush || c == fuseproto.OpRelease, now-core.Tick((at-o.now)/1000))
			if c == fuseproto.OpSetlkw {
				from = max(from, r.lockMoved(o.req.NodeID)+LockPollMax)
			}
			if o.req.Opcode < opDrain && ok {
				requests++
				calls.Open(requests<<32, fmt.Sprintf("node %d's request %+v at step %d, with %d Txns in flight,", d.n.ID(), o.req, o.step, len(d.g.txns)), from)
			}
		}
	}
	return calls.Unanswered(now - liveWait - 1)
}

// crash crashes daemon d's node, leaving its mount to its successor in the adoption run.
func (r *fsRun) crash(d *daemon) {
	r.crashed()
	r.tape.Record(0, 0, d.k, "daemon %d crashes", d.k)
	r.tg.died(d.k, r.s.Time())
	r.keep(d)
	// A setup request the crash left in flight may still apply, after the next start's: the
	// file goes on under a new name, which only the next start touches.
	if d.waiting {
		r.rename(d.steps[d.step-1].Name)
	}
	r.s.CrashRandom(d.n.ID())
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
		if d.n.Up() && now >= d.crashAt && r.steady(d.n.ID()) && !d.cutDone {
			d.crashAt = now + core.Tick(r.rng.Below(uint64(faultGap)))
		}
		if d.n.Up() && now >= d.crashAt && (!r.calm || r.crashCalm || d.cutDone) && !r.cut(d) {
			r.crash(d)
		}
		if d.n.Up() && d.injects() && now >= d.fenceAt && !r.calm && now >= d.cutUntil && !r.lapsing {
			d.fenceAt = now + core.Tick(r.rng.Below(uint64(fenceGap)))
			r.evict(d)
		}
		if d.fenceLapse && d.n.Up() && d.injects() && d.takeAt == 0 && d.live != 0 && (d.leaseEnd == 0 || !d.h.Valid(leaseGrantor, leaseAt(d.n.Clock().Read(now)))) {
			r.version++
			r.tape.Record(0, 0, d.k, "daemon %d's lease lapsed: the control plane fences session %d", d.k, d.live)
			d.live, d.fenceLapse, d.lapseFenced = 0, false, true
			r.faultAt[d.k] = append(r.faultAt[d.k], now)
			r.untaken[d.k] = append(r.untaken[d.k], [2]core.Tick{now, 0})
		}
		if d.k == 0 && d.n.Up() && d.injects() && !d.waiting && now >= d.churnAt {
			d.churnAt = now + core.Tick(r.rng.Below(uint64(churnGap)))
			r.churn(d, &r.files[r.rng.Below(2)])
		}
		if (r.dirs || r.fileCalls) && d.n.Up() && d.injects() && !d.waiting && now >= d.dirAt {
			r.dirStep(d)
		}
	}
	r.move()
	if now >= r.cutAt && now < rebootsEnd {
		gap := faultGap
		if r.lapsing {
			gap = runLease
		}
		r.cutAt = now + core.Tick(r.rng.Below(uint64(gap)))
		if d := r.ds[r.rng.Below(uint64(len(r.ds)))]; d.n.Up() {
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
			if k := daemonOf(i); k >= 0 {
				r.crashed()
				r.abort(r.ds[k])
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
// daemons may have it open, or sends a create the last churn parked. A file with no inode has
// none to unlink, and an adopting daemon's setup waits for the root's Txn.
func (r *fsRun) churn(d *daemon, f *runFile) {
	switch {
	case r.recreates:
		return
	case f.ino != 0:
		d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(f.name)}, createStep(f.name))
	case !d.parked:
		return
	}
	d.parked = false
	if !d.waiting {
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, d.next) })
	}
}

// createStep is setup's CREATE of name in the root directory.
// createStep makes file a by CREATE, which commits alloc_end 1, and b by MKNOD, which leaves it 0,
// so the runs write both a file's first chunk without a raise and one past alloc_end.
func createStep(name string) fuseproto.Request {
	op := fuseproto.OpCreate
	if strings.HasPrefix(name, "b") {
		op = fuseproto.OpMknod
	}
	return fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644)}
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
	for i, dv := range r.devs {
		n := r.s.Node(devAt(i).Node)
		if !n.Up() || !dv.opened || dv.table == r.key() {
			continue
		}
		dv.table = r.key()
		o := nodepkg.Output{Member: true, Disks: ds, Table: &tbl, Hands: []nodepkg.Hand{r.hand(i, 0)}}
		n.Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			dv.out.Reset()
			dv.d.Take(ctx, &o, &dv.out)
			return dv.finish(ctx, acts)
		})
	}
	r.ack()
}

// hand is device i's session table, as the node hands it, answering its ask answers, 0 for a push.
func (r *fsRun) hand(i int, answers uint64) nodepkg.Hand {
	t := r.sessions()
	return nodepkg.Hand{Device: uint64(i) + 1, Table: chunkstore.SessionTable{Version: t.Version, Next: t.Next, Live: t.Live, Incs: t.Incs}, Answers: answers}
}

// sessions is the session table: each daemon's session live, on its node, from when the daemon
// takes it until its fence, and Next above every session taken.
func (r *fsRun) sessions() chunkstore.SessionTable {
	t := chunkstore.SessionTable{Version: r.version, Next: r.next}
	ds := slices.Clone(r.ds)
	slices.SortFunc(ds, func(a, b *daemon) int { return cmp.Compare(a.live, b.live) })
	for _, d := range ds {
		if d.live != 0 {
			t.Live, t.Nodes, t.Incs = append(t.Live, d.live), append(t.Nodes, clientAt[d.k]), append(t.Incs, d.inc)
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
	r.conform.table(&t)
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
	r.handSessions(&t)
}

// crashed checks, at a daemon's crash, the chunks written against the current state, and counts it.
func (r *fsRun) crashed() {
	if err := r.purged(); err != nil && r.purgeErr == nil {
		r.purgeErr = err
	}
	r.crashes++
}

// The processes of two mounts, one on a client-only node and one on storage node 2, against a
// three-replica shard and three chunk replicas, across partitions, storage nodes rebooted, nodes
// paused and the daemons crashed and restarted: histories of opens by path keep close-to-open
// across the nodes, every system call succeeds, no inode is handed out twice, no mtime goes
// backwards, every file's entry is in its directory's slot, no directory is its own ancestor, at
// each daemon crash every chunk it wrote lies below alloc_end or in its purge entry, no orphan is
// freed while a process holds it through a handle of its daemon's session, and at the end of the
// quiet time no system call or request has waited past liveWait. Every ten seeds take each fault
// path 100 times, but the fences abandon chunk I/O 90 times, and the devices refuse a fenced session's live client
// 55 writes, of which the old client sends 7 again: a handle a fence leaves behind fails and its process closes it, so
// few writes are in flight at a fence; the checks see 20 orphans freed; across the leader moves the
// mounts re-register 5 open files, 15 times an open the old owner answered comes in after the new
// owner's ask, 5 times an owner refuses a fenced session the daemon has not yet left, and 25 times
// a daemon takes its new session with chunk writes in flight before the devices hold the table that
// fences the old one, so the new session's writes wait for it; 20 times a daemon started while a
// replica's node is down, its membership leaving out that replica's disk as a control plane's
// answer does past node_down_after, is ready before the node is back. The floors count twenty seeds, since
// how many files are open at a move swings from one ten to the next by half; an owner's refusal,
// a registration at a move refused, swings most, 17 to 47 per twenty seeds, so its floor is 10.
func TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes(t *testing.T) {
	var abandons, lasting, transient, refused, retried, frees, reopens, late, ownerFences, lateTables, readyDown int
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
		ownerFences, lateTables, readyDown = ownerFences+r.ownerFences, lateTables+r.lateTables, readyDown+r.readyDown
	})
	if seeds.Default() && (abandons < 180 || lasting < 200 || transient < 200 || refused < 110 || retried < 15 || frees < 40 || reopens < 10 || late < 30 || ownerFences < 10 || lateTables < 50 || readyDown < 20) {
		t.Fatalf("%d fences abandoned chunk I/O in flight, %d Reads failed and %d went again; devices refused a fenced session's live client %d writes, %d sent again; %d orphans freed; %d files re-registered, %d opens answered by an old owner after an ask; %d owners refused a session first; %d new sessions took with writes in flight before the devices held their table; %d daemons started while a replica's node was down were ready before it was back", abandons, lasting, transient, refused, retried, frees, reopens, late, ownerFences, lateTables, readyDown)
	}
}

// The crash run's found seeds, kept as regression runs; the bugs they found have moved off them
// and the unit tests beside each fix cover those.
func TestAMountsHistoriesKeepTheirInvariantsOnTheirFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{162} {
		if err := newFSRun(t, seed, plants{}).run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// Planted, each of the mount's bugs under the fault that reaches it fails the run: a fenced
// session's chunk client numbering from 0, whose requests late answers to the old one's match;
// the old client's parts left in flight, and the chunks of a call the chunk client refused left
// uncompleted, either leaving a request waiting; a Read answered with an error that lasts sent
// again; a regular file's entry cached, so an open on one node skips the LOOKUP that brings
// the other's close; attributes fetched before another node's commit written for a LOOKUP
// read after it, their answer held up behind that LOOKUP; an fdatasync answered with no mtime
// committed, so an open on the other node keeps its old pages; on the second mount, a Read answered
// with an error that lasts taken as finding no key, an open failing ENOENT outside any gap of its
// name; an open not registered at the owner, an open holding its inode only behind a release in
// flight, an open handed out though registered under a session the mount has since left, a new
// owner's ask to re-register answered with no file, and an open the old owner answered before a
// leader move handed out on that answer, each letting the owner free an orphan a process holds
// through a handle of its daemon's session; and a handle of a session the mount left still served,
// whose read finds its file freed and fails ENOENT. A READ sent past a WRITE of its bytes, which
// few seeds reach, is TestAReadWaitsForTheWritesOfItsBytesSentBeforeIt's.
func TestPlantedMountBugsFailTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{noIDBase: true}, 0, seeds.For(58, 59), invIDs},
		{plants{noAbandon: true}, 11, seeds.For(33, 59), invLive},
		{plants{dropRefused: true}, 5, seeds.For(6, 59), invLive},
		{plants{retryLasting: true}, 0, seeds.For(58, 59), invReadErr},
		{plants{entryCached: true}, 0, seeds.For(29, 59), invCloseToOpen},
		{plants{staleKept: true}, 444, seeds.For(6, 500), invCloseToOpen},
		{plants{datasyncUnstamped: true}, 2, seeds.For(5, 59), invCloseToOpen},
		{plants{lastingMissing: true}, 0, seeds.For(57, 59), invErrno},
		{plants{noRegister: true}, 0, seeds.For(49, 59), invOrphanOpen},
		{plants{openUnheld: true}, 34, seeds.For(6, 59), invOrphanOpen},
		{plants{handOutStale: true}, 115, seeds.For(11, 300), invOrphanOpen},
		{plants{noReclaim: true}, 27, seeds.For(8, 59), invOrphanOpen},
		{plants{handOutFirst: true}, 23, seeds.For(24, 300), invOrphanOpen},
		{plants{fencedServed: true}, 15, seeds.For(17, 59), invErrno},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newFSRun(t, seed, c.p)
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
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
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{attrPastLease: true}, 0, seeds.For(59, 59), invTimeout},
		{plants{keepOnResume: true}, 2, seeds.For(34, 59), invResumeTrust},
		{plants{writeLapsed: true}, 2, seeds.For(50, 59), invLapsedWrite},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newFSRun(t, seed, c.p)
			r.lapsing = true
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}
