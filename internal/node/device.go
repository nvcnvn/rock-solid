package node

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// MetaTimer is the Raft timer of the MetaStore replica a device hosts first, MetaTimer+i that of
// the i-th.
const MetaTimer core.TimerID = 0x6d657461 << 32

// DeviceConfig is one device of a node: its stable identity, its size in blocks, its class, the
// loop that owns it, its store's settings, the seed of its source, which the daemon takes from
// the operating system at each start, so a format a crash cut short is formatted again under
// another log ID, the control-plane group's ID, the voter its replica reports to until
// Authority names another, and the error opening the device, if any, which leaves it failed;
// Host is the loop that owns the device, Rounds its log there, Metas the settings of the
// MetaStore replicas the disk may hold, one per group: a store opened restores each replica its
// manifest names, under the group, replica ID and owner the disk records, with the rest of the
// settings of its group's entry here, or closed if none (Unmapped); and Meta the settings Plans
// gives a new replica its own on, its tree's and the leases of the device's loop, which every
// replica the device hosts and its chunk replica share. Unread is its server's (meta.Server.Unread).
type DeviceConfig struct {
	Device uint64
	Blocks uint64
	Class  string
	Loop   uint32
	Store  chunkstore.Config
	Seed   uint64
	Group  uint64
	Ctl    core.NodeID
	Err    error
	Host   *loop.Loop
	Rounds *loop.Log
	Metas  []meta.RoundConfig
	Meta   meta.RoundConfig
	Unread func(core.NodeID) bool
}

// DeviceOutput is what a call into a Device asks of its loop and of the node's machine: actions;
// once its start ends, the disk Opened for Node.Opened, or Failed for Node.Failed; from its
// replica and its server, a session ask for Node.Ask, a table fetch for Node.FetchTable, and the
// session version and placement epoch it holds and, if Acks, the deleting volumes whose round its
// store does not acknowledge, when they changed, for Node.Held, Node.HeldEpoch and Node.Unacked;
// if Sweeps, the deleting volumes its disk swept, when they changed, for Node.Swept;
// from its server, the sessions to evict for Node.Evict; and, if Reported, its MetaStore
// replicas' reports, their halts and the deleting volume records of those that lead, for
// Node.Replicas, Node.Halts and Node.Deleting.
type DeviceOutput struct {
	Actions []core.Action
	Opened  *meta.OpenedDisk
	// Headerless and Overwritten are, with Opened, the store's (chunkstore.Store).
	Headerless  uint64
	Overwritten []disklog.LostAt
	// Rereading is, once a start, the first log block the store waits to read again (chunkstore.Store.Rereading).
	Rereading core.LBA
	Failed    bool
	Ask       uint64
	Fetch     bool
	Held      uint64
	Epoch     uint64
	Reported  bool
	Metas     []meta.ReplicaReport
	Halts     []meta.Halt
	Deleting  []chunkstore.DeletingVolume
	Evicts    []uint64
	Unacked   []chunkstore.DeletingVolume
	Acks      bool
	Swept     []meta.SweptVolume
	Sweeps    bool
	// Trace is the records of the replica's output, for the loop's recorder.
	Trace []trace.Record
}

// Reset empties the output for reuse.
func (o *DeviceOutput) Reset() {
	*o = DeviceOutput{Actions: o.Actions[:0], Metas: o.Metas[:0], Halts: o.Halts[:0], Deleting: o.Deleting[:0], Unacked: o.Unacked[:0], Swept: o.Swept[:0], Evicts: o.Evicts[:0], Trace: o.Trace[:0]}
}

// Clone is o without its actions, for the node's loop; false when it holds nothing for the node.
func (o *DeviceOutput) Clone() (DeviceOutput, bool) {
	c := *o
	c.Actions, c.Trace = nil, nil
	if o.Opened != nil {
		d := *o.Opened
		c.Opened = &d
	}
	c.Metas, c.Halts, c.Deleting, c.Unacked, c.Swept, c.Evicts = slices.Clone(o.Metas), slices.Clone(o.Halts), slices.Clone(o.Deleting), slices.Clone(o.Unacked), slices.Clone(o.Swept), slices.Clone(o.Evicts)
	return c, c.Opened != nil || c.Failed || c.Ask != 0 || c.Fetch || c.Held != 0 || c.Acks || c.Sweeps || c.Epoch != 0 || c.Reported || c.Rereading != 0 || len(c.Evicts) != 0
}

type devicePhase uint8

const (
	recovering devicePhase = iota
	formatting
	opened
	failed
)

// Device is one device's machine on the loop that owns it. It recovers the device's store, and
// formats it or leaves it failed as chunkstore.StartDevice says; once the store serves, it runs
// the replica as the disk the committed membership names for its log, which the replica's
// placement table names it by. Until then it keeps the newest session and placement tables and
// the authority, which the replica starts with. It hosts the disk's MetaStore replicas on the
// round driver of its loop, routes the store's mail to them and their replies to the store, and
// serves the Txns sent to them.
// Its asks for a session table number its replica's and its server's on one line: asks is the
// newest, and each one's newest ask and the device's number for it.
type Device struct {
	asks, repAsk, repAt, srvAsk, srvAt uint64
	cfg                                DeviceConfig
	rng                                *core.Rand
	start                              lease.Time
	// purges holds the purger facts Facts hands out, one per metadata group, so a call allocates none.
	purges []ops.PurgeFacts
	phase  devicePhase
	// startErr is why its start failed, nil while it has not, and heldData whether it ever held
	// rock-solid data, as ops.Disk's HeldData says.
	startErr error
	heldData string
	st       *chunkstore.Store
	rep      *chunkstore.Replica
	jobsOut  []jobOut
	log      uint64
	// restarted is set when the store was opened rather than formatted, reread once Rereading was output.
	restarted, reread bool
	// held and epoch are the session version and placement epoch last output, unacked the deleting
	// volumes the store did not acknowledge, and unack the scratch they are found in.
	held, epoch    uint64
	unacked, unack []chunkstore.DeletingVolume
	// dropped is the newest epoch of a delta dropped before the replica ran.
	dropped uint64
	opened  meta.OpenedDisk
	sess    chunkstore.SessionTable
	table   chunkstore.Table
	auth    core.NodeID
	hasAuth bool
	sout    chunkstore.Output
	rout    chunkstore.ReplicaOutput
	rp      chunkstore.Report
	frame   []byte
	// tableFacts is the replica's table as the facts last copied it, copied again at a new epoch only.
	tableFacts ops.Table
	// reads gathers a primary's recovery reads for the facts.
	reads []chunkstore.SourceReads
	// metas are the MetaStore replicas by the slot their Raft timer names, a removed one keeping
	// its slot, taking no event, until the store takes its removal, and nil in a free slot (a timer
	// it armed may reach the next one there, harmless as a replica ticks by the clock); groups
	// each hosted one's slot by its group, sv the server of their Txns, and removed the replicas
	// removed that a manifest a restart may load still names.
	metas   []*meta.RoundShard
	groups  map[uint64]int
	sv      *meta.Server
	removed []removedMeta
	// deleted are the replicas a delete removed, which no plan hosts again, as a stale one may
	// still name them.
	deleted []meta.ReplicaRef
	// halts are the replicas halted at the last report, each since the first report that found it
	// halted; peers the loops hosting their peers, which the chunk replica renews leases with.
	halts []meta.Halt
	peers []core.NodeID
	// unmapped are the replicas of a group the shard map no longer names, one a restart restored
	// with no settings in Metas or one that ran when a newer map dropped its group: hosted, so the
	// store keeps their runs and checkpoints, but closed, taking no timer, Raft message or request,
	// so none votes, appends, serves or asks a session anything, until a delete removes them.
	unmapped []disklog.Replica
	ph       purgeHost
	sw       sweepHost
}

// removedMeta is a removed MetaStore replica: its group, replica ID and owner key, and whether
// the store has taken its removal, which waits for its rounds in flight (loop.ReplyRemoved).
type removedMeta struct {
	group, id uint64
	owner     uint32
	slot      int
	reported  bool
}

// NewDevice starts recovering the device's store, or fails it at once on cfg.Err.
func NewDevice(ctx *core.Context, cfg DeviceConfig, out *DeviceOutput) *Device {
	d := &Device{cfg: cfg, rng: core.NewRand(cfg.Seed), start: lease.Now(ctx), auth: cfg.Ctl, hasAuth: cfg.Ctl != core.NodeID{},
		groups: map[uint64]int{}, sv: meta.NewServer()}
	d.sv.Unread = cfg.Unread
	d.cfg.Store.Replicas, d.cfg.Store.Log = d.restore, cfg.Store.Log.ScaledTo(cfg.Blocks*core.BlockSize)
	err := cfg.Err
	if err == nil {
		d.st, err = chunkstore.Open(ctx, d.cfg.Store, cfg.Blocks, &d.sout)
	}
	d.settle(ctx, err, out)
	return d
}

// ErrTwoOfAGroup stops a restart whose disk holds two MetaStore replicas of one group.
var ErrTwoOfAGroup = errors.New("node: the disk holds two MetaStore replicas of one group")

// restore hosts the replica the manifest a restart loaded names, before the replay, under the
// blob bound of the log the disk holds, which a volume grown since its format keeps.
func (d *Device) restore(owner uint32, rep disklog.Replica, maxBlob uint64) error {
	if _, hosted := d.groups[rep.Group]; hosted {
		return fmt.Errorf("%w: replica %d of group %d", ErrTwoOfAGroup, rep.ID, rep.Group)
	}
	var cfg meta.RoundConfig
	if i := slices.IndexFunc(d.cfg.Metas, func(c meta.RoundConfig) bool { return c.Shard.Raft.Group == rep.Group }); i >= 0 {
		cfg = d.cfg.Metas[i]
	} else {
		cfg = MetaSettings(d.cfg.Meta, &meta.Group{ID: rep.Group}, nil)
		d.unmapped = append(d.unmapped, rep)
	}
	cfg.Owner, cfg.Shard.Raft.ID, cfg.Open, cfg.MaxBlob = owner, rep.ID, true, maxBlob
	d.host(cfg)
	return nil
}

// ErrHosted refuses a MetaStore replica of a group the device hosts one of, or removed one of
// whose removal its store has yet to take, or whose owner key its store may not give a new shard
// yet.
var ErrHosted = errors.New("node: the device hosts the group, or its owner key is not reusable")

// ErrNotServing refuses a MetaStore replica on a device whose store does not serve.
var ErrNotServing = errors.New("node: the device's store does not serve")

// AddMeta hosts a new MetaStore replica, which writes its group's boot state as its first round.
func (d *Device) AddMeta(cfg meta.RoundConfig) error {
	if d.phase != opened {
		return ErrNotServing
	}
	group := cfg.Shard.Raft.Group
	_, hosted := d.groups[group]
	d.forget()
	if hosted || slices.ContainsFunc(d.removed, func(r removedMeta) bool { return r.group == group && !r.reported }) || !d.st.Reusable(cfg.Owner) {
		return ErrHosted
	}
	cfg.Open, cfg.MaxBlob = false, d.st.Log().MaxBlobBytes()
	d.host(cfg)
	return nil
}

// Meta is the device's MetaStore replica of group, or nil.
func (d *Device) Meta(group uint64) *meta.RoundShard {
	if i, ok := d.groups[group]; ok {
		return d.metas[i]
	}
	return nil
}

// ErrNoReplica refuses to remove a MetaStore replica of a group the device hosts none of.
var ErrNoReplica = errors.New("node: the device hosts no replica of the group")

// RemoveMeta takes the device's replica of group off its loop and deletes it, answering every Txn
// it holds dropped. The disk's next manifest leaves it out.
func (d *Device) RemoveMeta(ctx *core.Context, group uint64, out *DeviceOutput) error {
	if d.phase != opened {
		return ErrNotServing
	}
	i, ok := d.groups[group]
	if !ok {
		return ErrNoReplica
	}
	a := d.metas[i]
	delete(d.groups, group)
	d.removed = append(d.removed, removedMeta{group: group, id: a.ReplicaID(), owner: a.Owner(), slot: i})
	out.Actions = a.Remove(ctx, out.Actions)
	return nil
}

// Removing is the number of replicas the device removed that a restart may still restore.
func (d *Device) Removing() int {
	d.forget()
	return len(d.removed)
}

// forget drops the removals a restart would restore no more: the store took each one, and the
// manifest a restart loads leaves its replica out. An ask about one is answered Gone then, as
// about a replica the device never held.
func (d *Device) forget() {
	d.removed = slices.DeleteFunc(d.removed, func(r removedMeta) bool { return r.reported && d.st.LeftOut(r.owner) })
}

// leftOut reports whether a restart would restore replica id of group no more, if the device
// removed it.
func (d *Device) leftOut(group, id uint64) bool {
	d.forget()
	return !slices.ContainsFunc(d.removed, func(r removedMeta) bool { return r.group == group && r.id == id })
}

// host puts the replica cfg describes on the device's loop and makes it known to the store, in
// one call. A replica its storage's boot configuration does not name, one its group added after its
// first plan, joins with empty storage.
func (d *Device) host(cfg meta.RoundConfig) {
	if !slices.Contains(cfg.Shard.Raft.Storage.Base().ConfState.Voters, cfg.Shard.Raft.ID) {
		cfg.Shard.Raft.Storage = raftshard.NewStorage()
	}
	i := slices.Index(d.metas, nil)
	if i < 0 {
		i = len(d.metas)
		d.metas = append(d.metas, nil)
	}
	cfg.Shard.Raft.Timer, cfg.Answered = MetaTimer+core.TimerID(i), d.sv.Reply
	if d.cfg.Meta.Shard.Raft.Holder != nil {
		cfg.Shard.Raft.Holder, cfg.Shard.Raft.Grantor = d.cfg.Meta.Shard.Raft.Holder, d.cfg.Meta.Shard.Raft.Grantor
	}
	a := meta.NewRoundShard(d.cfg.Host, d.cfg.Rounds, cfg)
	d.st.AddRemote(cfg.Owner, int(d.cfg.Loop), uint32(a.ID()), disklog.Replica{Group: cfg.Shard.Raft.Group, ID: cfg.Shard.Raft.ID})
	d.metas[i] = a
	d.groups[cfg.Shard.Raft.Group] = i
}

// dropMetas takes the replicas the device restored off the loop when its store does not serve:
// they wrote nothing, and no store knows them.
func (d *Device) dropMetas() {
	for _, a := range d.metas {
		d.cfg.Host.RemoveShard(a.ID())
		a.Close()
	}
	d.metas = d.metas[:0]
	clear(d.groups)
}

// Replica is the device's replica, nil until the membership names its log.
func (d *Device) Replica() *chunkstore.Replica { return d.rep }

// closed reports whether the replica in slot i is unmapped.
func (d *Device) closed(i int) bool {
	return slices.ContainsFunc(d.unmapped, func(r disklog.Replica) bool {
		j, ok := d.groups[r.Group]
		return ok && j == i
	})
}

// Unmapped is each MetaStore replica the device keeps closed, as the shard map names no group of
// it.
func (d *Device) Unmapped() []disklog.Replica { return d.unmapped }

// Store is the device's store, nil once its start failed.
func (d *Device) Store() *chunkstore.Store { return d.st }

// OnEvent takes a disk completion, a timer, a message or a lost peer for the device's store or
// replica; a message before the replica runs is dropped, and the replica drops a Raft group's.
func (d *Device) OnEvent(ctx *core.Context, ev *core.Event, out *DeviceOutput) {
	switch {
	case ev.Kind == core.EvNetRecv && ev.Msg.Group():
		in := ev.Msg.Inline()
		read := len(in) > 9 && in[9] == meta.KindRead
		if out.Actions = d.recvGroup(ctx, ev, out.Actions); !read {
			out.Actions = d.free(ctx, out.Actions)
		}
		d.serverAsks(out)
		d.purge(ctx, out)
		return
	case ev.Kind == core.EvTimer && ev.Timer >= MetaTimer && ev.Timer-MetaTimer < core.TimerID(len(d.metas)):
		if a := d.metas[ev.Timer-MetaTimer]; a != nil && !d.closed(int(ev.Timer-MetaTimer)) {
			out.Actions = d.free(ctx, a.OnEvent(ctx, ev, out.Actions))
			d.serverAsks(out)
			d.purge(ctx, out)
		}
		return
	case d.purgeEvent(ctx, ev, out), d.sweepEvent(ctx, ev, out), d.rep != nil && ev.Kind == core.EvNetRecv && d.purgeAnswer(ctx, ev, out):
		d.purge(ctx, out)
		if d.sw.answered {
			d.sweep(ctx, out)
		}
		return
	case d.rep != nil:
		d.rep.OnEvent(ctx, ev, &d.rout)
		d.take(ctx, out)
		if d.ph.answered {
			d.purge(ctx, out)
		}
		if d.sw.answered {
			d.sweep(ctx, out)
		}
		return
	case ev.Kind == core.EvNetRecv:
		free(ctx, &ev.Msg)
		return
	case d.st != nil && (ev.Kind == core.EvDiskDone || ev.Kind == core.EvTimer):
		d.st.OnEvent(ctx, ev, &d.sout)
	}
	d.settle(ctx, nil, out)
}

// recvGroup hands a MetaStore group's message to the device's replica of the group: a Txn or Read
// through the server, which answers one for a group hosted nowhere here, or closed, as NotLeader;
// an ask about a replica the device does not host, once its store serves and so has restored every
// replica the disk holds, is answered Gone, unless the device removed it and a restart would still
// restore it; another message for no replica here, or for a closed one, is dropped.
func (d *Device) recvGroup(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	in := ev.Msg.Inline()
	var a, open *meta.RoundShard
	var s *meta.Shard
	if len(in) > 9 {
		group := binary.LittleEndian.Uint64(in[1:])
		if a = d.Meta(group); a != nil && !d.closed(d.groups[group]) {
			if open = a; a.Err() == nil {
				s = a.Shard()
			}
		}
	}
	var gone core.Action
	switch group, id, asked := raftshard.Asked(&ev.Msg); {
	case len(in) > 9 && in[9] == meta.KindTxn:
		return d.sv.ServeRound(ctx, ev, open, acts)
	case len(in) > 9 && in[9] == meta.KindRead:
		return d.sv.ServeRead(ctx, ev, s, acts)
	case len(in) > 9 && in[9] == meta.KindExport:
		return d.sv.ServeExport(ctx, ev, s, acts)
	case asked && d.phase == opened && (a == nil || a.ReplicaID() != id):
		if d.leftOut(group, id) && raftshard.Gone(&ev.Msg, ev.Peer, &gone) {
			acts = append(acts, gone)
		}
	case open != nil:
		return open.OnEvent(ctx, ev, acts)
	}
	free(ctx, &ev.Msg)
	return acts
}

// OnReply takes what a MetaStore replica replied its disk's owner, for the store, which acts on it
// at the next OnLog.
func (d *Device) OnReply(r loop.Reply) {
	if d.st == nil {
		return
	}
	switch r.Kind {
	case loop.ReplyReplay:
		d.st.RemoteReplay(r.Owner, r.LSN)
	case loop.ReplyFull:
		d.st.RemoteFull()
	case loop.ReplyPiece:
		d.st.RemotePiece(r.Owner, r.LSN, r.Data, r.Root)
	case loop.ReplyRuns:
		d.st.RemoteRuns(r.Owner, r.LSN, r.Refs, r.Bounds)
	case loop.ReplyName:
		d.st.RemoteName(r.Owner, r.LSN)
	case loop.ReplyDead:
		d.st.RemoteDead(r.Owner, r.Refs)
	case loop.ReplyCosts:
		d.st.RemoteCosts(r.Owner, r.Costs)
	case loop.ReplyRemoved:
		d.st.RemoveRemote(r.Owner, r.LSN)
		for i := range d.removed {
			if rm := &d.removed[i]; !rm.reported && rm.owner == r.Owner {
				rm.reported, d.metas[rm.slot] = true, nil
			}
		}
	}
}

// mailKinds is the loop's kind of each raftshard.MailKind.
var mailKinds = [...]loop.MailKind{
	raftshard.MailReplayed:     loop.MailReplayed,
	raftshard.MailRecovered:    loop.MailRecovered,
	raftshard.MailCheckpointed: loop.MailCheckpointed,
	raftshard.MailShare:        loop.MailShare,
	raftshard.MailFlush:        loop.MailFlush,
	raftshard.MailPiece:        loop.MailPiece,
	raftshard.MailFlushFailed:  loop.MailFlushFailed,
	raftshard.MailRun:          loop.MailRun,
	raftshard.MailRewrite:      loop.MailRewrite,
}

// mail sends the store's mail to its shards on the round driver.
func (d *Device) mail(ms []raftshard.Mail) {
	for i := range ms {
		m := &ms[i]
		d.cfg.Rounds.Send(m.Loop, loop.Mail{Shard: loop.ShardID(m.Shard), Kind: mailKinds[m.Kind], Owner: m.Owner, Ref: m.Ref, Blob: m.Blob,
			Data: m.Data, Pieces: m.Pieces, Base: m.Base, Share: m.Share, Bound: m.Bound})
	}
}

// OnLog takes an event of the store's log, or the nil that follows each disk completion, from the
// loop that owns the log.
func (d *Device) OnLog(ctx *core.Context, ev *disklog.Event, out *DeviceOutput) {
	switch {
	case d.rep != nil:
		d.rep.OnLog(ctx, ev, &d.rout)
		d.take(ctx, out)
		return
	case d.st != nil:
		d.st.OnLog(ctx, ev, &d.sout)
	}
	d.settle(ctx, nil, out)
}

// settle moves the start on once recovery or the format ends: an open store serves, StartDevice
// says to format or fail one that did not recover, and a format that does not serve has failed. A
// store serves from the start of its format, whose log ID a crash may still take back, so the disk
// is opened, and the control plane told of it, only once the format is durable.
func (d *Device) settle(ctx *core.Context, err error, out *DeviceOutput) {
	if err == nil && d.st != nil {
		err = d.st.Err()
		if err == nil && (!d.st.Serving() || !d.st.Log().Formatted()) {
			if l := d.st.Rereading(); l != 0 && !d.reread {
				d.reread, out.Rereading = true, l
			}
			d.flush(out)
			return
		}
	}
	switch act, log := chunkstore.StartDevice(d.rng, err); {
	case d.phase == recovering && act == chunkstore.StartFormat:
		d.phase = formatting
		g, gerr := disklog.GeometryFor(d.cfg.Blocks * core.BlockSize)
		if gerr == nil {
			d.dropMetas()
			d.closeStore()
			d.st, gerr = chunkstore.Format(ctx, d.cfg.Store, disklog.Superblock{LogID: log, Geometry: g}, &d.sout)
		}
		if gerr != nil {
			d.fail(gerr, out)
		}
	case (d.phase == recovering || d.phase == formatting) && act == chunkstore.StartOpened:
		d.log = d.st.Log().Superblock().LogID
		blocks := d.st.Log().Superblock().DiskBlocks()
		d.opened = meta.OpenedDisk{Device: d.cfg.Device, Log: d.log, Blocks: blocks,
			Reserve: blocks - d.st.Room(), Class: d.cfg.Class, Loop: d.cfg.Loop}
		out.Opened, out.Headerless, out.Overwritten = &d.opened, d.st.Headerless(), d.st.Overwritten()
		d.restarted = d.phase == recovering
		d.phase = opened
	case d.phase == recovering || d.phase == formatting:
		d.fail(err, out)
	}
	d.flush(out)
}

func (d *Device) fail(err error, out *DeviceOutput) {
	d.startErr, d.heldData = err, "unknown"
	switch {
	case d.phase == formatting:
		d.heldData = "no"
	case errors.Is(err, disklog.ErrCopyOnly) || errors.Is(err, disklog.ErrCorrupt) || errors.Is(err, disklog.ErrBadVersion) ||
		errors.As(err, new(*disklog.UnusableSuperblockError)):
		d.heldData = "yes"
	}
	d.dropMetas()
	d.closeStore()
	d.phase, out.Failed = failed, true
}

// closeStore gives the store's page slabs back and drops it.
func (d *Device) closeStore() {
	if d.st != nil {
		d.st.Close()
		d.st = nil
	}
}

func (d *Device) flush(out *DeviceOutput) {
	d.mail(d.sout.Mail)
	out.Actions = append(out.Actions, d.sout.Actions...)
	d.sout.Reset()
}

// Disks takes the committed membership and the pools' grants outstanding, gs, as of the leader's
// table at epoch: the replica starts
// as the disk named for the device's log, once the store serves, and learns the loop, size, log
// reserve and fill of every disk and the grants. One that starts on a table older than a delta
// dropped before it ran fetches the whole table.
func (d *Device) Disks(ctx *core.Context, ds []meta.DiskAddr, epoch uint64, gs []meta.PoolGrant, out *DeviceOutput) {
	if d.phase != opened {
		return
	}
	d.purgeAddrs(ds)
	if d.rep == nil {
		i := slices.IndexFunc(ds, func(a meta.DiskAddr) bool { return a.Log == d.log })
		if i < 0 {
			return
		}
		d.rep = chunkstore.NewReplica(chunkstore.ReplicaConfig{Disk: ds[i].Disk, Seed: d.rng.Uint64(), Start: d.start, Log: d.log, Restarted: d.restarted,
			Holder: d.cfg.Meta.Shard.Raft.Holder, Grantor: d.cfg.Meta.Shard.Raft.Grantor}, d.st)
		TakeMembership(ctx, d.rep, ds, epoch, gs)
		if d.hasAuth {
			d.rep.SetAuthority(ctx, d.auth, &d.rout)
		}
		if d.sess.Version != 0 || d.sess.Next != 0 {
			d.rep.SetSessions(ctx, d.sess, 0, &d.rout)
		}
		if d.table.Epoch != 0 {
			d.rep.SetTable(ctx, d.table, &d.rout)
		}
		out.Fetch = out.Fetch || d.table.Epoch < d.dropped
	} else {
		TakeMembership(ctx, d.rep, ds, epoch, gs)
	}
	d.take(ctx, out)
	d.sweep(ctx, out)
}

// free proposes, on each replica here, the frees of the orphans the server holds that no mount has
// open, which a Read served, an answer replied or a session table may have left. A Read's
// leaves them for the next Txn's round, or the Raft timer's, as a round of their own would hold
// up that Txn for its fsync.
func (d *Device) free(ctx *core.Context, acts []core.Action) []core.Action {
	for i, a := range d.metas {
		if !d.closed(i) {
			acts = d.sv.FreeRound(ctx, a, acts)
		}
	}
	return acts
}

// TakeMembership hands rep each disk's loop, size, log reserve and fill, and the pools' grants and write limits as of the leader's table at epoch, from the leader's answer to a node's report.
func TakeMembership(ctx *core.Context, rep *chunkstore.Replica, ds []meta.DiskAddr, epoch uint64, gs []meta.PoolGrant) {
	for _, a := range ds {
		rep.SetAddr(a.Disk, a.At)
		rep.SetDisk(a.Disk, a.Blocks, a.Reserve)
		if a.Filled {
			rep.MemberFill(ctx, a.Disk, a.Live)
		}
	}
	if !rep.GrantsAsOf(epoch) {
		return
	}
	for _, g := range gs {
		rep.SetGrants(g.Pool, g.Grant, g.Unheard)
		rep.SetPool(g.Pool, chunkstore.Pool{WriteLimit: g.WriteLimit})
	}
}

// Hand hands the replica and the server the session table h carries, answering the replica's ask
// h.Answers.
func (d *Device) Hand(ctx *core.Context, h *Hand, out *DeviceOutput) {
	if newerSessions(&h.Table, &d.sess) {
		d.sess = h.Table
	}
	d.sv.SetSessions(&h.Table, answered(h.Answers, d.srvAsk, d.srvAt))
	out.Actions = d.free(ctx, out.Actions)
	d.serverAsks(out)
	if d.rep != nil {
		d.rep.SetSessions(ctx, h.Table, answered(h.Answers, d.repAsk, d.repAt), &d.rout)
		d.take(ctx, out)
		d.sweep(ctx, out)
	}
}

// Table hands the replica a whole placement table.
func (d *Device) Table(ctx *core.Context, t *chunkstore.Table, out *DeviceOutput) {
	if t.Epoch > d.table.Epoch {
		d.table = *t
	}
	if d.rep != nil {
		d.rep.SetTable(ctx, *t, &d.rout)
		d.take(ctx, out)
	}
}

// Delta hands the replica a placement delta; before the replica runs it is dropped, and the
// replica fetches the whole table when it starts on an older one or the next delta does not
// follow its own.
func (d *Device) Delta(ctx *core.Context, dl *chunkstore.Delta, out *DeviceOutput) {
	if d.rep == nil {
		d.dropped = max(d.dropped, dl.Epoch)
	} else {
		d.rep.ApplyDelta(ctx, dl, &d.rout)
		d.take(ctx, out)
	}
}

// Take hands the device what the node's machine output, o, holds for it: the voter it moved to,
// the membership, the metadata replicas to delete, the plans and the nodes in maintenance, the session tables for this device,
// and a placement table or delta. Each membership has the device report its MetaStore replicas. A
// delete removes a closed replica whatever its term: a committed map dropped its group, whose ID no
// map names again.
func (d *Device) Take(ctx *core.Context, o *Output, out *DeviceOutput) {
	if o.Moved {
		d.Authority(ctx, o.Ctl, out)
	}
	if o.Member {
		d.Disks(ctx, o.Disks, o.Epoch, o.Grants, out)
	}
	for _, r := range o.Deletes {
		if a := d.Meta(r.Group); a != nil && a.ReplicaID() == r.ID && (d.closed(d.groups[r.Group]) || deletable(a)) && d.RemoveMeta(ctx, r.Group, out) == nil {
			d.deleted = append(d.deleted, r)
			d.unmapped = slices.DeleteFunc(d.unmapped, func(u disklog.Replica) bool { return u.Group == r.Group })
		}
	}
	if o.Member {
		d.Plans(o.Plans, o.Disks)
		d.closeDropped(o.Plans)
		for _, a := range d.metas {
			if a == nil {
				continue
			}
			if sh := a.Shard(); sh != nil {
				sh.Raft().SetMaintenance(o.Maint)
				sh.SetFormat(o.Format)
			}
		}
		d.report(ctx, out)
		d.sharePeers(ctx, out)
	}
	for i := range o.Hands {
		if o.Hands[i].Device == d.cfg.Device {
			d.Hand(ctx, &o.Hands[i], out)
		}
	}
	if o.Member {
		d.sw.heard(ctx.Now)
	}
	if o.Table != nil {
		d.Table(ctx, o.Table, out)
	}
	if o.Delta != nil {
		d.Delta(ctx, o.Delta, out)
	}
}

// closeDropped closes each replica of a group ps, the groups of the newest shard map, does not
// name. The device hosts only groups a map named, the node takes no map older than its newest, and
// no map names a dropped group's ID again, so none closed is wanted later. Empty ps is an answer
// that gave no map, or an older one.
func (d *Device) closeDropped(ps []meta.Group) {
	if len(ps) == 0 {
		return
	}
	for i, a := range d.metas {
		if a == nil || d.closed(i) || slices.ContainsFunc(ps, func(g meta.Group) bool { return g.ID == a.Group() }) {
			continue
		}
		if j, ok := d.groups[a.Group()]; ok && j == i {
			d.unmapped = append(d.unmapped, disklog.Replica{Group: a.Group(), ID: a.ReplicaID()})
		}
	}
}

// deletable reports whether a running replica a delete names may go now: it learned its removal, or
// no peer reached it yet, its term still 0, so it never took an entry or cast a vote. A delete for an
// unreached replica was sent on a report that a peer reaching it since makes stale. One not started
// yet, whose term is unknown, waits for a later delete.
func deletable(a *meta.RoundShard) bool {
	sh := a.Shard()
	if sh == nil {
		return false
	}
	removed, _ := sh.Raft().Removed()
	return removed || sh.Raft().Term() == 0
}

// Plans hosts each MetaStore replica the plans place on the device's disk, as ds names it, that it
// does not host yet, and hands each replica it hosts its group's plan, which it acts on while it
// leads, and the loop ds names for each voter of the plan. A plan with a voter on a disk ds gives
// no loop is not handed over, since its leader would remove that voter, which a later plan names
// again under the same ID. A plan naming a replica of a group the device still hosts another of, or removed one of that a restart may restore, waits for the next;
// one naming a replica a delete removed hosts nothing.
func (d *Device) Plans(ps []meta.Group, ds []meta.DiskAddr) {
	if d.phase != opened {
		return
	}
	k := slices.IndexFunc(ds, func(a meta.DiskAddr) bool { return a.Log == d.log })
	tmpl := d.cfg.metaOf(ps)
	for i := range ps {
		g := &ps[i]
		if g.ID == d.cfg.Group {
			continue
		}
		if a := d.Meta(g.ID); a != nil {
			if sh := a.Shard(); sh != nil {
				ps, all := metaPeers(g, ds)
				for _, p := range ps {
					sh.Raft().SetPeer(p.ID, p.Node)
				}
				if all {
					sh.Raft().SetPlan(ps)
				}
			}
			continue
		}
		j := -1
		if k >= 0 {
			j = slices.IndexFunc(g.Voters, func(v meta.Replica) bool { return v.Disk == ds[k].Disk })
		}
		if j < 0 || slices.Contains(d.deleted, meta.ReplicaRef{Group: g.ID, ID: g.Voters[j].ID}) {
			continue
		}
		cfg := MetaSettings(tmpl, g, ds)
		cfg.Shard.Raft.ID, cfg.Owner = g.Voters[j].ID, d.freeOwner()
		_ = d.AddMeta(cfg)
	}
}

// freeOwner is the lowest owner key above the store's own index that the store may give a new
// shard.
func (d *Device) freeOwner() uint32 {
	o := uint32(2)
	for !d.st.Reusable(o) {
		o++
	}
	return o
}

// report has the device report each MetaStore replica it hosts that runs, and those of them halted.
func (d *Device) report(ctx *core.Context, out *DeviceOutput) {
	out.Reported = true
	seen := d.halts
	d.halts = nil
	for i := range d.metas {
		sh := d.running(i)
		if sh == nil {
			continue
		}
		r := sh.Report(nil)
		out.Metas = append(out.Metas, r)
		out.Deleting = sh.Deleting(out.Deleting)
		if at := sh.Halted(); at != 0 {
			h := meta.Halt{Group: r.Group, ID: r.ID, Index: at, Cause: sh.HaltCause(), Since: ctx.Now}
			if j := slices.IndexFunc(seen, func(o meta.Halt) bool { return o.Group == h.Group && o.ID == h.ID && o.Index == h.Index }); j >= 0 {
				h.Since = seen[j].Since
			}
			d.halts = append(d.halts, h)
		}
	}
	out.Halts = append(out.Halts, d.halts...)
}

// running is the shard of the replica in slot i if it runs and the device has not removed it, or nil.
func (d *Device) running(i int) *meta.Shard {
	a := d.metas[i]
	if a == nil || a.Shard() == nil || slices.ContainsFunc(d.removed, func(r removedMeta) bool { return !r.reported && r.slot == i }) {
		return nil
	}
	return a.Shard()
}

// sharePeers has the chunk replica renew the loop's leases with every loop hosting a member of a
// running replica's configuration, on which the replicas' leader leases rest.
func (d *Device) sharePeers(ctx *core.Context, out *DeviceOutput) {
	if d.rep == nil {
		return
	}
	d.peers = d.peers[:0]
	for i := range d.metas {
		sh := d.running(i)
		if sh == nil {
			continue
		}
		_, cs := sh.Raft().Applied()
		for _, id := range slices.Concat(cs.Voters, cs.VotersOutgoing, cs.Learners) {
			if at, ok := sh.Raft().Node(id); ok && id != d.metas[i].ReplicaID() {
				d.peers = append(d.peers, at)
			}
		}
	}
	d.rep.SetLeasePeers(ctx, d.peers, &d.rout)
	d.take(ctx, out)
}

// MetaSettings is the settings of group g's replica on a device: tmpl's, with g's voters as its
// peers, each at the loop ds names for its disk, and as its storage the group's boot state, its
// Boot voters' configuration, of which a replica outside it takes none.
func MetaSettings(tmpl meta.RoundConfig, g *meta.Group, ds []meta.DiskAddr) meta.RoundConfig {
	cfg := tmpl
	cfg.Shard.Raft.Group, cfg.Shard.Raft.Seed = g.ID, tmpl.Shard.Raft.Seed^g.ID
	cfg.Shard.Raft.Peers, _ = metaPeers(g, ds)
	cfg.Shard.Raft.Storage = raftshard.NewStorage()
	if g.Boot > 0 {
		cs := raftpb.ConfState{}
		for id := uint64(1); id <= g.Boot; id++ {
			cs.Voters = append(cs.Voters, id)
		}
		if err := cfg.Shard.Raft.Storage.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: cs}}); err != nil {
			panic(err)
		}
	}
	return cfg
}

// metaPeers is g's voters, each at the loop ds names for its disk; one on a disk ds lacks is left
// out, and its replica learns it from the voter's own messages; all reports that none was.
func metaPeers(g *meta.Group, ds []meta.DiskAddr) (ps []raftshard.Peer, all bool) {
	for _, v := range g.Voters {
		if k := slices.IndexFunc(ds, func(a meta.DiskAddr) bool { return a.Disk == v.Disk }); k >= 0 {
			ps = append(ps, raftshard.Peer{ID: v.ID, Node: ds[k].At})
		}
	}
	return ps, len(ps) == len(g.Voters)
}

// MetaSettingsOf is MetaSettings of each group in ps but the control-plane group's, for
// DeviceConfig.Metas.
func MetaSettingsOf(tmpl meta.RoundConfig, ctlGroup uint64, ps []meta.Group, ds []meta.DiskAddr) []meta.RoundConfig {
	var cs []meta.RoundConfig
	for i := range ps {
		if ps[i].ID != ctlGroup {
			cs = append(cs, MetaSettings(tmpl, &ps[i], ds))
		}
	}
	return cs
}

// metaOf is c's Meta for the groups of a shard map ps, whose data groups a metadata restore made
// if they are past the first generation.
func (c *DeviceConfig) metaOf(ps []meta.Group) meta.RoundConfig {
	m := c.Meta
	m.Shard.Restored = (&meta.ShardMap{Groups: ps}).Generation() > 0
	return m
}

// Authority points the replica's reports at the control-plane voter at.
func (d *Device) Authority(ctx *core.Context, at core.NodeID, out *DeviceOutput) {
	d.auth, d.hasAuth = at, true
	if d.rep != nil {
		d.rep.SetAuthority(ctx, at, &d.rout)
		d.take(ctx, out)
	}
}

// take gathers the replica's output and the versions it holds, keeping its answers to the
// purger clients on the device's own loop for loopback, and sends the authority the
// replica's asks for new intervals, and its activations and recovered intervals in a report; one
// lost, or made before the device has an authority, is made again every RetryAfter until a table
// answers it.
func (d *Device) take(ctx *core.Context, out *DeviceOutput) {
	for _, a := range d.rout.Actions {
		if a.Kind == core.ActNetSend && a.Peer == d.ph.self {
			d.ph.local = append(d.ph.local, core.Event{Kind: core.EvNetRecv, Peer: d.ph.self, Msg: a.Msg})
			continue
		}
		out.Actions = append(out.Actions, a)
	}
	out.Trace = append(out.Trace, d.rout.Trace...)
	d.mail(d.rout.Mail)
	if d.hasAuth && len(d.rout.Asks) != 0 {
		a := core.Action{Kind: core.ActNetSend, Peer: d.auth, Reply: true}
		if meta.EncodeAsks(ctx.Pool, d.cfg.Group, d.rout.Asks, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	if d.hasAuth && len(d.rout.Activations)+len(d.rout.Recovered) != 0 {
		d.rp.ID++
		d.rp.Activations, d.rp.Recovered = d.rout.Activations, d.rout.Recovered
		d.frame = chunkstore.AppendReport(d.frame[:0], &d.rp)
		a := core.Action{Kind: core.ActNetSend, Peer: d.auth, Reply: true}
		if chunkstore.Attach(ctx.Pool, &a.Msg, d.frame, core.NoBuf) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	if k := d.rout.FetchSessions; k > d.repAsk {
		d.asks++
		d.repAsk, d.repAt, out.Ask = k, d.asks, d.asks
	}
	d.serverAsks(out)
	out.Fetch = out.Fetch || d.rout.Fetch != 0 || d.rout.Whole
	if v := d.st.Sessions().Version; v != d.held {
		out.Held, d.held = v, v
	}
	d.unack = d.unack[:0]
	for _, x := range d.st.Sessions().Deleting {
		if !d.st.Acknowledges(x.Pool, x.Volume) {
			d.unack = append(d.unack, chunkstore.DeletingVolume{Pool: x.Pool, Volume: x.Volume})
		}
	}
	if !slices.Equal(d.unack, d.unacked) {
		d.unacked = append(d.unacked[:0], d.unack...)
		out.Unacked, out.Acks = append(out.Unacked[:0], d.unack...), true
	}
	newer := d.rep.Table().Epoch != d.epoch
	if newer {
		out.Epoch, d.epoch = d.rep.Table().Epoch, d.rep.Table().Epoch
	}
	d.rout.Reset()
	if newer {
		d.purgeTable(ctx, out)
	}
	d.loopback(ctx, out)
}

// serverAsks numbers the server's newest ask for a session table on the device's line into out,
// and hands on the sessions it asks to evict.
func (d *Device) serverAsks(out *DeviceOutput) {
	if k := d.sv.FetchSessions(); k > d.srvAsk {
		d.asks++
		d.srvAsk, d.srvAt, out.Ask = k, d.asks, d.asks
	}
	out.Evicts = d.sv.Evictions(out.Evicts)
}

// answered is the ask of the replica's or the server's, whose newest is ask, numbered at on the
// device's line, that an answer to the device's ask answers answers, or 0.
func answered(answers, ask, at uint64) uint64 {
	if at != 0 && answers >= at {
		return ask
	}
	return 0
}
