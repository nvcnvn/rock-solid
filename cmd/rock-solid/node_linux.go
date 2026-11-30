package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/netip"
	"sync"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// storageNode is a storage node's process: loop 0 runs its node.Node, and loop k its k-th device's
// node.Device, each on a TCP driver of its own and the device's on an io_uring ring of its own.
// The machines' outputs for one another go between the loops as mail.
type storageNode struct {
	cfg   nodeConfig
	limit *heapLimit
	addrs map[uint32]netip.AddrPort
	loops []*nodeLoop
	nm    *nodeMachine
	facts facts
}

type nodeLoop struct {
	l     *loop.Loop
	k     *loop.Epoll
	pool  *loop.Pool
	pages *loop.Slab
	ring  *uring.Ring
	dm    *deviceMachine
	mail  mail
	rec   *rings
}

func newNode(cfg nodeConfig) (_ *storageNode, err error) {
	p := &storageNode{cfg: cfg, addrs: map[uint32]netip.AddrPort{cfg.Node: cfg.Listen}, limit: newHeapLimit(cfg.Memory)}
	defer func() {
		if err != nil {
			p.close()
		}
	}()
	for _, v := range append(cfg.Ctls, cfg.Peers...) {
		p.addrs[v.Node] = v.Addr
	}
	p.nm = &nodeMachine{p: p, cfg: cfg.machine()}
	if err := p.add(nil, ""); err != nil {
		return nil, err
	}
	for i, path := range cfg.Devices {
		store := chunkstore.Config{Log: disklog.DefaultConfig(), Pool: core.PoolID(cfg.Pool), MergeCache: chunkstore.DefaultMergeCache}
		dm := &deviceMachine{p: p, cfg: node.DeviceConfig{Device: deviceID(path), Class: cfg.Class, Loop: uint32(i + 1), Store: store,
			Seed: rand.Uint64(), Group: cfg.Group, Ctl: p.nm.cfg.Ctls[0]}}
		if err := p.add(dm, path); err != nil {
			return nil, err
		}
	}
	if err := p.limit.check(int64(len(cfg.Devices)) * pageRegion); err != nil {
		return nil, err
	}
	p.facts = facts{node: cfg.Node, flags: cfg.Flags, hosts: append(hostsOf(cfg.Ctls, true), hostsOf(cfg.Peers, false)...),
		paths: append([]string{""}, cfg.Devices...), fill: p.fill, pg: p.pgFacts, recDir: cfg.Recorder.Dir}
	if cfg.Mount != 0 {
		p.facts.mounts = []ops.Mount{{Volume: cfg.Mount, Path: cfg.MountPath}}
	}
	for _, nl := range p.loops {
		p.facts.mails, p.facts.rings = append(p.facts.mails, &nl.mail), append(p.facts.rings, nl.rec)
	}
	if err := p.facts.listen(cfg.Admin); err != nil {
		return nil, err
	}
	return p, nil
}

// hostsOf is the hosts vs name, as voters if ctl.
func hostsOf(vs []voter, ctl bool) []ops.Host {
	var hs []ops.Host
	for _, v := range vs {
		hs = append(hs, ops.Host{Node: v.Node, Addr: v.Addr.String(), Ctl: ctl})
	}
	return hs
}

// fill copies loop i's part of the node's facts into f, on loop i: the node machine's on loop 0,
// a device's on its own, which until its first membership starts it holds only its identity.
func (p *storageNode) fill(i int, ctx *core.Context, f *ops.Facts) {
	if i == 0 {
		p.nm.n.Facts(ctx, f)
		return
	}
	dm := p.loops[i].dm
	if dm.d != nil {
		dm.d.Facts(ctx, f)
		return
	}
	state := "waiting"
	if dm.cfg.Err != nil {
		state = "failed"
	}
	f.Disks = append(f.Disks, ops.Disk{Loop: uint32(i), Device: dm.cfg.Device, State: state})
}

// pgFacts copies loop i's part of a PG's facts into pf, on loop i, and reports whether its table holds the PG.
func (p *storageNode) pgFacts(i int, pf *ops.PGFacts) bool {
	dm := p.loops[i].dm
	return dm != nil && dm.d != nil && dm.d.PGFacts(pf)
}

// add starts the next loop: the node's for a nil dm, else dm's on the device at path, each with
// its kernel, its TCP driver and listener, and a device's with its ring.
func (p *storageNode) add(dm *deviceMachine, path string) error {
	nl := &nodeLoop{dm: dm}
	p.loops = append(p.loops, nl)
	id := uint32(len(p.loops) - 1)
	var err error
	if nl.pool, err = loop.NewPool(poolBytes, 0); err != nil {
		return err
	}
	p.limit.add(nl.pool.Mapped())
	if nl.rec, err = newRings(p.cfg.Recorder.Records, p.limit); err != nil {
		return err
	}
	if nl.k, err = loop.NewEpoll(loop.VMClockPath); err != nil {
		return err
	}
	td := tcp.New(tcp.Config{Self: core.NodeID{Node: p.cfg.Node, Loop: id}, Seed: rand.Uint64(), Dial: p.dial})
	var m loop.Machine = p.nm
	var d loop.Driver = td
	if dm == nil && p.cfg.Mount != 0 {
		p.nm.mnt = newMount(p.cfg, td)
		p.nm.mnt.stop = p.Stop
		d = p.nm.mnt.drv
	}
	if dm != nil {
		m = dm
		nl.pages = loop.NewSlab(pageRegion)
		nl.pages.OnMap = p.limit.add
		dm.cfg.Store.Pages = nl.pages
		if nl.ring, err = uring.New(nl.pool, ringEntries); err != nil {
			return err
		}
		if disk, err := openDisk(nl.ring, path); err != nil {
			log.Printf("device %s: %v", path, err)
			dm.cfg.Err = err
			nl.ring.Close()
			nl.ring = nil
		} else {
			dm.cfg.Blocks, d = disk.Blocks(), loopDriver{td, disk}
		}
	}
	nl.l = loop.New(loop.Config{Node: p.cfg.Node, ID: uint16(id), Pool: nl.pool, Trace: nl.rec.ring, Kept: nl.rec.kept}, nl.k, m, d)
	td.L, nl.mail.in = nl.l, nl.l.Inbox()
	if dm == nil && p.nm.mnt != nil {
		p.nm.mnt.drv.l = nl.l
	}
	if nl.ring != nil {
		if err := nl.l.AttachDisk(nl.ring); err != nil {
			return err
		}
		dm.lg = nl.l.AttachLog(nil, dm.cfg.Store.Log, chunkstore.FirstLogIO, chunkstore.EndLogIO, len(p.cfg.Devices)+1)
		dm.cfg.Host, dm.cfg.Rounds = nl.l, dm.lg
	}
	lfd, _, err := tcp.ListenTCP(netip.AddrPortFrom(p.cfg.Listen.Addr(), p.cfg.Listen.Port()+uint16(id)))
	if err != nil {
		return err
	}
	if err := td.Listen(lfd); err != nil {
		return err
	}
	if !nl.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: bootTimer}) {
		return errors.New("node: a loop's inbox is full at start")
	}
	return nil
}

// dial reaches loop k of a node at its first loop's port plus k.
func (p *storageNode) dial(peer core.NodeID) (int, error) {
	ap, ok := p.addrs[peer.Node]
	if !ok || int(ap.Port())+int(peer.Loop) > 65535 {
		return -1, fmt.Errorf("no address for %v", peer)
	}
	return tcp.DialTCP(netip.AddrPortFrom(ap.Addr(), ap.Port()+uint16(peer.Loop)))
}

// Run runs every loop until Stop, and returns why a mount that failed to start stopped them.
func (p *storageNode) Run() error {
	p.facts.serve()
	stop := p.facts.startRecorder(p.cfg.Recorder)
	var wg sync.WaitGroup
	for _, nl := range p.loops[1:] {
		wg.Go(nl.l.Run)
	}
	p.loops[0].l.Run()
	wg.Wait()
	close(stop)
	p.close()
	if p.nm.mnt != nil {
		return p.nm.mnt.err
	}
	return nil
}

// Stop ends Run.
func (p *storageNode) Stop() {
	for _, nl := range p.loops {
		nl.l.Stop()
	}
}

func (p *storageNode) close() {
	p.facts.close()
	for _, nl := range p.loops {
		if nl.ring != nil {
			nl.ring.Close()
		}
		if nl.k != nil {
			nl.k.Close()
		}
		if nl.pool != nil {
			_ = nl.pool.Close()
		}
		if nl.pages != nil {
			_ = nl.pages.Close()
		}
		if nl.rec != nil {
			nl.rec.close()
		}
	}
}

// nodeMachine runs the node.Node on loop 0 and mails each device's loop what it outputs for it.
type nodeMachine struct {
	p   *storageNode
	cfg node.Config
	n   *node.Node
	out node.Output
	mnt *mount
}

func (m *nodeMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	if m.n == nil {
		m.n = node.New(m.cfg)
		m.n.Start(ctx, &m.out)
	}
	m.p.loops[0].mail.run(ctx)
	if m.mnt != nil {
		acts = m.mnt.session(ctx, m.n, acts)
	}
	switch {
	case wake(ev):
	case m.mnt != nil && m.mnt.takes(m.cfg.Ctls, ev):
		acts = m.mnt.onEvent(ctx, ev, acts)
	default:
		m.n.OnEvent(ctx, ev, &m.out)
	}
	if m.mnt != nil && ev.Kind == core.EvResumed {
		acts = m.mnt.d.Resumed(ctx, acts)
	}
	if m.mnt != nil {
		acts = m.mnt.take(ctx, m.n, &m.out, acts)
	}
	for _, nl := range m.p.loops[1:] {
		if o, ok := m.out.Clone(); ok {
			dm := nl.dm
			nl.mail.post(func(ctx *core.Context) { dm.take(ctx, &o) })
		}
	}
	return append(acts, m.out.Actions...)
}

// take hands the node what device's machine output.
func (m *nodeMachine) take(ctx *core.Context, device uint64, o *node.DeviceOutput) {
	switch {
	case o.Opened != nil:
		log.Printf("device %#x opened log %#x", device, o.Opened.Log)
	case o.Failed:
		log.Printf("device %#x failed", device)
	}
	if o.Epoch != 0 {
		log.Printf("device %#x holds placement epoch %d", device, o.Epoch)
	}
	m.n.Take(ctx, device, o, &m.out)
}

// deviceMachine runs one device's node.Device on its loop and mails the node's loop what it
// outputs for the node. Its loop owns the store's log, served to the loop whenever the store opens,
// formats or rebuilds one. The device starts once the node hands it a membership, whose shard map
// gives the settings of the MetaStore replicas its disk may hold.
type deviceMachine struct {
	p   *storageNode
	cfg node.DeviceConfig
	d   *node.Device
	lg  *loop.Log
	out node.DeviceOutput
}

func (m *deviceMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	m.p.loops[m.cfg.Loop].mail.run(ctx)
	switch {
	case wake(ev):
	case m.d != nil:
		m.d.OnEvent(ctx, ev, &m.out)
	case ev.Kind == core.EvNetRecv && ev.Msg.Buf != core.NoBuf:
		ctx.Pool.Free(ev.Msg.Buf)
	}
	return m.done(acts)
}

// take hands the device what the node's machine output, starting it on the first membership
// with the voter the node last moved to.
func (m *deviceMachine) take(ctx *core.Context, o *node.Output) {
	if m.d == nil && o.Moved {
		m.cfg.Ctl = o.Ctl
	}
	if m.d == nil {
		if !o.Member {
			return
		}
		m.cfg.Meta = meta.RoundConfig{Shard: meta.Config{
			Raft: raftshard.Config{Seed: rand.Uint64(), Holder: lease.NewHolder(lease.DefaultConfig), Grantor: lease.NewGrantor(lease.DefaultConfig, rand.Uint64(), lease.Now(ctx))},
			Tree: metaTree(m.cfg.Store),
		}}
		m.cfg.Metas = node.MetaSettingsOf(m.cfg.Meta, m.cfg.Group, o.Plans, o.Disks)
		m.d = node.NewDevice(ctx, m.cfg, &m.out)
		for _, r := range m.d.Unmapped() {
			log.Printf("device %#x keeps MetaStore replica %d of group %d closed: the shard map names no such group", m.cfg.Device, r.ID, r.Group)
		}
	}
	for _, r := range o.Deletes {
		if a := m.d.Meta(r.Group); a != nil && a.ReplicaID() == r.ID {
			log.Printf("device %#x deletes MetaStore replica %d of group %d", m.cfg.Device, r.ID, r.Group)
		}
	}
	m.d.Take(ctx, o, &m.out)
}

func (m *deviceMachine) OnLog(ctx *core.Context, _ *loop.Log, ev *disklog.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	m.d.OnLog(ctx, ev, &m.out)
	return m.done(acts)
}

// OnReply hands the device what a MetaStore replica on its loop replied the store.
func (m *deviceMachine) OnReply(_ *loop.Log, r loop.Reply) { m.d.OnReply(r) }

// done serves the loop the store's log and hands on what the device output.
func (m *deviceMachine) done(acts []core.Action) []core.Action {
	if m.lg != nil && m.d != nil {
		var log *disklog.Log
		if st := m.d.Store(); st != nil {
			log = st.Log()
		}
		if m.lg.Log() != log {
			m.lg.Serve(log)
		}
	}
	l := m.p.loops[m.cfg.Loop].l
	for _, r := range m.out.Trace {
		l.Note(r)
	}
	if o, ok := m.out.Clone(); ok {
		m.p.loops[0].mail.post(func(ctx *core.Context) { m.p.nm.take(ctx, m.cfg.Device, &o) })
	}
	return append(acts, m.out.Actions...)
}
