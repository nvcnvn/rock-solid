package node

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
)

// NodeLoop is the half of a storage node's first loop that does no I/O: its Node, started at the
// loop's first call, and Out, what the calls since the last Reset output, of which Out.Clone is
// what each device's loop takes.
type NodeLoop struct {
	Cfg Config
	N   *Node
	Out Output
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
// node's loop takes. Until the Device starts the loop keeps the voter the node last moved to,
// which the Device takes as it starts, and drops messages.
// Cfg.Meta's tree is the caller's; the loop draws its Raft seed and leases at the start.
type DeviceLoop struct {
	Cfg    DeviceConfig
	D      *Device
	Out    DeviceOutput
	early  Output
}

// OnEvent hands the device ev.
func (m *DeviceLoop) OnEvent(ctx *core.Context, ev *core.Event) {
	switch {
	case m.D != nil:
		m.D.OnEvent(ctx, ev, &m.Out)
	case ev.Kind == core.EvNetRecv:
		free(ctx, &ev.Msg)
	}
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
	if !o.Member {
		m.keep(o)
		return false
	}
	rng := core.NewRand(^m.Cfg.Seed)
	raft := &m.Cfg.Meta.Shard.Raft
	raft.Seed, raft.Holder = rng.Uint64(), lease.NewHolder(lease.DefaultConfig)
	raft.Grantor = lease.NewGrantor(lease.DefaultConfig, rng.Uint64(), lease.Now(ctx))
	m.Cfg.Metas = MetaSettingsOf(m.Cfg.Meta, m.Cfg.Group, o.Plans, o.Disks)
	m.D = NewDevice(ctx, m.Cfg, &m.Out)
	m.D.Take(ctx, &m.early, &m.Out)
	m.early = Output{}
	m.D.Take(ctx, o, &m.Out)
	return true
}

// keep keeps what o holds for a Device not yet started.
func (m *DeviceLoop) keep(o *Output) {
	if o.Moved {
		m.early.Moved, m.early.Ctl = true, o.Ctl
	}
}
