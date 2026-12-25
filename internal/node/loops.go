package node

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// NodeLoop is the half of a storage node's first loop that does no I/O: its Node, started at the
// loop's first call, and Out, what the calls since the last Reset output, of which Out.Clone is
// what each device's loop takes.
type NodeLoop struct {
	Cfg Config
	N   *Node
	Out Output
	sv  meta.Server
}

// Begin empties Out for a new call and starts the node at the loop's first.
func (m *NodeLoop) Begin(ctx *core.Context) {
	m.Out.Reset()
	if m.N == nil {
		m.N = New(m.Cfg)
		m.N.Start(ctx, &m.Out)
	}
}

// Take hands the node what device's loop output, o.
func (m *NodeLoop) Take(ctx *core.Context, device uint64, o *DeviceOutput) {
	m.N.Take(ctx, device, o, &m.Out)
}

// DeviceLoop is the half of a device's loop that does no I/O: its Device, built at the node's
// first membership, whose shard map gives the settings of the MetaStore replicas its disk may
// hold, and Out, what the calls since the last Reset output, of which Out.Clone is what the
// node's loop takes. Until the Device starts the loop keeps the voter the node last moved to and
// the newest placement table and delta, which the Device takes as it starts, answers a Txn or
// Read as a server with no replica of its group does, and drops other messages. While Cfg.Held says that something else
// holds the device it starts at no membership but keeps the newest too, until Claimed. Cfg.Meta's tree
// is the caller's; the loop draws its Raft seed and leases as the Device starts.
type DeviceLoop struct {
	Cfg    DeviceConfig
	D      *Device
	Out    DeviceOutput
	early  Output
	sv     meta.Server
	plants loopPlants
	// began is the loop's first Begin, which the restart wait counts from: the device was claimed
	// before it, so no earlier run grants a lease past it.
	began lease.Time
	// heldAt is when the loop of a device held elsewhere began.
	heldAt core.Tick
}

type loopPlants struct {
	// dropPreStartTable drops the placement table and delta handed before the start, and
	// keepFirstVoter the move.
	dropPreStartTable, keepFirstVoter bool
	// purge are the device's.
	purge purgePlants
}

// Begin empties Out for a new call and notes when the loop's first came. It panics unless the caller opened the device, which
// claims it, and so knows its Blocks, failed to, or found it held.
func (m *DeviceLoop) Begin(ctx *core.Context) {
	if m.Cfg.Blocks == 0 && m.Cfg.Err == nil && m.Cfg.Held == nil {
		panic("node: a device's loop began before its device was claimed")
	}
	m.Out.Reset()
	if m.Cfg.Held == nil {
		m.note(ctx)
	} else if m.heldAt == 0 {
		m.heldAt = ctx.Now
	}
}

// Claimed ends the wait for a device something else held: the caller claimed it, of blocks blocks, or could not open it for
// err. The restart wait counts from ctx, which must be read after the claim, as the last holder may have granted a lease until then.
func (m *DeviceLoop) Claimed(ctx *core.Context, blocks uint64, err error) {
	m.Cfg.Held, m.Cfg.Blocks, m.Cfg.Err, m.Out.Claimed = nil, blocks, err, true
	m.note(ctx)
	if o := m.early; o.Member {
		m.early = Output{}
		m.start(ctx, &o)
	}
}

// Facts copies the device's part of the node's facts into f, which until its Device starts is its identity and what it waits for.
func (m *DeviceLoop) Facts(ctx *core.Context, f *ops.Facts) {
	if m.D != nil {
		m.D.Facts(ctx, f)
		return
	}
	k := ops.Disk{Loop: m.Cfg.Loop, Device: m.Cfg.Device, State: "waiting"}
	switch {
	case m.Cfg.Held != nil:
		k.State, k.Error, k.HeldUs = "held", m.Cfg.Held.Error(), ctx.Now-m.heldAt
	case m.Cfg.Err != nil:
		k.State, k.Error = "failed", m.Cfg.Err.Error()
	}
	f.Disks = append(f.Disks, k)
	f.Loops = ops.AppendLoop(f.Loops, m.Cfg.Loop, ctx.Pool)
}

func (m *DeviceLoop) note(ctx *core.Context) {
	if m.began == (lease.Time{}) {
		m.began = lease.Now(ctx)
	}
}

// OnEvent hands the device ev.
func (m *DeviceLoop) OnEvent(ctx *core.Context, ev *core.Event) {
	switch {
	case m.D != nil:
		m.D.OnEvent(ctx, ev, &m.Out)
	case ev.Kind != core.EvNetRecv:
	default:
		var ok bool
		if m.Out.Actions, ok = notHere(ctx, &m.sv, ev, m.Out.Actions); !ok {
			free(ctx, &ev.Msg)
		}
	}
}

// notHere answers ev, if a Txn, Read or export for a metadata group, as a server with no replica of
// it, and reports whether it was one: its sender has no timeout, so one dropped waits for good.
func notHere(ctx *core.Context, sv *meta.Server, ev *core.Event, acts []core.Action) ([]core.Action, bool) {
	if ev.Kind != core.EvNetRecv || !ev.Msg.Group() {
		return acts, false
	}
	switch _, kind, _, _ := meta.Peek(&ev.Msg); kind {
	case meta.KindTxn:
		return sv.ServeRound(ctx, ev, nil, acts), true
	case meta.KindRead:
		return sv.ServeRead(ctx, ev, nil, acts), true
	case meta.KindExport:
		return sv.ServeExport(ctx, ev, nil, acts), true
	}
	return acts, false
}

// OnLog hands the device an event of its store's log.
func (m *DeviceLoop) OnLog(ctx *core.Context, ev *disklog.Event) { m.D.OnLog(ctx, ev, &m.Out) }

// OnReply hands the device what a MetaStore replica on its loop replied the store.
func (m *DeviceLoop) OnReply(r loop.Reply) { m.D.OnReply(r) }

// Take hands the device what the node's loop output, o, a Clone the loop may keep, and reports
// whether o started it.
func (m *DeviceLoop) Take(ctx *core.Context, o *Output) bool {
	if m.D != nil {
		m.D.Take(ctx, o, &m.Out)
		return false
	}
	if !o.Member || m.Cfg.Held != nil {
		m.keep(o)
		return false
	}
	m.start(ctx, o)
	return true
}

// start builds the Device at the membership o, and hands it what the loop kept.
func (m *DeviceLoop) start(ctx *core.Context, o *Output) {
	m.note(ctx)
	rng := core.NewRand(^m.Cfg.Seed)
	raft := &m.Cfg.Meta.Shard.Raft
	raft.Seed, raft.Holder = rng.Uint64(), lease.NewHolder(lease.DefaultConfig)
	raft.Grantor = lease.NewGrantor(lease.DefaultConfig, rng.Uint64(), m.began)
	m.Cfg.Meta.Shard.CheckBudget = &meta.CheckBudget{}
	m.Cfg.Metas = MetaSettingsOf(m.Cfg.metaOf(o.Plans), m.Cfg.Group, o.Plans, o.Disks)
	m.D = NewDevice(ctx, m.Cfg, &m.Out)
	m.D.ph.plants = m.plants.purge
	m.D.Take(ctx, &m.early, &m.Out)
	m.early = Output{}
	m.D.Take(ctx, o, &m.Out)
}

// keep keeps what o holds for a Device not yet started.
func (m *DeviceLoop) keep(o *Output) {
	e := &m.early
	if o.Moved && !m.plants.keepFirstVoter {
		e.Moved, e.Ctl = true, o.Ctl
	}
	if o.Member {
		plans := o.Plans
		if plans == nil {
			plans = e.Plans
		}
		e.Member, e.Disks, e.Epoch, e.Grants, e.Plans, e.Maint, e.Format = true, o.Disks, o.Epoch, o.Grants, plans, o.Maint, o.Format
	}
	if m.plants.dropPreStartTable {
		return
	}
	if o.Table != nil && (e.Table == nil || o.Table.Epoch > e.Table.Epoch) {
		e.Table = o.Table
	}
	if o.Delta != nil && (e.Delta == nil || o.Delta.Epoch > e.Delta.Epoch) {
		e.Delta = o.Delta
	}
}
