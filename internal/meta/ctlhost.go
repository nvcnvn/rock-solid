package meta

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// StepTimer is the timer a CtlHost steps its Control on, every StepInterval.
const (
	StepTimer    core.TimerID = 0x63737470
	StepInterval core.Tick    = 100_000
)

// CtlHostOutput is what one call into a CtlHost hands its loop: actions, the sessions whose start
// committed, and the errors its Control gave, for the log.
type CtlHostOutput struct {
	Actions []core.Action
	Started []SessionStart
	Errs    []error
}

// Reset empties the output for reuse.
func (o *CtlHostOutput) Reset() {
	o.Actions, o.Started, o.Errs = o.Actions[:0], o.Started[:0], o.Errs[:0]
}

// CtlHost is one replica of the control-plane group and, while it leads with an entry of its term
// applied, the Control beside it; one that cannot read the control record hands the lead on. It
// takes the group's messages, the sharded API's Txns to the group, each storage node's report, session fetch and table fetch, its replicas' asks for new
// intervals, and the chunkstore frames of replicas (reports, member timeouts, probe replies); it steps its Control every StepInterval and
// after each answer, proposing what the Control asks, and sends the nodes that reported the
// placement tables and session tables the Control hands out, a session table pushed with token 0.
// Without a Control it answers a node's report or fetch with the leader it knows. It renews its
// loop's leases with the loop of every other replica of its configuration, as a storage replica
// renews its loop's, and ends those it holds on Resumed. It keeps its
// group's log on a disk log of its own and tells the replica a round is durable only once the
// disk is. Once max_replay_bytes of records follow the last manifest it checkpoints the group's
// tree and compacts the log to what the tree's runs hold; a restart loads the runs and replays the
// log after the group's replay LSN before the replica starts. A disk or checkpoint that fails stops it.
// Its replica reports itself every second, to its Control or to the other members of its
// configuration; a leader drives the group toward the plan its Control hands out for it, and a
// delete naming the replica, once it learned its removal, stops the replica, records the deletion
// on the log and, once that is durable, stops the host for good, as it stops a restart that
// replays it.
type CtlHost struct {
	shard *Shard
	// recordV and recordAt are the version of the applied disk record as this host last saw it and when it first did, from which a Control it starts counts the record's ages;
	// recordLate says it saw that version within AgeStep of seenFrom, its first look, when a restart may still be catching up on old ones.
	recordV            []byte
	recordAt, seenFrom core.Tick
	recordLate         bool
	// cfg is the replica's settings until the replica starts.
	cfg Config
	// boot is the boot state a restart was given, which only a log holding no round takes, as its
	// first round.
	boot raftpb.SnapshotMetadata
	disk *raftshard.Host
	rec  *disklog.Recovery
	// replayed is set once a restart's replay gave a record.
	replayed bool
	lout     disklog.Output
	// seen counts lout's events taken.
	seen  int
	dones []raftshard.Done
	err   error
	sv    *Server
	id    uint64
	group uint64
	ctl   *Control
	// maint is the nodes whose voters hand their leadership on and take none: those in maintenance, as
	// the Control, while this replica runs one, reads them, and those that cannot read the record.
	maint []uint32
	// release is the format level this build writes; scan reads the committed one.
	release uint32
	scan    ScanResult
	// plant.oldLeads is the format model's neg-old-ctl-leads: a voter below the committed level
	// leads and runs on.
	// deleteOnPlan is the voters model's neg-delete-unrecorded: a removed voter deletes itself on
	// the plan alone, asking no voter whether it holds its records. waitOnDeleted is its
	// neg-delete-waits-on-deleted: the removed voter waits on its records of deleted voters too.
	// removedClears is its neg-removed-uncounted: answers leave out the voters the applied
	// configuration lacks, as a fence does. restoredRuns is its neg-restored-runs: a voter its own
	// or a peer's applied state holds fenced or deleted runs on.
	plant struct{ oldLeads, deleteOnPlan, waitOnDeleted, removedClears, restoredRuns bool }
	// read reads a Control from the applied state, NewControl but where a test has another build's.
	read func(st *State, term uint64) (*Control, error)
	// unread is set while the replica cannot read the control record in its applied state, as it last
	// tried at index unreadAt; unreads are the other voters whose last report said so, by node, in order.
	unread   bool
	unreadAt uint64
	unreads  []uint32
	// voters is the applied voter sets as last read, which a ctl/voters entry that does not decode leaves.
	voters voterSets
	// term is the term ctl was read for, or the term whose read failed.
	term  uint64
	token uint64
	// nodes are the nodes heard from within NodeDownAfter, by ID, each at the loop it last reported from; cut is when most of them were last silent.
	nodes []heardNode
	cut   core.Tick
	// starting are the session starts handed to the Control and not yet answered, each with the
	// loop that asked.
	starting []starter
	// admins are the operator's commands the Control took and the host has not yet answered.
	admins []adminWait
	// grantor is the loop's, whose run ID every answer to a session heartbeat carries; beat and
	// renewed are the last heartbeat taken and its answer.
	grantor *lease.Grantor
	leases  voterLeases
	rng     *rand.Rand
	beat    SessionBeat
	renewed SessionAnswer
	member  Membership
	// unsent is set while the last membership failed to encode, so the failure is reported once.
	unsent  bool
	sout    Output
	cout    ControlOutput
	answers []Answer
	nr      NodeReport
	asks    []chunkstore.PGFields
	evicts  []uint64
	disks   []chunkstore.Disk
	dels    []ReplicaRef
	stepAt  core.Tick
	cp      ctlCheckpoint
	// own is the replica's report, sent at reportAt; plan is the group's plan as its replica takes it.
	own      NodeReport
	reportAt core.Tick
	plan     []raftshard.Peer
	members  []uint64
	// deletion is the round recording the replica's deletion, Deleted once it is written.
	deletion raftshard.Round
	del      holdsCheck
	recs     records
}

// deletionRound is the flush of the deletion's round, which no round of the replica reaches.
const deletionRound = math.MaxUint64

// reportInterval is how often a voter reports its replica, as a node's heartbeat does.
const reportInterval = core.Tick(1_000_000)

// ErrDeleted reports a host whose replica the group's leader deleted, once an answer, now or
// before a restart, showed the group committed it deleted: the replica learned its removal and
// the plan that dropped it is complete.
var ErrDeleted = errors.New("meta: the control-plane group dropped this voter and its plan is complete")

// ErrNotCtlLog stops a host whose disk holds a log another kind of daemon wrote, a storage node's.
var ErrNotCtlLog = errors.New("meta: the disk holds a log that is not a control-plane voter's")

// errHeaderless reports, without stopping the host, the end of its log its recovery dropped
// (disklog.Recovery.Headerless).
var errHeaderless = errors.New("meta: this voter dropped the end of its log as writes a power cut stopped, but the header before them is gone: if the drive damaged it, votes or entries it acknowledged are lost")

// ctlOwner is the owner the group's blobs carry on the host's disk log.
const ctlOwner = 1

// heardNode is a node heard from: the loop it reported from, when on both clocks, and the loop of each disk its
// last report opened.
type heardNode struct {
	at         core.NodeID
	heard, raw core.Tick
	loops      []diskLoop
}

type diskLoop struct {
	log  uint64
	loop uint32
}

type starter struct {
	at      core.NodeID
	request uint64
}

// FormatCtlHost starts a host on a new disk, which it formats with sb. Its first round is the
// group's boot state on cfg's storage, the voters' configuration, and the replica starts on that
// storage once the round is durable. A tree whose MaxPiece passes the log's MaxBlobBytes is
// lsm.ErrBadConfig here, and stops a restart once its log is recovered.
func FormatCtlHost(ctx *core.Context, cfg Config, lc disklog.Config, sb disklog.Superblock, out *CtlHostOutput) (*CtlHost, error) {
	h := newCtlHost(cfg)
	log, err := disklog.Format(ctx, lc, sb, 1, &h.lout)
	if err != nil {
		return nil, err
	}
	if uint64(cfg.Tree.MaxPiece) > log.MaxBlobBytes() {
		return nil, lsm.ErrBadConfig
	}
	h.disk.Log = log
	if err := h.writeBoot(ctx, cfg.Raft.Storage.Base()); err != nil {
		return nil, err
	}
	h.after(ctx, out)
	return h, nil
}

// writeBoot writes the group's boot state as the log's first round.
func (h *CtlHost) writeBoot(ctx *core.Context, md raftpb.SnapshotMetadata) error {
	boot := raftshard.Round{Snapshot: raftpb.Snapshot{Metadata: md}}
	return h.disk.Write(ctx, ctlOwner, 1, &boot, &h.lout)
}

// OpenCtlHost starts recovering a host from its disk of diskBlocks blocks: the log's rounds
// replay onto an empty storage, from the boot state FormatCtlHost wrote first, and the replica
// starts once the replay ends, in the configuration its log holds, whatever voters cfg's storage
// names. A log holding no round, as a crash after format's superblocks and before its boot round
// leaves it, gets cfg's boot state written as format writes it, and the replica starts once that
// round is durable. A log another kind of daemon wrote, whose first record holds no round of the
// group or whose checkpoint is not the group's state, stops the host with ErrNotCtlLog, unwritten.
func OpenCtlHost(ctx *core.Context, cfg Config, lc disklog.Config, diskBlocks uint64, out *CtlHostOutput) (*CtlHost, error) {
	boot := cfg.Raft.Storage.Base()
	cfg.Raft.Storage = raftshard.NewStorage()
	h := newCtlHost(cfg)
	h.boot = boot
	lc.NoSlots = true
	rec, err := disklog.Recover(ctx, lc, diskBlocks, disklog.ModeOpen, 1, &h.lout)
	if err != nil {
		return nil, err
	}
	h.rec = rec
	h.after(ctx, out)
	return h, nil
}

func newCtlHost(cfg Config) *CtlHost {
	h := &CtlHost{cfg: cfg, disk: raftshard.NewHost(nil), sv: NewServer(), id: cfg.Raft.ID, group: cfg.Raft.Group, release: cfg.Release, read: NewControl}
	h.disk.Add(ctlOwner, cfg.Raft.Storage)
	h.sv.Ctl, h.recs.st = true, raftshard.NewStorage()
	h.disk.Add(recordsOwner, h.recs.st)
	return h
}

// start starts the replica on what the log replayed, its clock and the step timer.
func (h *CtlHost) start(ctx *core.Context, out *CtlHostOutput) error {
	s, err := NewShard(h.cfg)
	if err != nil {
		return err
	}
	h.shard, h.grantor, h.leases.holder, h.rng = s, h.cfg.Raft.Grantor, h.cfg.Raft.Holder, rand.New(rand.NewPCG(h.cfg.Raft.Seed, h.id))
	h.leases.id = h.cfg.Raft.Seed << 32
	h.cfg = Config{}
	h.shard.Start(ctx, &h.sout)
	h.arm(ctx, out)
	h.armLeases(ctx, out)
	return nil
}

// Close gives the replica's page slabs back; the host may not be used after.
func (h *CtlHost) Close() {
	if h.shard != nil {
		h.shard.Close()
		h.shard = nil
	}
	if h.cfg.State != nil {
		h.cfg.State.Close()
		h.cfg.State = nil
	}
}

// Err is why the host stopped for good, or nil.
func (h *CtlHost) Err() error { return h.err }

// Foreign counts the frames the host dropped for naming a log of their sender other than the one
// it recorded, or none.
func (h *CtlHost) Foreign() uint64 { return h.recs.Foreign }

// Shard is the host's replica of the control-plane group, nil while a restart replays its log.
func (h *CtlHost) Shard() *Shard { return h.shard }

// SlowestRound is the longest a round of the host's disk log took to become durable lately (disklog.Log.SlowestRound).
func (h *CtlHost) SlowestRound(now, stood core.Tick) core.Tick {
	return h.disk.Log.SlowestRound(now, stood)
}

// Log is the host's disk log, nil until its format or recovery serves one.
func (h *CtlHost) Log() *disklog.Log { return h.disk.Log }

// Leases is the loop's lease holder and grantor.
func (h *CtlHost) Leases() (*lease.Holder, *lease.Grantor) { return h.leases.holder, h.grantor }

// Control is the leader's Control, or nil while the host does not lead with an entry of its term
// applied.
func (h *CtlHost) Control() *Control { return h.ctl }

// OnEvent takes a message, a timer, a disk completion, a lost peer or a resume. A host that
// stopped, or replays its log, drops every message.
func (h *CtlHost) OnEvent(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	switch {
	case h.err != nil || h.shard == nil && ev.Kind != core.EvDiskDone:
		if ev.Kind == core.EvNetRecv {
			free(ctx, &ev.Msg)
		}
		return
	case h.deletion.Deleted && ev.Kind == core.EvNetRecv:
		h.deletedRecv(ctx, ev, out)
		free(ctx, &ev.Msg)
	case ev.Kind == core.EvDiskDone && h.rec != nil:
		h.rec.OnEvent(ctx, ev, &h.lout)
	case ev.Kind == core.EvDiskDone || ev.Kind == core.EvTimer && ev.Timer == disklog.TrimTimer:
		h.disk.Log.OnEvent(ctx, ev, &h.lout)
	case ev.Kind == core.EvNetRecv && ev.Msg.Group():
		h.recvGroup(ctx, ev, out)
	case ev.Kind == core.EvNetRecv && isLease(ctx, &ev.Msg):
		h.leaseMsg(ctx, ev, out)
	case ev.Kind == core.EvNetRecv && h.ctl != nil:
		out.Actions = h.ctl.OnEvent(ctx, ev, out.Actions)
	case ev.Kind == core.EvNetRecv:
		free(ctx, &ev.Msg)
	case ev.Kind == core.EvTimer && ev.Timer == StepTimer:
		if ctx.Now >= h.stepAt {
			h.arm(ctx, out)
			h.fail(h.disk.Retry(ctx, &h.lout), out)
			if h.cp.pieceWait {
				h.fail(h.nextPiece(ctx), out)
			}
			if !h.deletion.Deleted {
				h.seeRecord(ctx.Now, out)
				h.reportOwn(ctx, out)
				h.step(ctx, out)
				h.armLeases(ctx, out)
			} else if h.del.durable && ctx.Now >= h.reportAt {
				h.reportAt = ctx.Now + reportInterval
				h.tellDeleted(ctx, out)
			}
		}
	case h.deletion.Deleted:
	case ev.Kind == core.EvTimer && ev.Timer == chunkstore.LeaseTimer:
		h.leaseTick(ctx, out)
	default:
		if ev.Kind == core.EvResumed {
			h.leasesResumed(ctx, out)
		}
		h.shard.OnEvent(ctx, ev, &h.sout)
		if h.ctl != nil {
			out.Actions = h.ctl.OnEvent(ctx, ev, out.Actions)
		}
	}
	h.after(ctx, out)
}

func (h *CtlHost) arm(ctx *core.Context, out *CtlHostOutput) {
	h.stepAt = ctx.Now + StepInterval
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: StepTimer, At: h.stepAt})
}

func (h *CtlHost) recvGroup(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if in := ev.Msg.Inline(); len(in) <= kindAt || in[kindAt] < KindTxn {
		if !h.heard(ctx, ev, out) {
			free(ctx, &ev.Msg)
			return
		}
		if _, id, ok := raftshard.Asked(&ev.Msg); ok && id != h.id {
			var a core.Action
			if raftshard.Gone(&ev.Msg, ev.Peer, &a) {
				out.Actions = append(out.Actions, a)
			}
			return
		}
		h.shard.OnEvent(ctx, ev, &h.sout)
		return
	}
	group, kind, token, ok := Peek(&ev.Msg)
	switch {
	case !ok || group != h.group:
	case kind == KindTxn:
		out.Actions = h.sv.Serve(ctx, ev, h.shard, &h.sout, out.Actions)
		return
	case kind == KindExport:
		out.Actions = h.sv.ServeExport(ctx, ev, h.shard, out.Actions)
		return
	case kind == KindNodeReport:
		h.report(ctx, ev, out)
	case kind == KindVoterAsk:
		h.voterAsked(ctx, ev, out)
	case kind == KindHolds:
		h.holdsAsked(ctx, ev, out)
	case kind == KindHoldsAnswer:
		h.holdsAnswered(ctx, ev, out)
	case kind == KindDeleted:
		h.voterDeleted(ctx, ev, out)
	case kind == KindDelete:
		var err error
		if h.dels, err = DecodeDelete(ctx.Pool, &ev.Msg, h.dels[:0]); err == nil {
			h.deleted(ctx, h.dels, out)
		}
	case kind == KindAsks:
		var err error
		if h.asks, err = DecodeAsks(ctx.Pool, &ev.Msg, h.asks); err == nil && h.ctl != nil {
			h.ctl.Asked(ev.Peer.Node, h.asks)
		}
	case kind == KindEvict:
		var err error
		if h.evicts, err = DecodeEvict(ctx.Pool, &ev.Msg, h.evicts[:0]); err == nil && h.ctl != nil {
			for _, id := range h.evicts {
				_ = h.ctl.Evict(id, uint32(ev.Peer.Node), ctx.Now)
			}
		}
	case kind != KindSessionFetch && kind != KindTableFetch && kind != KindSessionStart && kind != KindAdmin && kind != KindSessionBeat:
	case h.ctl == nil:
		h.redirect(ctx, ev.Peer, out)
	case kind == KindTableFetch:
		h.send(ctx, ev.Peer, KindTable, out)
	case kind == KindAdmin:
		h.admin(ctx, ev, token, out)
	case kind == KindSessionStart:
		h.startSession(ctx, ev.Peer, token)
	case kind == KindSessionBeat:
		h.renew(ctx, ev, out)
	default:
		if t, ok := h.ctl.FetchAnswer(lease.Now(ctx), h.leased(ctx)); ok {
			h.push(ctx, ev.Peer, token, &t, out)
		}
	}
	free(ctx, &ev.Msg)
}

// redirect answers a node's report or fetch with the leader this replica knows, or none, so the
// node moves to it or to its next address; a replica that leads but has no Control yet answers
// nothing, and the node asks again.
func (h *CtlHost) redirect(ctx *core.Context, to core.NodeID, out *CtlHostOutput) {
	r := h.shard.Raft()
	id := r.Leader()
	if id == h.id {
		return
	}
	at, known := r.Node(id)
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
	if EncodeLeader(ctx.Pool, h.group, at, known, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}

// report takes a node's report from the loop it names, which pushes then go to, and answers it
// with the replicas the node is to delete, if any, and the disk membership. A report that names a
// replica of this group is a voter's, taken by voterReport.
func (h *CtlHost) report(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if DecodeNodeReport(ctx.Pool, &ev.Msg, &h.nr) != nil || h.nr.Node != ev.Peer.Node {
		return
	}
	if slices.ContainsFunc(h.nr.Replicas, func(r ReplicaReport) bool { return r.Group == h.group }) {
		h.reads(h.nr.Node, !h.nr.Unread)
		if h.ctl != nil {
			h.voterReport(ctx, &h.nr, ev.Peer, false, out)
		}
		return
	}
	i, ok := slices.BinarySearchFunc(h.nodes, ev.Peer.Node, func(n heardNode, id uint32) int { return cmp.Compare(n.at.Node, id) })
	if !ok {
		h.nodes = slices.Insert(h.nodes, i, heardNode{})
	}
	n := &h.nodes[i]
	n.at, n.heard, n.raw, n.loops = ev.Peer, ctx.Now, ctx.Raw, n.loops[:0]
	for _, o := range h.nr.Opened {
		n.loops = append(n.loops, diskLoop{log: o.Log, loop: o.Loop})
	}
	h.hearing(ctx)
	if h.ctl == nil {
		h.redirect(ctx, ev.Peer, out)
		return
	}
	h.cout.Reset()
	if err := h.ctl.Heartbeat(ctx.Now, &h.nr, &h.cout); err != nil {
		out.Errs = append(out.Errs, err)
	}
	h.handOut(ctx, out)
	if h.dels = h.ctl.Deletes(h.nr.Node, h.leased(ctx), h.dels[:0]); len(h.dels) > 0 {
		a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if EncodeDelete(ctx.Pool, h.group, h.dels, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	if h.leased(ctx) {
		h.sendDisks(ctx, ev.Peer, out)
	}
}

// reportOwn reports the host's replica every reportInterval: to its Control while it has one, or
// else to every other member of its applied configuration, since the leader it knows may be stale:
// a halted replica takes no Raft message, and the next leader of a configuration that dropped the
// replica sends it none.
func (h *CtlHost) reportOwn(ctx *core.Context, out *CtlHostOutput) {
	r := h.shard.Raft()
	at, ok := r.Node(h.id)
	if !ok || h.err != nil || ctx.Now < h.reportAt {
		return
	}
	h.reportAt = ctx.Now + reportInterval
	if h.refuses(h.committedFormat(), out) {
		return
	}
	sets, err := h.appliedVoters()
	if err != nil && !h.unread {
		h.cannotRead(ctx, err, out)
		return
	}
	if err := h.held(&sets); err != nil {
		h.fail(err, out)
		return
	}
	if at := h.shard.State().Applied(); h.unread && at != h.unreadAt {
		h.unreadAt = at
		if _, err := h.read(h.shard.State(), r.Term()); err == nil {
			h.unread, h.term = false, 0
		}
	}
	var voters []uint64
	if len(h.own.Replicas) > 0 {
		voters = h.own.Replicas[0].Voters
	}
	h.own.Node, h.own.Release, h.own.Unread, h.own.Replicas = at.Node, h.release, h.unread, append(h.own.Replicas[:0], h.shard.Report(voters))
	h.own.Fenced = h.recs.fencedRecords(h.own.Fenced[:0])
	h.own.Deleted = h.recs.deletedRecords(h.own.Deleted[:0])
	if h.ctl != nil {
		h.voterReport(ctx, &h.own, at, true, out)
		return
	}
	_, cs := h.shard.Applied()
	h.members = append(append(append(append(h.members[:0], cs.Voters...), cs.VotersOutgoing...), cs.Learners...), cs.LearnersNext...)
	slices.Sort(h.members)
	for _, id := range slices.Compact(h.members) {
		to, known := r.Node(id)
		if id == h.id || !known {
			continue
		}
		a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
		if EncodeNodeReport(ctx.Pool, h.group, &h.own, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
}

// voterReport hands the Control a voter's report, its own when self, and answers it with the
// replicas the voter is to delete. A voter is sent no table, session table or disk membership.
func (h *CtlHost) voterReport(ctx *core.Context, nr *NodeReport, from core.NodeID, self bool, out *CtlHostOutput) {
	h.ctl.VoterReport(ctx.Now, nr.Node, nr.Release, nr.Replicas)
	if removed, _ := h.shard.Raft().Removed(); !removed {
		h.ctl.fence(nr.Fenced)
		for _, n := range nr.Deleted {
			h.ctl.voterDeleted(n)
		}
	}
	if h.dels = h.ctl.Deletes(nr.Node, h.leased(ctx), h.dels[:0]); len(h.dels) == 0 {
		return
	}
	if self {
		h.deleted(ctx, h.dels, out)
		return
	}
	a := core.Action{Kind: core.ActNetSend, Peer: from, Reply: true}
	if EncodeDelete(ctx.Pool, h.group, h.dels, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}

// sendDisks answers a node's report with the membership: each committed disk not gone that its
// node's last report opened, at the loop that report names for it, so the node learns its own
// disks' IDs and its replicas the loops, sizes and fills of their members, and the pools' grants.
// It is sent only while the leader's lease runs, as deletes are: a leader cut off from its group
// keeps its Control until it hears of a later term, and its older shard map could place, on a node
// that restarted and so knows no newer map, a replica a delete since removed.
func (h *CtlHost) sendDisks(ctx *core.Context, to core.NodeID, out *CtlHostOutput) {
	h.ctl.Membership(lease.Now(ctx), &h.member, func(d *DiskEntry) (core.NodeID, bool) {
		i, ok := slices.BinarySearchFunc(h.nodes, d.Node, func(n heardNode, id uint32) int { return cmp.Compare(n.at.Node, id) })
		if !ok {
			return core.NodeID{}, false
		}
		j := slices.IndexFunc(h.nodes[i].loops, func(l diskLoop) bool { return l.log == d.Log })
		if j < 0 {
			return core.NodeID{}, false
		}
		return core.NodeID{Node: d.Node, Loop: h.nodes[i].loops[j].loop}, true
	})
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
	err := EncodeDisks(ctx.Pool, h.group, &h.member, &a.Msg)
	if err == nil {
		out.Actions = append(out.Actions, a)
	} else if !h.unsent {
		out.Errs = append(out.Errs, fmt.Errorf("meta: a membership answer was not sent: %w", err))
	}
	h.unsent = err != nil
}

// startSession hands the Control a client's session start while it serves, once per request the client
// is still waiting on; the client asks again for one it never hears of.
func (h *CtlHost) startSession(ctx *core.Context, at core.NodeID, request uint64) {
	s := starter{at: at, request: request}
	if slices.Contains(h.starting, s) || !h.ctl.Serves(lease.Now(ctx), h.leased(ctx)) {
		return
	}
	if h.ctl.StartSession(at.Node, request) {
		h.starting = append(h.starting, s)
	}
}

// renew answers a client's session heartbeat from the Control, which leaves unanswered one it
// may not answer, under the loop's run ID.
func (h *CtlHost) renew(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if DecodeSessionBeat(ctx.Pool, &ev.Msg, &h.beat) != nil || !h.ctl.Renew(lease.Now(ctx), h.leased(ctx), &h.beat, &h.renewed) {
		return
	}
	a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	if EncodeRenewed(ctx.Pool, h.group, h.grantor.Run(), &h.renewed, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}

func (h *CtlHost) leased(ctx *core.Context) bool { return h.shard.Raft().LeaseRead(ctx) }

// MaxMoves is max_moves: the most balance moves in flight at once, counted as the PGs with a leaving member.
const MaxMoves = 1

// moving counts the PGs of t with a leaving member.
func moving(t *chunkstore.Table) int {
	n := 0
	for _, p := range t.Pools {
		for _, e := range p.PGs {
			if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving }) {
				n++
			}
		}
	}
	return n
}

// step steps the Control and proposes its Txn; one the replica refuses at once is its answer.
func (h *CtlHost) step(ctx *core.Context, out *CtlHostOutput) {
	if h.ctl == nil {
		return
	}
	h.token++
	h.cout.Reset()
	h.disks = h.ctl.AppendDisks(h.disks[:0])
	in := ControlInputs{Now: ctx.Now, Raw: ctx.Raw, Leased: h.leased(ctx), Disks: h.disks, Moves: max(0, MaxMoves-moving(h.ctl.Table())), Release: h.release}
	if len(h.ctl.ShardMap().Groups) == 0 {
		in.Ctl = h.ctlEntry()
	}
	if err := h.ctl.Step(&in, h.token, &h.cout); err != nil {
		out.Errs = append(out.Errs, err)
	}
	h.handOut(ctx, out)
	if !h.cout.Propose {
		return
	}
	if err := h.shard.Txn(ctx, &h.cout.Txn, h.cout.Token, &h.sout); err != nil {
		h.answer(ctx, &Answer{Token: h.cout.Token, Result: Result{FailedCheck: -1}, Err: err}, out)
	}
}

// ctlEntry is the group's shard-map entry as its applied configuration holds it, each voter on its
// node, or nil while that configuration names a voter of no known node.
func (h *CtlHost) ctlEntry() *Group {
	_, cs := h.shard.Applied()
	g := &Group{ID: h.group}
	for _, id := range slices.Sorted(slices.Values(cs.Voters)) {
		at, ok := h.shard.Raft().Node(id)
		if !ok {
			return nil
		}
		g.Voters = append(g.Voters, Replica{ID: id, Node: at.Node})
		g.LastID = max(g.LastID, id)
	}
	return g
}

func (h *CtlHost) answer(ctx *core.Context, a *Answer, out *CtlHostOutput) {
	h.cout.Reset()
	if err := h.ctl.Answer(h.shard.State(), a, &h.cout); err != nil {
		h.cannotRead(ctx, err, out)
		return
	}
	h.handOut(ctx, out)
}

// handOut turns the Control's output into the host's: its group's plan to its replica, a voter of
// the group on its node's loop 0; the sessions started; a committed table's
// delta sent to every node heard from within NodeDownAfter, and the whole table to each node named
// that is; and the session table pushed to every such node, or to each node named that is.
func (h *CtlHost) handOut(ctx *core.Context, out *CtlHostOutput) {
	for _, g := range h.cout.Plans {
		if g.ID != h.group {
			continue
		}
		h.plan = h.plan[:0]
		for _, v := range g.Voters {
			h.plan = append(h.plan, raftshard.Peer{ID: v.ID, Node: core.NodeID{Node: v.Node}})
		}
		h.shard.Raft().SetPlan(h.plan)
	}
	out.Started = append(out.Started, h.cout.Started...)
	for _, s := range h.cout.Started {
		i := slices.IndexFunc(h.starting, func(w starter) bool { return w.at.Node == s.Node && w.request == s.Request })
		if i < 0 {
			continue
		}
		a := core.Action{Kind: core.ActNetSend, Peer: h.starting[i].at, Reply: true}
		if EncodeStarted(ctx.Pool, h.group, s.Request, s.ID, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
		h.starting = slices.Delete(h.starting, i, i+1)
	}
	h.nodes = slices.DeleteFunc(h.nodes, func(n heardNode) bool { return ctx.Now-min(n.heard, ctx.Now) >= chunkstore.NodeDownAfter })
	for _, n := range h.nodes {
		if h.cout.Push {
			h.send(ctx, n.at, KindDelta, out)
		}
		if slices.Contains(h.cout.Tables, n.at.Node) {
			h.send(ctx, n.at, KindTable, out)
		}
	}
	if !h.cout.SessionPush && len(h.cout.SessionTables) == 0 {
		return
	}
	t := h.ctl.SessionTable().Storage()
	for _, n := range h.nodes {
		if h.cout.SessionPush || slices.Contains(h.cout.SessionTables, n.at.Node) {
			h.push(ctx, n.at, 0, &t, out)
		}
	}
}

// send sends a node the committed placement table whole, or the delta just committed, only under the
// leader's lease and on a connection the node's present start opened or took: a restarted node takes
// its first table as no older than any its previous run held (#357), which a leader cut off from the
// other voters, or a connect that completes after the restart, would break. One not sent, for the
// lease or for want of a buffer, leaves the node's replicas to find the gap and fetch the table.
func (h *CtlHost) send(ctx *core.Context, to core.NodeID, kind byte, out *CtlHostOutput) {
	if !h.leased(ctx) {
		return
	}
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true, Established: true}
	var err error
	if kind == KindDelta {
		err = EncodeDelta(ctx.Pool, h.group, &h.cout.Delta, &a.Msg)
	} else {
		err = EncodeTable(ctx.Pool, h.group, h.ctl.Table(), &a.Msg)
	}
	if err == nil {
		out.Actions = append(out.Actions, a)
	}
}

// push sends t to a node under token. One the pool has no buffer for is not sent: the node's next
// heartbeat shows it behind, or it fetches again.
func (h *CtlHost) push(ctx *core.Context, to core.NodeID, token uint64, t *chunkstore.SessionTable, out *CtlHostOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
	if EncodeSessions(ctx.Pool, h.group, token, t, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}

// after takes the log's events, writes the replica's round to the log, follows the replica's
// leadership, hands each answer to the Txn's proposer, the Server or the Control, which steps
// again, and gathers the replica's and the log's actions. A checkpoint with no room fails, which
// stops the host: only a checkpoint frees a segment.
func (h *CtlHost) after(ctx *core.Context, out *CtlHostOutput) {
	for {
		if h.cp.running && h.err == nil && h.disk.Log.CheckpointStalled() {
			h.disk.Log.FailStalled(ctx, &h.lout)
		}
		h.logEvents(ctx, out)
		// A due checkpoint begins only while no round of the replica is in flight, before its next
		// one is written, so the checkpoint's Rewrite may write its entries again. The host runs no
		// cleaner and frees segments only when a checkpoint ends, so a log stalled for room begins
		// one however few records follow the last manifest, the round just written included.
		landed := h.shard != nil && (h.sout.Raft.Flush != 0 || !h.shard.Raft().Flushing())
		if h.mayCheckpoint() && (landed && h.disk.Log.CheckpointDue() || h.disk.Log.Stalled()) {
			h.fail(h.checkpoint(ctx), out)
		}
		if r := h.sout.Raft.Flush; r != 0 && h.err == nil {
			h.sout.Raft.Flush = 0
			h.fail(h.disk.Write(ctx, ctlOwner, r, &h.sout.Raft.Round, &h.lout), out)
			if h.mayCheckpoint() && h.disk.Log.Stalled() {
				h.fail(h.checkpoint(ctx), out)
			}
		}
		if h.shard == nil || h.err != nil {
			break
		}
		h.lead(ctx, out)
		if len(h.sout.Answers) == 0 {
			break
		}
		h.answers = append(h.answers[:0], h.sout.Answers...)
		h.sout.Answers = h.sout.Answers[:0]
		out.Actions = h.sv.Reply(ctx, h.answers, out.Actions)
		for i := range h.answers {
			if h.answers[i].Token&ServerToken == 0 && h.ctl != nil {
				h.answer(ctx, &h.answers[i], out)
				h.step(ctx, out)
			}
		}
	}
	if h.ctl != nil {
		h.settle(ctx, out)
	}
	if h.shard != nil {
		h.maint = append(h.maint[:0], h.unreads...)
		if h.ctl != nil {
			h.maint = h.ctl.Maintained(h.maint)
		} else if at, ok := h.shard.Raft().Node(h.id); ok && h.unread {
			h.maint = append(h.maint, at.Node)
		}
		h.shard.Raft().SetMaintenance(h.maint)
	}
	out.Actions = append(out.Actions, h.sout.Raft.Actions...)
	h.tag(out.Actions)
	out.Actions = append(out.Actions, h.lout.Actions...)
	h.sout.Reset()
	h.lout.Reset()
	h.seen = 0
}

// mayCheckpoint reports whether the host may begin a checkpoint: it runs, on its log, with none running.
func (h *CtlHost) mayCheckpoint() bool {
	return h.disk != nil && h.disk.Log != nil && h.shard != nil && h.err == nil && !h.cp.running
}

// logEvents takes the log's events: a durable round goes to the replica, a restart's replay to
// its storage, and the replica starts once the replay ends.
func (h *CtlHost) logEvents(ctx *core.Context, out *CtlHostOutput) {
	for ; h.seen < len(h.lout.Events) && h.err == nil; h.seen++ {
		ev := h.lout.Events[h.seen]
		var err error
		switch ev.Kind {
		case disklog.Durable:
			if err = h.pieceDurable(ctx, &ev); err != nil {
				break
			}
			h.dones, err = h.disk.Durable(ctx, &ev, &h.lout, h.dones[:0])
			for _, d := range h.dones {
				switch {
				case d.Owner == recordsOwner:
					err = h.recordsDurable(ctx, d.Round, out)
				case d.Round == deletionRound:
					h.del.durable = true
					h.tellDeleted(ctx, out)
				case h.deletion.Deleted:
				case h.shard == nil:
					err = h.start(ctx, out)
				default:
					h.shard.Durable(ctx, d.Round, &h.sout)
				}
			}
		case disklog.ManifestLoaded:
			err = notCtlCheckpoint(h.loadManifest(ctx))
		case disklog.BlobRead:
			err = notCtlCheckpoint(h.blobRead(ctx, &ev))
		case disklog.CheckpointDone:
			err = h.checkpointDone(ctx)
		case disklog.Replayed:
			if !h.replayed && !holdsCtlRound(&ev) {
				err = ErrNotCtlLog
				break
			}
			h.replayed = true
			err = h.disk.Replayed(&ev)
		case disklog.Recovered:
			var log *disklog.Log
			if lsn := h.rec.Lost(); lsn != 0 {
				err = &disklog.CorruptError{LSN: lsn}
			} else if log, err = h.rec.Log(ctx); err == nil && uint64(h.cfg.Tree.MaxPiece) > log.MaxBlobBytes() {
				err = lsm.ErrBadConfig
			} else if err == nil {
				if lsn := h.rec.Headerless(); lsn != 0 {
					out.Errs = append(out.Errs, fmt.Errorf("%w: from record %d on", errHeaderless, lsn))
				}
				log.Recount(nil)
				h.disk.Recovered(log)
				h.rec = nil
				st := h.cfg.Raft.Storage
				switch err = h.recs.load(); {
				case err != nil:
				case st.Deleted():
					h.deletion, h.del.durable = raftshard.Round{Removed: true, Deleted: true}, true
					if err = h.start(ctx, out); err == nil && h.sawDeleted() {
						err = ErrDeleted
					} else if err == nil {
						h.tellDeleted(ctx, out)
					}
				case !h.replayed:
					if err = st.ApplySnapshot(raftpb.Snapshot{Metadata: h.boot}); err == nil {
						err = h.writeBoot(ctx, h.boot)
					}
				default:
					err = h.start(ctx, out)
				}
			}
		case disklog.Failed, disklog.InDoubt, disklog.RecoveryFailed, disklog.CheckpointFailed:
			err = ev.Err
		}
		h.fail(err, out)
	}
}

// holdsCtlRound reports whether a log's record holds a round of the group, as its first, the boot
// round, does: a storage node writes no Raft blob under the group's owner, its chunk index's.
func holdsCtlRound(ev *disklog.Event) bool {
	return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool {
		return e.IsRaft() && e.Owner == ctlOwner
	})
}

// notCtlCheckpoint names a checkpoint whose runs, checksummed whole, do not load as the group's
// state, nor give its base, as a log another kind of daemon wrote: a storage node's chunk index
// shares the owner the group's tree has.
func notCtlCheckpoint(err error) error {
	if errors.Is(err, lsm.ErrMalformed) || errors.Is(err, ErrMalformed) {
		return fmt.Errorf("%w: its checkpoint is not the group's state: %w", ErrNotCtlLog, err)
	}
	return err
}

// fail stops the host for good on err, a failed disk or a log that does not replay.
func (h *CtlHost) fail(err error, out *CtlHostOutput) {
	if err != nil && h.err == nil {
		h.err, h.ctl, h.admins = err, nil, nil
		out.Errs = append(out.Errs, err)
	}
}

// lead drops the Control of a replica no longer leading its term, and reads one for a leader
// whose lease runs, which needs an entry of its term applied; the leader reports its own replica
// to it at once, so finalize waits for its release, and a host below the committed format level
// stops before the Control takes anything.
func (h *CtlHost) lead(ctx *core.Context, out *CtlHostOutput) {
	r := h.shard.Raft()
	if h.ctl != nil && (r.Leader() != h.id || r.Term() != h.term) {
		h.ctl, h.starting, h.admins = nil, h.starting[:0], h.admins[:0]
	}
	if h.ctl != nil || h.term == r.Term() || !r.LeaseRead(ctx) {
		return
	}
	h.term = r.Term()
	c, err := h.read(h.shard.State(), h.term)
	if err != nil {
		h.cannotRead(ctx, err, out)
		return
	}
	h.seeRecord(ctx.Now, out)
	c.recordAt, c.recordLate, c.quiet = h.recordAt, h.recordLate, h.quietNodes(ctx)
	h.ctl, h.unread, h.reportAt = c, false, 0
	h.reportOwn(ctx, out)
}

// cannotRead drops the Control of a leader that cannot read the control record in its applied state,
// as a build older than the record's or one whose copy is damaged cannot, and tells the other voters
// at once. Until it can read it, after hands its leadership to a voter that has not said the same;
// when every one has, it keeps the lead, so the elections end. It still votes, stores and stands: with
// another voter down, it may alone hold the newest entries, and only as a leader can it pass them on.
func (h *CtlHost) cannotRead(ctx *core.Context, err error, out *CtlHostOutput) {
	if !h.unread {
		out.Errs = append(out.Errs, fmt.Errorf("meta: this voter cannot read the control record at index %d, so it hands the lead to a voter that can: its build is older than the one that wrote the record, or its copy is damaged: %w", h.shard.State().Applied(), err))
	}
	h.ctl, h.starting, h.admins = nil, h.starting[:0], h.admins[:0]
	h.unread, h.unreadAt, h.reportAt = true, h.shard.State().Applied(), 0
	h.reportOwn(ctx, out)
}

// reads takes whether the voter on node says it can read the control record.
func (h *CtlHost) reads(node uint32, can bool) {
	if i, ok := slices.BinarySearch(h.unreads, node); ok && can {
		h.unreads = slices.Delete(h.unreads, i, i+1)
	} else if !ok && !can {
		h.unreads = slices.Insert(h.unreads, i, node)
	}
}

// seeRecord notes when the applied disk record changes version. A voter cut off for long, not restarted, takes those it catches up on for new.
func (h *CtlHost) seeRecord(now core.Tick, out *CtlHostOutput) {
	if h.seenFrom == 0 {
		h.seenFrom = now
	}
	k := ctlKey(CtlMembership, nil)
	var r ScanResult
	if err := h.shard.State().Scan(k, append(slices.Clone(k), 0), 1, &r); err != nil {
		out.Errs = append(out.Errs, err)
		return
	}
	if len(r.KVs) == 1 && !bytes.Equal(r.KVs[0].Value, h.recordV) {
		h.recordV, h.recordAt, h.recordLate = slices.Clone(r.KVs[0].Value), now, now-h.seenFrom < AgeStep
	}
}

func free(ctx *core.Context, m *core.Msg) {
	if m.Buf != core.NoBuf {
		ctx.Pool.Free(m.Buf)
	}
}
