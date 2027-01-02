// Package node is a storage node's machine beside its replicas: its start, its heartbeat to the
// control plane and its side of session fencing (docs/design/sessions.md).
package node

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Interval is how often a node heartbeats the control plane, and how long it waits on a fetch
// before sending it again.
const Interval = core.Tick(1_000_000)

// The node's timers.
const (
	HeartbeatTimer core.TimerID = 0x6e626561
	FetchTimer     core.TimerID = 0x6e666574
	SessionTimer   core.TimerID = 0x6e736573
)

// Config is a node's place in the cluster: its ID, the release its format level is, its build, the loops of
// the control-plane group's voters and its group ID, the seed of the source its start draws
// from, which the daemon takes from the operating system at each start, its role: meta, holding
// metadata and no PG member, client, holding neither, or else storage, holding both; whether
// it holds a client session, as a node that mounts a volume does; Devices, its drives, with Held set for each that something held as the node started; and Resume, a session its
// predecessor held that it takes over under incarnation Incarnation, 0 for a new session.
type Config struct {
	Node     uint32
	Release  uint32
	Build    string
	Ctls     []core.NodeID
	Group    uint64
	Seed     uint64
	MetaOnly bool
	Client   bool
	Session  bool
	Devices  []meta.PendingDrive

	Resume, Incarnation uint64
	// Addr is where the node's first loop listens, which its reports give the others to dial; the zero value to name none.
	Addr netip.AddrPort
}

// Hand is a session table for the replica on Device, answering its ask Answers, 0 when unasked.
type Hand struct {
	Device  uint64
	Table   chunkstore.SessionTable
	Answers uint64
}

// Output is what a call into the node asks of its loop: actions; session tables to hand
// replicas; a placement table or delta to hand every replica, with SetTable or ApplyDelta; the
// committed disk membership, the pools' grants outstanding and the nodes in maintenance to hand every device; whether the node moved to another
// control-plane voter, Ctl, which every replica then reports to with SetAuthority; the metadata
// replicas to delete, each of which its last report showed had learned its removal or held no
// configuration, or of a group the newest shard map lacks; and with the
// membership, Member, the format level learned, which no kind a device writes is above, and the
// shard map's plans, unless an answer carried a newer map before, for Device.Plans.
type Output struct {
	Actions []core.Action
	Hands   []Hand
	Table   *chunkstore.Table
	Delta   *chunkstore.Delta
	Disks   []meta.DiskAddr
	Epoch   uint64
	Grants  []meta.PoolGrant
	Plans   []meta.Group
	Maint   []uint32
	Member  bool
	Format  uint32
	Moved   bool
	Ctl     core.NodeID
	Deletes []meta.ReplicaRef
}

// Reset empties the output for reuse.
func (o *Output) Reset() {
	*o = Output{Actions: o.Actions[:0], Hands: o.Hands[:0], Deletes: o.Deletes[:0]}
}

// Clone is o without its actions, copied whole, since its table, delta, membership and deletes
// alias the node's buffers, which the next message overwrites; false when it holds nothing for a
// device.
func (o *Output) Clone() (Output, bool) {
	c := Output{Disks: slices.Clone(o.Disks), Epoch: o.Epoch, Grants: slices.Clone(o.Grants), Plans: slices.Clone(o.Plans), Maint: slices.Clone(o.Maint), Member: o.Member, Format: o.Format, Moved: o.Moved, Ctl: o.Ctl,
		Deletes: slices.Clone(o.Deletes)}
	for _, h := range o.Hands {
		h.Table.Live, h.Table.Incs = slices.Clone(h.Table.Live), slices.Clone(h.Table.Incs)
		c.Hands = append(c.Hands, h)
	}
	if o.Table != nil {
		t, err := chunkstore.DecodeTable(chunkstore.AppendTable(nil, o.Table))
		if err != nil {
			panic(err)
		}
		c.Table = &t
	}
	if o.Delta != nil {
		d, err := chunkstore.DecodeDelta(chunkstore.AppendDelta(nil, o.Delta))
		if err != nil {
			panic(err)
		}
		c.Delta = &d
	}
	return c, c.Hands != nil || c.Table != nil || c.Delta != nil || c.Member || c.Moved || c.Deletes != nil
}

// replica is a device opened: its log, whether its replica runs, as it may once the node has
// handed it a membership naming its log, the session version its store holds, the placement epoch
// it holds, the newest ask it made, the ask the fetch in flight covers and the newest ask answered.
type replica struct {
	device, log              uint64
	runs                     bool
	held, epoch              uint64
	asked, covered, answered uint64
	deleting, unacked        []chunkstore.DeletingVolume
	swept                    []meta.SweptVolume
}

// Node is a storage node's machine. Its heartbeat reports the session version every running
// replica's store holds, the deleting volumes whose round one of them does not acknowledge, and the placement
// epoch every running replica holds; a table only received does not count. A device whose log no
// membership names, as one the control plane refused, runs no replica and never pins the report. A replica's ask for the session table is one fetch from the control plane at a time,
// and an answer stands for the asks made before its fetch went out, which it hands back by number.
type Node struct {
	cfg    Config
	rng    *core.Rand
	start  uint64
	opened []meta.OpenedDisk
	failed []uint64
	// formatting is the devices under format, until each is opened or failed.
	formatting []uint64
	// pending is the devices neither under format, opened nor failed yet.
	pending  []meta.PendingDrive
	reps     []replica
	table    chunkstore.SessionTable
	fetching bool
	// badSessions counts the session tables dropped as malformed.
	badSessions uint64
	fetchSeq    uint64
	fetchAt     core.Tick
	report      meta.NodeReport
	// ctl is the voter the node talks to, moveAt when it may move to another, served when it last
	// answered with a membership, the node moved to it or its clocks resumed, on both clocks, since
	// the node leaves on the faster, tableAt when it may
	// fetch the placement table again, wanted whether a fetch has had no table or delta since, and
	// placed and delta the last placement table and delta it received, and epoch the newest epoch
	// received. members counts the memberships the voter it talked to sent, the last at memberAt.
	ctl      int
	moveAt   core.Tick
	served   lease.Time
	members  uint64
	memberAt core.Tick
	tableAt  core.Tick
	wanted   bool
	placed   chunkstore.Table
	delta    chunkstore.Delta
	epoch    uint64
	disks    meta.Membership
	// addrs are where the newest answers say to dial the storage nodes, voters the control-plane voters a replacement added.
	addrs, voters []meta.NodeAddr
	routes        uint64
	// format is the highest format level an answer gave, and err why the node stops: a level
	// above its release. plant.keepRunning is the format model's neg-keep-running: the node takes
	// the membership of a level above its release and runs on.
	format uint32
	err    error
	plant  struct{ keepRunning bool }
	// metas are the metadata replicas as each device last reported them, reps their report, halts
	// and haltRep those of them halted, dels a delete received, and mapV the newest shard map
	// version received and mapped its groups' IDs.
	metas   []heldMeta
	metaRep []meta.ReplicaReport
	halts   []heldHalt
	haltRep []meta.HaltReport
	dels    []meta.ReplicaRef
	mapV    uint64
	mapped  []uint64
	// sess is the client session, if the node holds one, startAt when its start request sent may go
	// again, and beat and ans a heartbeat and an answer.
	sess    *meta.SessionClient
	grants  meta.GrantClient
	held    []meta.HeldGrant
	startAt core.Tick
	sent    uint64
	beat    meta.SessionBeat

	// earlyArmed is set while SessionTimer is armed for an early heartbeat's rate_gap to end.
	earlyArmed bool
	ans        meta.SessionAnswer
}

// Ctl is the control-plane voter the node talks to.
func (n *Node) Ctl() core.NodeID { return n.cfg.Ctls[n.ctl] }

// IsCtl reports whether at is a control-plane voter the node knows.
func (n *Node) IsCtl(at core.NodeID) bool { return slices.Contains(n.cfg.Ctls, at) }

// Addrs is where to dial the storage nodes, as their own reports to the control plane name it, and Voters the
// control-plane voters a replacement added, each by node.
func (n *Node) Addrs() []meta.NodeAddr  { return n.addrs }
func (n *Node) Voters() []meta.NodeAddr { return n.voters }

// Routes counts the answers Addrs and Voters may have changed with.
func (n *Node) Routes() uint64 { return n.routes }

// takeAddrs takes a membership's addresses: a node it does not list has no disk left and is forgotten, and one it lists
// with none, as a new leader has not heard it yet, keeps the last. An answer that lists no node at all, as a leader of a build before
// the lists sends, changes none.
func (n *Node) takeAddrs(m *meta.Membership) {
	n.routes++
	old := n.addrs
	if len(m.Addrs) > 0 {
		n.addrs = nil
	}
	for _, a := range m.Addrs {
		if i, ok := slices.BinarySearchFunc(old, a.Node, cmpAddr); ok && !a.Addr.IsValid() {
			a = old[i]
		}
		if a.Addr.IsValid() {
			n.addrs = append(n.addrs, a)
		}
	}
	for _, v := range m.Voters {
		n.takeVoter(v)
	}
}

// takeVoter adds v to the voters the node reports to and follows, or corrects its address. One deleted since stays until
// the node restarts, as one of Config.Ctls does.
func (n *Node) takeVoter(v meta.NodeAddr) {
	n.routes++
	i, ok := slices.BinarySearchFunc(n.voters, v.Node, cmpAddr)
	if ok {
		n.voters[i] = v
	} else {
		n.voters = slices.Insert(n.voters, i, v)
	}
	if at := (core.NodeID{Node: v.Node}); !n.IsCtl(at) {
		n.cfg.Ctls = append(n.cfg.Ctls, at)
	}
}

func cmpAddr(a meta.NodeAddr, node uint32) int { return cmp.Compare(a.Node, node) }

// move talks to the one at, if it is a voter, or else to the next, and sends it the fetch in
// flight and, when at is a leader a voter named, the heartbeat: a redirect's answer arrives just
// after the heartbeat it answers, so waiting for the next one would leave the node's disks a
// second longer without a membership to start on. It moves at most once an Interval: a move
// re-points every replica, each sending at once, and while the driver backs off each send fails
// with another loss.
func (n *Node) move(ctx *core.Context, at core.NodeID, known bool, out *Output) {
	i := slices.Index(n.cfg.Ctls, at)
	if !known || i < 0 {
		i = (n.ctl + 1) % len(n.cfg.Ctls)
	}
	if i == n.ctl || ctx.Now < n.moveAt {
		return
	}
	n.ctl, n.moveAt, n.served = i, ctx.Now+Interval, lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
	out.Moved, out.Ctl = true, n.Ctl()
	n.startAt = 0
	if known {
		n.heartbeat(ctx, out)
	}
	n.session(ctx, out)
	if n.fetching {
		n.fetching = false
		n.fetch(ctx, out)
	}
	if n.wanted {
		n.tableAt = 0
		n.FetchTable(ctx, out)
	}
}

// FetchTable takes a replica's ReplicaOutput.Fetch or Whole and fetches the whole placement table,
// at most once an Interval, and again on each heartbeat and move until a table or delta arrives,
// since a replica with no table never asks for one.
func (n *Node) FetchTable(ctx *core.Context, out *Output) {
	n.wanted = true
	if ctx.Now < n.tableAt {
		return
	}
	a := core.Action{Kind: core.ActNetSend, Peer: n.Ctl()}
	if meta.EncodeTableFetch(ctx.Pool, n.cfg.Group, &a.Msg) == nil {
		n.tableAt = ctx.Now + Interval
		out.Actions = append(out.Actions, a)
	}
}

// tableArrived ends a fetch with a table or delta at epoch. Only a newer epoch lets the next fetch
// go at once: one no newer cannot be what a fetch still wanted waits for, and fetching again at each
// such answer would trade messages with the leader as fast as the network carries them.
func (n *Node) tableArrived(epoch uint64) {
	if epoch > n.epoch {
		n.tableAt = 0
	}
	n.wanted, n.epoch = false, max(n.epoch, epoch)
}

// New is a node at its start, which talks to its first voter.
func New(cfg Config) *Node {
	n := &Node{cfg: cfg, rng: core.NewRand(cfg.Seed), pending: slices.Clone(cfg.Devices)}
	n.start = uint64(n.rng.Uint32()) << 32
	if cfg.Session {
		n.sess = meta.NewSessionClient(meta.ClientLease, cfg.Node, n.start, n.rng)
		if cfg.Resume != 0 {
			n.sess.Resume(cfg.Resume, cfg.Incarnation)
		}
	}
	return n
}

// Recovered takes how device's recovery ended and says what to do with it: open it, format it
// under the log ID given, or leave it failed, which the node reports from then on.
func (n *Node) Recovered(device uint64, err error) (chunkstore.DeviceStart, uint64) {
	s, log := chunkstore.StartDevice(n.rng, err)
	if s == chunkstore.StartFailed {
		n.Failed(device)
	}
	return s, log
}

// Failed reports device failed from then on, as a format that ended in an error leaves it.
func (n *Node) Failed(device uint64) {
	n.settled(device)
	if !slices.Contains(n.failed, device) {
		n.failed = append(n.failed, device)
	}
}

// Opened reports disk opened from then on; its replica counts in the report once a membership names
// its log. The node hands its store no session table: one opened again in this process has lost the
// session floor of the copies it took, which the node's newest table may be below, so it asks for one.
func (n *Node) Opened(d meta.OpenedDisk) {
	n.settled(d.Device)
	n.opened = append(n.opened, d)
	n.reps = append(n.reps, replica{device: d.Device, log: d.Log})
}

// Formatting reports device under format until it is opened or failed.
func (n *Node) Formatting(device uint64) {
	n.settled(device)
	n.formatting = append(n.formatting, device)
}

// Claimed reports device, which something else held, as one the node reads.
func (n *Node) Claimed(device uint64) {
	if i := slices.IndexFunc(n.pending, func(p meta.PendingDrive) bool { return p.Device == device }); i >= 0 {
		n.pending[i].Held = ""
	}
}

// HeldBy says of device what holds it, held, and reports whether something still does as far as the node knows.
func (n *Node) HeldBy(device uint64, held string) bool {
	i := slices.IndexFunc(n.pending, func(p meta.PendingDrive) bool { return p.Device == device && p.Held != "" })
	if i >= 0 {
		n.pending[i].Held = held
	}
	return i >= 0
}

func (n *Node) settled(device uint64) {
	n.pending = slices.DeleteFunc(n.pending, func(p meta.PendingDrive) bool { return p.Device == device })
	n.formatting = slices.DeleteFunc(n.formatting, func(d uint64) bool { return d == device })
}

// Remove takes device's replica away, as a device opened again in the same process or a failed
// store's replica stopped leaves it: the node hands it nothing more and its report names it no
// longer, so its version never pins the report. Until then a failed store's replica is handed
// every table and counts in the report like any other.
func (n *Node) Remove(device uint64) {
	n.reps = slices.DeleteFunc(n.reps, func(r replica) bool { return r.device == device })
	n.opened = slices.DeleteFunc(n.opened, func(d meta.OpenedDisk) bool { return d.Device == device })
	n.metas = slices.DeleteFunc(n.metas, func(h heldMeta) bool { return h.device == device })
	n.halts = slices.DeleteFunc(n.halts, func(h heldHalt) bool { return h.device == device })
}

// heldHalt is a halted metadata replica a device reported.
type heldHalt struct {
	device uint64
	halt   meta.Halt
}

// Halts reports the halted metadata replicas on device, each since when the device found it
// halted, which the node's heartbeats carry from then on.
func (n *Node) Halts(device uint64, hs []meta.Halt) {
	n.halts = slices.DeleteFunc(n.halts, func(h heldHalt) bool { return h.device == device })
	for _, h := range hs {
		n.halts = append(n.halts, heldHalt{device: device, halt: h})
	}
}

// heldMeta is a metadata replica a device reported.
type heldMeta struct {
	device uint64
	rep    meta.ReplicaReport
}

// Replicas reports the metadata replicas on device, which the node's heartbeats carry from then on.
func (n *Node) Replicas(device uint64, rs []meta.ReplicaReport) {
	n.metas = slices.DeleteFunc(n.metas, func(h heldMeta) bool { return h.device == device })
	for _, r := range rs {
		r.Voters = slices.Clone(r.Voters)
		n.metas = append(n.metas, heldMeta{device: device, rep: r})
	}
}

// Start sends the first heartbeat, arms the next and fetches the placement table, which the
// node's replicas start without.
func (n *Node) Start(ctx *core.Context, out *Output) {
	n.served = lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
	n.heartbeat(ctx, out)
	n.FetchTable(ctx, out)
	n.session(ctx, out)
}

// Session is the node's client session and its lease's time left now, 0 while it holds none;
// every request waits until it does.
func (n *Node) Session(ctx *core.Context) (uint64, core.Tick) {
	if n.sess == nil {
		return 0, 0
	}
	_, left, _ := n.sess.Held(lease.Now(ctx))
	return n.sess.Session(), left
}

// Sessions is the newest session table the node holds.
func (n *Node) Sessions() *chunkstore.SessionTable { return &n.table }

// Settled reports whether every storage node refuses the writes of the session's older incarnations.
func (n *Node) Settled() bool { return n.sess == nil || n.sess.Settled() }

// Fenced takes a write refused because session is fenced: if it is the node's, the node starts a
// new session.
func (n *Node) Fenced(ctx *core.Context, session uint64, out *Output) {
	if n.sess != nil {
		n.sess.Fenced(session)
		n.session(ctx, out)
	}
}

// Leave ends the node's session for good, its lease now and the session itself by a goodbye to the
// leader from boot time at on (meta.SessionClient.Leave).
func (n *Node) Leave(ctx *core.Context, at core.Tick, out *Output) {
	if n.sess != nil {
		n.sess.Leave(at)
		n.session(ctx, out)
	}
}

// Left reports whether the node holds no session, once it left.
func (n *Node) Left() bool { return n.sess == nil || n.sess.Left() }

// Grants is the node's space grants, which its mounts buffer under.
func (n *Node) Grants() *meta.GrantClient { return &n.grants }

// GrantsDue sends a heartbeat ahead of its time if a mount's flushes used half a pool's reuse
// budget and the session allows one now (meta.SessionClient.BeatEarly); otherwise the session's
// timer is armed for when it will.
func (n *Node) GrantsDue(ctx *core.Context, out *Output) {
	if n.sess == nil || !n.grants.Due() {
		return
	}
	if at, ok := n.sess.EarlyAt(lease.Now(ctx)); ok && (at <= ctx.Now || !n.earlyArmed) {
		n.session(ctx, out)
	}
}

// session sends the session's start, again each Interval until answered, its heartbeat, or, once the
// node is leaving, its goodbye, to the voter the node talks to when one is due, and arms SessionTimer
// for the next.
func (n *Node) session(ctx *core.Context, out *Output) {
	if n.sess == nil {
		return
	}
	var at core.Tick
	a := core.Action{Kind: core.ActNetSend, Peer: n.Ctl(), Reply: true}
	if _, ok := n.sess.Leaving(); ok {
		if n.sess.Goodbye(lease.Now(ctx), n.grants.Issuer(), &n.beat) && meta.EncodeSessionBeat(ctx.Pool, n.cfg.Group, &n.beat, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
		at, _ = n.sess.Leaving()
	} else if req, ok := n.sess.Starting(); ok {
		if (ctx.Now >= n.startAt || req != n.sent) && meta.EncodeSessionStart(ctx.Pool, n.cfg.Group, req, &a.Msg) == nil {
			n.startAt, n.sent = ctx.Now+Interval, req
			out.Actions = append(out.Actions, a)
		}
		at = n.startAt
	} else {
		t := lease.Now(ctx)
		if beat := n.sess.Beat(n.Ctl(), t, &n.beat) || n.grants.Due() && n.sess.BeatEarly(n.Ctl(), t, &n.beat); beat {
			n.grants.Beat(&n.beat)
			if meta.EncodeSessionBeat(ctx.Pool, n.cfg.Group, &n.beat, &a.Msg) == nil {
				out.Actions = append(out.Actions, a)
			}
		}
		at = n.sess.Next(n.Ctl(), t)
		early, ok := n.sess.EarlyAt(t)
		n.earlyArmed = ok && n.grants.Due()
		if n.earlyArmed {
			at = min(at, early)
		}
	}
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: SessionTimer, At: max(at, ctx.Now+1)})
}

// Held records that the store on device holds session version v, as its replica's SetSessions
// left it.
func (n *Node) Held(device, v uint64) {
	if r := n.replica(device); r != nil {
		r.held = max(r.held, v)
	}
}

// Unacked records the deleting volumes whose round the store on device does not acknowledge.
func (n *Node) Unacked(device uint64, ds []chunkstore.DeletingVolume) {
	if r := n.replica(device); r != nil {
		r.unacked = append(r.unacked[:0], ds...)
	}
}

// Swept records the deleting volumes the disk on device swept, each with the round its pass started in.
func (n *Node) Swept(device uint64, vs []meta.SweptVolume) {
	if r := n.replica(device); r != nil {
		r.swept = append(r.swept[:0], vs...)
	}
}

// Deleting records the deleting volume records of the shards the device's replicas lead.
func (n *Node) Deleting(device uint64, ds []chunkstore.DeletingVolume) {
	if r := n.replica(device); r != nil {
		r.deleting = append(r.deleting[:0], ds...)
	}
}

// HeldEpoch records that the replica on device holds placement epoch e, as its SetTable or
// ApplyDelta left it.
func (n *Node) HeldEpoch(device, e uint64) {
	if r := n.replica(device); r != nil {
		r.epoch = max(r.epoch, e)
	}
}

// Ask takes a replica's FetchSessions, ask, and fetches the table unless a fetch is in flight;
// that one's answer leaves ask unanswered, and the node fetches again.
func (n *Node) Ask(ctx *core.Context, device, ask uint64, out *Output) {
	r := n.replica(device)
	if r == nil || ask <= r.asked {
		return
	}
	r.asked = ask
	if !n.fetching {
		n.fetch(ctx, out)
	}
}

// Format is the highest format level an answer gave: no kind above it is written.
func (n *Node) Format() uint32 { return n.format }

// Err is why the node must stop, once an answer gave a format level above its release, or nil.
func (n *Node) Err() error { return n.err }

// OnEvent takes a session or placement table or a delete from a control-plane voter, dropping one from any
// other peer, the leader the voter it talks to names, or a timer. A membership from another
// voter moves the node to that one. A lost connection to its own voter moves it to the next, as does a heartbeat MoveAfter on
// either clock since that voter last answered with a membership, the node moved to it or the node's clocks resumed. A fetch goes again only on a move
// or FetchTimer, both at most once an Interval, since while the driver backs off each send fails at
// once with another loss.
func (n *Node) OnEvent(ctx *core.Context, ev *core.Event, out *Output) {
	switch ev.Kind {
	case core.EvPeerLost:
		if ev.Peer == n.Ctl() {
			n.move(ctx, core.NodeID{}, false, out)
		}
	case core.EvNetRecv:
		n.recv(ctx, ev, out)
	case core.EvResumed:
		n.served = lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
		if n.sess != nil {
			n.sess.Resumed()
			n.session(ctx, out)
		}
	case core.EvTimer:
		switch {
		case ev.Timer == SessionTimer:
			n.session(ctx, out)
		case ev.Timer == HeartbeatTimer:
			if ctx.Now-n.served.Boot > meta.MoveAfter || ctx.Raw-n.served.Raw > meta.MoveAfter {
				n.move(ctx, core.NodeID{}, false, out)
			}
			n.heartbeat(ctx, out)
			if n.wanted {
				n.FetchTable(ctx, out)
			}
		case ev.Timer == FetchTimer && n.fetching && ctx.Now >= n.fetchAt:
			n.fetching = false
			n.fetch(ctx, out)
		}
	}
}

func (n *Node) recv(ctx *core.Context, ev *core.Event, out *Output) {
	defer free(ctx, &ev.Msg)
	group, kind, token, ok := meta.Peek(&ev.Msg)
	if !ok || !n.IsCtl(ev.Peer) || group != n.cfg.Group {
		return
	}
	var err error
	switch kind {
	case meta.KindLeader:
		if at, known, addr, err := meta.DecodeLeader(ctx.Pool, &ev.Msg); err == nil && ev.Peer == n.Ctl() {
			if addr.IsValid() {
				n.takeVoter(meta.NodeAddr{Node: at.Node, Addr: addr})
			}
			n.move(ctx, at, known, out)
		}
		return
	case meta.KindTable:
		if n.placed, err = meta.DecodeTable(ctx.Pool, &ev.Msg); err == nil {
			out.Table = &n.placed
			n.tableArrived(n.placed.Epoch)
		}
		return
	case meta.KindDelta:
		if n.delta, err = meta.DecodeDelta(ctx.Pool, &ev.Msg); err == nil {
			out.Delta = &n.delta
			n.tableArrived(n.delta.Epoch)
		}
		return
	case meta.KindDelete:
		if n.dels, err = meta.DecodeDelete(ctx.Pool, &ev.Msg, n.dels); err == nil {
			for _, d := range n.dels {
				if slices.ContainsFunc(n.metas, func(h heldMeta) bool {
					return h.rep.Group == d.Group && h.rep.ID == d.ID && (h.rep.Removed || len(h.rep.Voters) == 0 || n.mapV != 0 && !slices.Contains(n.mapped, d.Group))
				}) {
					out.Deletes = append(out.Deletes, d)
				}
			}
		}
		return
	case meta.KindStarted:
		if id, err := meta.DecodeStarted(ctx.Pool, &ev.Msg); err == nil && n.sess != nil && n.sess.Started(token, id) {
			n.session(ctx, out)
		}
		return
	case meta.KindRenewed:
		if run, err := meta.DecodeRenewed(ctx.Pool, &ev.Msg, &n.ans); err == nil && n.sess != nil {
			n.sess.Answer(ev.Peer, run, &n.ans, lease.Now(ctx))
			n.grants.Answer(&n.ans)
			n.session(ctx, out)
		}
		return
	case meta.KindDisks:
		if err = meta.DecodeDisks(ctx.Pool, &ev.Msg, &n.disks); err == nil {
			n.format = max(n.format, n.disks.Format)
			if n.format > n.cfg.Release && n.cfg.Release != 0 && !n.plant.keepRunning {
				if n.err == nil {
					n.err = fmt.Errorf("%w: the cluster's format level is %d, this release's %d", meta.ErrOldRelease, n.format, n.cfg.Release)
				}
				return
			}
			n.takeAddrs(&n.disks)
			// Only a leader under its lease answers with one.
			n.move(ctx, ev.Peer, true, out)
			if ev.Peer == n.Ctl() {
				n.served = lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
				n.members, n.memberAt = n.members+1, ctx.Now
			}
			out.Disks, out.Epoch, out.Grants, out.Maint, out.Member, out.Format = n.disks.Disks, n.disks.Epoch, n.disks.Grants, n.disks.Maint, true, n.format
			if n.disks.MapV >= n.mapV {
				n.mapV, out.Plans, n.mapped = n.disks.MapV, n.disks.Plans, n.mapped[:0]
				for _, g := range n.disks.Plans {
					n.mapped = append(n.mapped, g.ID)
				}
			}
			for i := range n.reps {
				r := &n.reps[i]
				r.runs = r.runs || slices.ContainsFunc(n.disks.Disks, func(a meta.DiskAddr) bool { return a.Log == r.log })
			}
		}
		return
	}
	var t chunkstore.SessionTable
	if kind != meta.KindSessions {
		return
	}
	if meta.DecodeSessions(ctx.Pool, &ev.Msg, &t) != nil {
		n.badSessions++
		return
	}
	newer := newerSessions(&t, &n.table)
	if newer {
		n.table = t
	}
	answer := n.fetching && token == n.token()
	for i := range n.reps {
		r := &n.reps[i]
		h := Hand{Device: r.device, Table: t}
		if answer {
			h.Answers, r.answered = r.covered, r.covered
		}
		if newer || h.Answers != 0 {
			out.Hands = append(out.Hands, h)
		}
	}
	if answer {
		n.fetching = false
		n.fetch(ctx, out)
	}
}

// newerSessions reports whether t is newer than o: of a later version, or of the same one with a
// later start or more of its fences acknowledged.
func newerSessions(t, o *chunkstore.SessionTable) bool {
	return t.Version > o.Version || t.Version == o.Version && (t.Next > o.Next || t.Acked > o.Acked)
}

// fetch asks the control plane for the session table if a replica has an ask not yet answered.
func (n *Node) fetch(ctx *core.Context, out *Output) {
	if !slices.ContainsFunc(n.reps, func(r replica) bool { return r.asked > r.answered }) {
		return
	}
	n.fetchSeq++
	a := core.Action{Kind: core.ActNetSend, Peer: n.Ctl()}
	if meta.EncodeSessionFetch(ctx.Pool, n.cfg.Group, n.token(), &a.Msg) != nil {
		return
	}
	for i := range n.reps {
		n.reps[i].covered = n.reps[i].asked
	}
	n.fetching, n.fetchAt = true, ctx.Now+Interval
	out.Actions = append(out.Actions, a, core.Action{Kind: core.ActSetTimer, Timer: FetchTimer, At: n.fetchAt})
}

// token names the fetch in flight, its high bits the start's, so no earlier start's answer can
// stand for it.
func (n *Node) token() uint64 { return n.start | n.fetchSeq&0xffffffff }

// Take hands the node what device's machine output, o, asks of it.
func (n *Node) Take(ctx *core.Context, device uint64, o *DeviceOutput, out *Output) {
	if o.Claimed {
		n.Claimed(device)
	}
	if o.Formatting {
		n.Formatting(device)
	}
	switch {
	case o.Opened != nil:
		n.Opened(*o.Opened)
	case o.Failed:
		n.Failed(device)
	}
	if o.Ask != 0 {
		n.Ask(ctx, device, o.Ask, out)
	}
	if len(o.Evicts) != 0 {
		a := core.Action{Kind: core.ActNetSend, Peer: n.Ctl(), Reply: true}
		if meta.EncodeEvict(ctx.Pool, n.cfg.Group, o.Evicts, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	if o.Fetch {
		n.FetchTable(ctx, out)
	}
	n.Held(device, o.Held)
	if o.Acks {
		n.Unacked(device, o.Unacked)
	}
	if o.Sweeps {
		n.Swept(device, o.Swept)
	}
	n.HeldEpoch(device, o.Epoch)
	if o.Reported {
		n.Replicas(device, o.Metas)
		n.Halts(device, o.Halts)
		n.Deleting(device, o.Deleting)
	}
}

// heartbeat sends the control plane the node's report, and the voter it talks to a fetch of the session table while the
// leader's last answer named a newer acknowledged version than the node holds, and arms the next.
func (n *Node) heartbeat(ctx *core.Context, out *Output) {
	nr := &n.report
	// With no replica running this reports the version only received, safe while a store's fence
	// table starts empty in memory: a replica that starts later parks every client write until the
	// table it asks for arrives.
	n.metaRep = n.metaRep[:0]
	for _, h := range n.metas {
		n.metaRep = append(n.metaRep, h.rep)
	}
	n.haltRep = n.haltRep[:0]
	for _, h := range n.halts {
		n.haltRep = append(n.haltRep, meta.HaltReport{Group: h.halt.Group, ID: h.halt.ID, Index: h.halt.Index, Cause: h.halt.Cause, Age: ctx.Now - min(h.halt.Since, ctx.Now)})
	}
	*nr = meta.NodeReport{Node: n.cfg.Node, Release: n.cfg.Release, Meta: !n.cfg.Client, MetaOnly: n.cfg.MetaOnly, Epoch: n.epoch, Sessions: n.table.Version, Opened: n.opened, Failed: n.failed, Formatting: uint32(len(n.formatting)), Pending: n.pending,
		Halts: n.haltRep, Replicas: n.metaRep, Deleting: nr.Deleting[:0], Unacked: nr.Unacked[:0], Swept: nr.Swept[:0], Addr: n.cfg.Addr}
	for _, r := range n.reps {
		if r.runs {
			nr.Sessions, nr.Epoch = min(nr.Sessions, r.held), min(nr.Epoch, r.epoch)
			nr.Unacked = union(nr.Unacked, r.unacked)
		}
		nr.Deleting = union(nr.Deleting, r.deleting)
		nr.Swept = append(nr.Swept, r.swept...)
	}
	// Every voter hears every storage node, so the next leader knows at once which fell silent with this one. A client asks
	// around only while its own voter does not answer.
	to := n.cfg.Ctls
	if n.cfg.Client && ctx.Now-n.served.Boot < 2*Interval {
		to = to[n.ctl : n.ctl+1]
	}
	for _, at := range to {
		a := core.Action{Kind: core.ActNetSend, Peer: at, Reply: true}
		if meta.EncodeNodeReport(ctx.Pool, n.cfg.Group, nr, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	// The push that acknowledges a version's fences goes once, and the report names the version
	// only, so a lost one would hold a lock waiting on a fenced holder's key until the next version.
	// The push goes before the answer, so a node fetches only once one is lost. Token 0 answers no
	// replica's fetch.
	f := core.Action{Kind: core.ActNetSend, Peer: n.Ctl()}
	if n.table.Acked < n.disks.Acked && meta.EncodeSessionFetch(ctx.Pool, n.cfg.Group, 0, &f.Msg) == nil {
		out.Actions = append(out.Actions, f)
	}
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: HeartbeatTimer, At: ctx.Now + Interval})
}

func union(dst, ds []chunkstore.DeletingVolume) []chunkstore.DeletingVolume {
	for _, d := range ds {
		if !slices.Contains(dst, d) {
			dst = append(dst, d)
		}
	}
	return dst
}

func (n *Node) replica(device uint64) *replica {
	if i := slices.IndexFunc(n.reps, func(r replica) bool { return r.device == device }); i >= 0 {
		return &n.reps[i]
	}
	return nil
}

func free(ctx *core.Context, m *core.Msg) {
	if m.Buf != core.NoBuf {
		ctx.Pool.Free(m.Buf)
	}
}
