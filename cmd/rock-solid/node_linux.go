package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"golang.org/x/sys/unix"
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
	// jobs are the merge steps and cleaner jobs running off the device loops.
	jobs sync.WaitGroup
	// stopping is set by the first Stop.
	stopping atomic.Bool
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
	td    *tcp.Driver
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
	go func() {
		for ; ; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile("/tmp/rs-behind"); err == nil && len(b) > 0 {
				fsclient.Behind = int(b[0] - '0')
			}
		}
	}()
	p.nm = &nodeMachine{p: p, nl: node.Process{NodeLoop: node.NodeLoop{Cfg: cfg.machine()}, Holder: cfg.Holder != "", WriteBack: mountWriteBack}}
	if err := p.add(nil, ""); err != nil {
		return nil, err
	}
	for i, path := range cfg.Devices {
		dm := &deviceMachine{p: p, dl: node.DeviceLoop{Cfg: node.DeviceConfig{Device: deviceID(path), Class: cfg.Class, Loop: uint32(i + 1), Store: storeConfig(),
			Seed: rand.Uint64(), Group: cfg.Group, Ctl: p.nm.nl.Cfg.Ctls[0]}}}
		if err := p.add(dm, path); err != nil {
			return nil, err
		}
		d := meta.PendingDrive{Device: deviceID(path)}
		if dm.claim != nil {
			d.Held = heldDrive(path, heldUnsaid)
		}
		p.nm.nl.Cfg.Devices = append(p.nm.nl.Cfg.Devices, d)
	}
	if err := p.limit.check(int64(len(cfg.Devices)) * pageRegion); err != nil {
		return nil, err
	}
	p.facts = facts{node: cfg.Node, flags: cfg.Flags, hosts: append(hostsOf(cfg.Ctls, true), hostsOf(cfg.Peers, false)...),
		paths: append([]string{""}, cfg.Devices...), fill: p.fill, pg: p.pgFacts, recorder: cfg.Recorder, session: p.session}
	if cfg.Mount != 0 {
		p.facts.mounts = []ops.Mount{{Volume: cfg.Mount, Path: cfg.MountPath}}
	}
	for _, nl := range p.loops {
		p.facts.mails, p.facts.rings = append(p.facts.mails, &nl.mail), append(p.facts.rings, nl.rec)
	}
	if err := p.facts.listen(cfg.Admin); err != nil {
		return nil, err
	}
	p.facts.smart.start(cfg.Devices, cfg.Recorder.Dir)
	return p, nil
}

// hostsOf is the hosts vs name, as voters if ctl.
// storeConfig is a disk's store settings, before its log's are scaled to the disk.
func storeConfig() chunkstore.Config {
	return chunkstore.Config{Log: disklog.DefaultConfig(), MergeCache: chunkstore.DefaultMergeCache, HeaderCache: chunkstore.DefaultHeaderCache, ScrubPeriod: chunkstore.DefaultScrubPeriod}
}

func hostsOf(vs []voter, ctl bool) []ops.Host {
	var hs []ops.Host
	for _, v := range vs {
		hs = append(hs, ops.Host{Node: v.Node, Addr: v.Addr.String(), Ctl: ctl})
	}
	return hs
}

// fill copies loop i's part of the node's facts into f, on loop i: the node machine's on loop 0,
// a device's on its own, which until its first membership starts it holds only its identity.
func (p *storageNode) session(ctx *core.Context) uint64 {
	id, left := p.nm.nl.N.Session(ctx)
	if left > 0 {
		return id<<1 | 1
	}
	return id << 1
}

func (p *storageNode) fill(i int, ctx *core.Context, f *ops.Facts) {
	links(p.loops[i].td, f)
	defer poolWait(p.loops[i].l, p.loops[i].td, uint32(i), ctx.Now, f)
	if i == 0 {
		p.nm.nl.N.Facts(ctx, f)
		if p.nm.mnt != nil {
			f.Mounts = append(f.Mounts, p.nm.mnt.fact(ctx))
		}
		return
	}
	p.loops[i].dm.dl.Facts(ctx, f)
}

// pgFacts copies loop i's part of a PG's facts into pf, on loop i, and reports whether its table holds the PG.
func (p *storageNode) pgFacts(i int, ctx *core.Context, pf *ops.PGFacts) bool {
	dm := p.loops[i].dm
	return dm != nil && dm.dl.D != nil && dm.dl.D.PGFacts(ctx, pf)
}

// network is loop id's network driver's settings. On a device's loop, the one that takes in chunk writes, those leave some of its pool free.
func (p *storageNode) network(id uint32, pool *loop.Pool, device bool) tcp.Config {
	c := tcp.Config{Self: core.NodeID{Node: p.cfg.Node, Loop: id}, Seed: rand.Uint64(), Dial: p.dial}
	if device {
		pool.KeepFree(chunkstore.PoolKeeps(pool.Size()))
		c.Use = chunkstore.MsgUse
	}
	return c
}

// add starts the next loop: the node's for a nil dm, else dm's on the device at path, each with
// its kernel, its TCP driver and listener, and a device's with its ring.
func (p *storageNode) add(dm *deviceMachine, path string) error {
	nl := &nodeLoop{dm: dm}
	p.loops = append(p.loops, nl)
	id := uint32(len(p.loops) - 1)
	var err error
	size, reserve, cleaning := poolBytes, 0, 0
	switch {
	case dm != nil:
		reserve, cleaning = chunkstore.RecoveryReserve(dm.dl.Cfg.Store), chunkstore.CleaningReserve(dm.dl.Cfg.Store)
	case p.cfg.Mount != 0:
		size += 2 * mountWriteBack
		if p.cfg.Holder != "" && keepWrites {
			size -= mountWriteBack // Its buffers lie in the kept area.
			p.limit.add(fuse.KeptSize(mountWriteBack))
		}
	}
	if nl.pool, err = loop.NewPool(size+reserve+cleaning, 0); err != nil {
		return err
	}
	nl.pool.ReserveCleaning(reserve, cleaning)
	p.limit.add(nl.pool.Mapped())
	if nl.rec, err = newRings(p.cfg.Recorder.Records, p.limit); err != nil {
		return err
	}
	if nl.k, err = loop.NewEpoll(loop.VMClockPath); err != nil {
		return err
	}
	td := tcp.New(p.network(id, nl.pool, dm != nil))
	var m loop.Machine = p.nm
	var d loop.Driver = td
	if dm == nil && p.cfg.Mount != 0 {
		p.nm.mnt = newMount(p.cfg, td, &p.nm.nl)
		p.nm.mnt.stop, p.nm.nl.Mount = p.stopLoops, p.nm.mnt
		d = p.nm.mnt.drv
	}
	if dm != nil {
		m = dm
		nl.pages = loop.NewSlab(pageRegion)
		nl.pages.OnMap = p.limit.add
		dm.dl.Cfg.Store.Pages, dm.dl.Cfg.Unread = nl.pages, td.Unread
		dm.dl.Cfg.Meta.Shard.Tree, dm.dl.Cfg.Meta.Shard.Release = metaTree(dm.dl.Cfg.Store), release
		if nl.ring, err = uring.New(nl.pool, ringEntries); err != nil {
			return err
		}
		drv := &loopDriver{Driver: td}
		var err error
		switch drv.disk, err = nl.ring.Open(path, false); {
		case errors.Is(err, unix.EBUSY):
			log.Printf("device %s: %v; waiting for what holds it to let go", path, err)
			dm.dl.Cfg.Held, dm.claim, d = err, &claim{path: path, drv: drv}, drv
		case err != nil:
			log.Printf("device %s: %v", path, err)
			dm.dl.Cfg.Err = err
			nl.ring.Close()
			nl.ring = nil
		default:
			dm.dl.Cfg.Blocks, d = drv.disk.Blocks(), drv
		}
	}
	pool := nl.pool
	msgType := func(m *core.Msg) uint64 { return chunkstore.MsgType(pool, m) }
	nl.l = loop.New(loop.Config{Node: p.cfg.Node, ID: uint16(id), Pool: pool, Trace: nl.rec.ring, Kept: nl.rec.kept, MsgType: msgType}, nl.k, m, d)
	td.L, nl.mail.in, nl.td = nl.l, nl.l.Inbox(), td
	if dm == nil && p.nm.mnt != nil {
		p.nm.mnt.drv.l, p.nm.mnt.mail = nl.l, &nl.mail
	}
	if nl.ring != nil {
		if dm.claim == nil {
			if err := nl.l.AttachDisk(nl.ring); err != nil {
				return err
			}
		}
		dm.lg = nl.l.AttachLog(nil, dm.dl.Cfg.Store.Log, chunkstore.FirstLogIO, chunkstore.EndLogIO, len(p.cfg.Devices)+1)
		dm.dl.Cfg.Host, dm.dl.Cfg.Rounds = nl.l, dm.lg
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
	looking, lookNoMore := context.WithCancel(context.Background())
	defer lookNoMore()
	p.nameHolders(looking)
	var wg sync.WaitGroup
	for _, nl := range p.loops[1:] {
		wg.Go(nl.l.Run)
	}
	p.loops[0].l.Run()
	wg.Wait()
	lookNoMore()
	p.jobs.Wait()
	stop()
	p.close()
	return p.nm.nl.Err
}

// nameHolders looks for what holds the drives the node found held, until ctx ends, and tells the node: beside its loops, as on a host of
// many processes it takes seconds, in which the disks of a node that says nothing are marked down.
func (p *storageNode) nameHolders(ctx context.Context) {
	var devices []uint64
	var paths []string
	for i, d := range p.nm.nl.Cfg.Devices {
		if d.Held != "" {
			devices, paths = append(devices, d.Device), append(paths, p.cfg.Devices[i])
		}
	}
	if len(paths) == 0 {
		return
	}
	p.jobs.Go(func() {
		by := driveHolders(ctx, paths)
		if ctx.Err() != nil {
			return
		}
		p.loops[0].mail.post(func(*core.Context) {
			for i, device := range devices {
				if p.nm.nl.N.HeldBy(device, heldDrive(paths[i], by[i])) {
					log.Printf("device %s, %s", printable(paths[i]), by[i])
				}
			}
		})
	})
}

// Stop ends Run, once a mount committed what its open files are owed (node.Process.Quit); a second
// call ends it at once.
func (p *storageNode) Stop() {
	if p.nm.mnt != nil && !p.stopping.Swap(true) {
		p.loops[0].mail.post(p.nm.nl.Quit)
		return
	}
	p.stopLoops()
}

func (p *storageNode) stopLoops() {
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
	nl  node.Process
	mnt *mount
}

func (m *nodeMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if m.nl.Taking() {
		m.mnt.adopt(ctx, &m.nl)
	}
	m.nl.Begin(ctx)
	m.p.loops[0].mail.run(ctx, ev)
	e := ev
	if wake(ev) {
		e = nil
	}
	acts = m.nl.OnEvent(ctx, e, acts)
	if m.mnt != nil {
		acts = m.mnt.drops(ctx, acts)
		m.mnt.do(ctx, &m.nl)
	} else if m.nl.Err != nil {
		m.p.Stop()
	}
	for _, nl := range m.p.loops[1:] {
		if o, ok := m.nl.Out.Clone(); ok {
			dm := nl.dm
			nl.mail.post(func(ctx *core.Context) { dm.take(ctx, &o) })
		}
	}
	return append(acts, m.nl.Out.Actions...)
}

// pathOf is the path the command line gave device under.
func (p *storageNode) pathOf(device uint64) string {
	for i, nl := range p.loops[1:] {
		if nl.dm.dl.Cfg.Device == device {
			return p.cfg.Devices[i]
		}
	}
	return "path unknown"
}

// take hands the node what device's machine output.
func (m *nodeMachine) take(ctx *core.Context, device uint64, o *node.DeviceOutput) {
	switch {
	case o.Opened != nil:
		log.Printf("device %#x opened log %d", device, disklog.LogDigest(o.Opened.Log))
		if o.Headerless != 0 {
			log.Printf("device %#x dropped the end of its log from record %d on as writes a power cut stopped, but the header before them is gone: if the drive damaged it, acknowledged writes are lost on this disk", device, o.Headerless)
		}
		for _, l := range o.Overwritten {
			log.Printf("device %#x gave up log record %d for good: 4 KiB block %d of the device, which may have held it or a newer one, did not read right. A later start does not bring the record back, short of damage in a second place of the log (issue #491). If another disk holds what the record held, the placement groups take it from there. If none does, that write is lost: see rock-solid explain disk", device, l.LSN, l.LBA)
		}
		for _, lsn := range o.Outranked {
			log.Printf("device %#x lost log record %d: it reads well now, but an earlier start read other bytes there and went on without it. If another disk holds what the record held, the placement groups take it from there. If none does, that write is lost: see rock-solid explain disk", device, lsn)
		}
	case o.Failed:
		log.Printf("device %#x, %s, failed: %v", device, m.p.pathOf(device), o.Why)
	case o.Rereading != 0:
		log.Printf("device %#x is still starting: 4 KiB block %d of the device, in its log, did not read right, so it reads it again before it gives up what the block held; with many such blocks a start can take minutes", device, o.Rereading)
	}
	if o.Epoch != 0 {
		log.Printf("device %#x holds placement epoch %d", device, o.Epoch)
	}
	m.nl.Take(ctx, device, o)
}

// deviceMachine runs one device's node.DeviceLoop on its loop and mails the node's loop what it
// outputs for the node. Its loop owns the store's log, served to the loop whenever the store opens,
// formats or rebuilds one.
type deviceMachine struct {
	p  *storageNode
	dl node.DeviceLoop
	lg *loop.Log
	// closed are the device's closed replicas, each logged as it closed.
	closed []disklog.Replica
	// claim is the loop's wait for a drive something else holds, nil once it is over.
	claim *claim
}

// claimEvery is how often a device's loop tries to open a drive something else holds.
const claimEvery core.Tick = 100_000

// claim is a device's loop's wait for the drive at path, which it opens for drv once what holds it lets go: another daemon, a
// mount, or the kernel, which keeps a killed daemon's drives until their I/O in flight ends, with no process left to wait on.
// answered is set once the drive opened, or did not for err, another reason.
type claim struct {
	path     string
	drv      *loopDriver
	answered bool
	err      error
}

// tryClaim tries to open the drive the loop waits for, again after claimEvery while it is held. Once it is not, the device
// learns of it in a later pass, whose clocks were read after the drive was claimed.
func (m *deviceMachine) tryClaim(ctx *core.Context, acts []core.Action) []core.Action {
	c, nl := m.claim, m.p.loops[m.dl.Cfg.Loop]
	if !c.answered {
		at := ctx.Now + 1
		if c.drv.disk, c.err = nl.ring.Open(c.path, false); errors.Is(c.err, unix.EBUSY) {
			at = ctx.Now + claimEvery
		} else {
			c.answered = true
		}
		return append(acts, core.Action{Kind: core.ActSetTimer, Timer: claimTimer, At: at})
	}
	m.claim = nil
	if c.err == nil {
		c.err = nl.l.AttachDisk(nl.ring)
	}
	if c.err != nil {
		log.Printf("device %s: %v", c.path, c.err)
		nl.ring.Close()
		nl.ring = nil
		m.dl.Claimed(ctx, 0, c.err)
		return acts
	}
	log.Printf("device %s: no longer held, claimed", c.path)
	m.dl.Claimed(ctx, c.drv.disk.Blocks(), nil)
	return acts
}

func (m *deviceMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.dl.Begin(ctx)
	m.p.loops[m.dl.Cfg.Loop].mail.run(ctx, ev)
	if m.claim != nil && ev.Kind == core.EvTimer && (ev.Timer == bootTimer || ev.Timer == claimTimer) {
		acts = m.tryClaim(ctx, acts)
	} else if !wake(ev) {
		m.dl.OnEvent(ctx, ev)
	}
	return m.done(ctx, acts)
}

// take hands the device what the node's machine output.
func (m *deviceMachine) take(ctx *core.Context, o *node.Output) {
	if m.dl.D != nil {
		for _, r := range o.Deletes {
			if a := m.dl.D.Meta(r.Group); a != nil && a.ReplicaID() == r.ID {
				log.Printf("device %#x deletes MetaStore replica %d of group %d", m.dl.Cfg.Device, r.ID, r.Group)
			}
		}
	}
	m.dl.Take(ctx, o)
}

func (m *deviceMachine) OnLog(ctx *core.Context, _ *loop.Log, ev *disklog.Event, acts []core.Action) []core.Action {
	m.dl.Out.Reset()
	m.dl.OnLog(ctx, ev)
	return m.done(ctx, acts)
}

// OnReply hands the device what a MetaStore replica on its loop replied the store.
func (m *deviceMachine) OnReply(_ *loop.Log, r loop.Reply) { m.dl.OnReply(r) }

// done serves the loop the store's log and hands on what the device output.
func (m *deviceMachine) done(ctx *core.Context, acts []core.Action) []core.Action {
	if m.lg != nil && m.dl.D != nil {
		var log *disklog.Log
		if st := m.dl.D.Store(); st != nil {
			log = st.Log()
		}
		if m.lg.Log() != log {
			m.lg.Serve(log)
		}
	}
	l := m.p.loops[m.dl.Cfg.Loop].l
	for _, r := range m.dl.Out.Trace {
		l.Note(r)
	}
	if o, ok := m.dl.Out.Clone(); ok {
		m.p.loops[0].mail.post(func(ctx *core.Context) { m.p.nm.take(ctx, m.dl.Cfg.Device, &o) })
	}
	if d := m.dl.D; d != nil {
		if now := d.Unmapped(); !slices.Equal(m.closed, now) {
			for _, r := range now {
				if !slices.Contains(m.closed, r) {
					log.Printf("device %#x keeps MetaStore replica %d of group %d closed: the shard map names no such group", m.dl.Cfg.Device, r.ID, r.Group)
				}
			}
			m.closed = append(m.closed[:0], now...)
		}
		nl := m.p.loops[m.dl.Cfg.Loop]
		for j, ok := d.Due(ctx); ok; j, ok = d.Due(ctx) {
			m.p.jobs.Go(func() {
				j.Run(nl.pool)
				nl.mail.post(func(ctx *core.Context) { d.Install(ctx, j, &m.dl.Out) })
			})
		}
	}
	return append(acts, m.dl.Out.Actions...)
}
