package fsclient

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lease/leasetest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	nodepkg "github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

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
		if m.r.plant.noMark {
			m.s.State().PlantNoMark()
		}
		m.traced()
		m.out.Reset()
		m.s.Start(ctx, &m.out)
		return m.finish(ctx, acts)
	})
}

// traced has the replica record its steps, if the run keeps those of its purges, and the run note
// what each Txn left (heldStored).
func (m *metaRep) traced() {
	keep := func(trace.Record) {}
	if f := m.r.conform; f != nil && f.purges {
		keep = f.on(uint32(m.i))
		m.sv.SetTrace(keep)
	}
	m.s.SetTrace(func(r trace.Record) {
		m.r.note(&r)
		keep(r)
	})
}

// traced has the replicas already booted record theirs.
func (r *fsRun) traced() {
	for _, m := range r.reps {
		if m.s != nil {
			m.traced()
		}
	}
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
		r.tape.Record(0, 0, k, "daemon %d's Read answered %v", k, err)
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
			m.r.conform.table(&t)
			m.sv.SetSessions(&t, ask)
		}
	}
	acts = m.sv.Free(ctx, m.s, &m.out, acts)
	if m.r.purges() {
		if !m.r.truncating {
			m.r.notePurges(m.s)
		}
		acts, m.punches = m.sv.Purge(ctx, m.s, &m.out, acts, m.punches[:0])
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
	// blocks is its disk's size. A small disk has fl for its filler, fullAt when it was last at its
	// write_limit, on the device's clock, and adds the session of each write that came in to add data.
	blocks uint64
	fl     diskFill
	fullAt core.Tick
	adds   map[sentID]uint64
	// jobs are its store's jobs not yet installed.
	jobs []dueJob
}

func (dv *devRep) boot(n *sim.Node) {
	dv.opened, dv.table = false, 0
	rng := n.Fork()
	dv.loop = n.Start(sim.MachineFunc(dv.onEvent), n.Disk(0))
	n.Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		cfg := storetest.Config()
		cfg.Log.NoReserve = false
		dv.out.Reset()
		dv.d = nodepkg.NewDevice(ctx, nodepkg.DeviceConfig{Device: uint64(dv.i) + 1, Blocks: dv.blocks, Class: "ssd", Loop: 0, Store: cfg,
			Seed: rng.Uint64(), Group: 1, Ctl: core.NodeID{Node: devAt(dv.i).Node, Loop: 1}}, &dv.out)
		return dv.finish(ctx, acts)
	})
}

func (dv *devRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if a, ok := dv.r.refuse(ctx, ev); ok {
		return append(acts, a)
	}
	if a, ok := dv.r.belowMinLive(ctx, ev); ok {
		return append(acts, a)
	}
	dv.sum(ctx)
	dv.out.Reset()
	if id, planted := dv.noteWrite(ctx, ev); planted {
		dv.refuseNow(ctx, ev, id)
	} else {
		dv.d.OnEvent(ctx, ev, &dv.out)
	}
	return dv.finish(ctx, acts)
}

// finish answers the device's ask for a session table with the table it was handed, as the
// node's fetch does, since a store that holds none takes no push.
func (dv *devRep) finish(ctx *core.Context, acts []core.Action) []core.Action {
	if ask := dv.out.Ask; ask != 0 && dv.table == dv.r.key() {
		h := dv.r.hand(dv.i, ask)
		dv.d.Hand(ctx, &h, &dv.out)
	}
	if o := dv.out.Opened; o != nil {
		dv.log, dv.reserve, dv.opened = o.Log, o.Reserve, true
	}
	if dv.out.Failed {
		panic(fmt.Sprintf("device %d failed", dv.i))
	}
	dv.sum(ctx)
	dv.take(ctx)
	for i := range dv.out.Actions {
		if dv.small() {
			dv.judge(ctx, &dv.out.Actions[i])
		}
		if !dv.filled(ctx, &dv.out.Actions[i]) {
			acts = append(acts, dv.out.Actions[i])
		}
	}
	return acts
}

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
		ds[i] = meta.DiskAddr{Disk: uint32(i) + 1, Log: dv.log, At: devAt(i), Blocks: dv.blocks, Reserve: dv.reserve}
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
	if !r.anyMove && slices.ContainsFunc(r.ds, func(d *daemon) bool { return d == nil || !d.ready || !d.n.Up() }) {
		return
	}
	for i, m := range r.reps {
		if m.s == nil || !r.s.Node(uint32(i)).Up() || m.s.Raft().Leader() != uint64(i)+1 {
			continue
		}
		answered := slices.ContainsFunc(r.ds, func(d *daemon) bool { return d != nil && d.answered(uint32(i)) })
		if answered || now >= r.moveAt+moveWait && slices.ContainsFunc(r.ds, func(d *daemon) bool { return d != nil && d.holds() }) {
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
