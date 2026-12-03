package fsclient

import (
	"fmt"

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
		return dv.finish(ctx, acts)
	})
}

func (dv *devRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if a, ok := dv.r.refuse(ctx, ev); ok {
		return append(acts, a)
	}
	dv.out.Reset()
	dv.d.OnEvent(ctx, ev, &dv.out)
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
	return append(acts, dv.out.Actions...)
}
