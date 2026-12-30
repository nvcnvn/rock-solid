package node

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// mailTimer wakes a device's loop to run its mail.
const mailTimer core.TimerID = 0x6d61696c

// devMachine is a device's loop as the daemon runs it: a loop.Loop stepped by the scheduler over
// the node's disk, its DeviceLoop the machine, its mail run at its next event, its store's merge
// steps and cleaner jobs run and installed as mail, its store's log served to the loop, and what the device outputs for the node mailed to the node's loop. The
// scheduler's network reaches the loop through its inbox, and the loop's sends leave through the
// scheduler, as its pass's actions.
type devMachine struct {
	sr    *storeRep
	dl    DeviceLoop
	l     *loop.Loop
	k     *looptest.Kernel
	lg    *loop.Log
	disk  *looptest.Disk
	pages looptest.Pages
	mail  []func(ctx *core.Context)
	sends []core.Action
	// handed is the newest placement table's epoch the loop was handed, and ran whether its
	// replica runs.
	handed uint64
	ran    bool
	// tabled is whether its replica held a placement table yet.
	tabled bool
}

// blocksOf is the size of node id's k-th disk.
func (d *runDisk) blocksOf(id uint32, k int) uint64 {
	if i := id - firstStore; int(i) < len(d.blocks) && k < len(d.blocks[i]) && d.blocks[i][k] != 0 {
		return d.blocks[i][k]
	}
	return runBlocks
}

// startDevice starts the loop of the node's k-th device on its k-th disk.
func (sr *storeRep) startDevice(n *sim.Node, k int) *devMachine {
	dm := &devMachine{sr: sr}
	store := storetest.Config()
	store.Log.NoReserve, store.Pages = false, &dm.pages
	if d := sr.r.disk; d.replay != 0 {
		store.Log.MaxReplayBytes, store.Log.CompactionStepBytes = d.replay, d.replay
	}
	if d := sr.r.disk; d.step != 0 {
		store.Log.CompactionStepBytes = d.step
	}
	store.CleanFree = sr.r.disk.cleanFree
	dm.dl = DeviceLoop{Cfg: DeviceConfig{Device: uint64(sr.id)<<8 | uint64(k), Blocks: sr.r.disk.blocksOf(sr.id, k), Class: "ssd", Loop: uint32(k) + 1, Store: store,
		Seed: n.Fork().Uint64(), Group: runGroup, Ctl: sr.ctls[0]}, plants: sr.r.plants}
	dm.dl.Cfg.Meta.Shard.Tree = lsm.Config{MaxPiece: 32 << 10, StepBytes: int(store.Log.CompactionStepBytes), Pages: &dm.pages}
	dm.dl.Cfg.Meta.Shard.Release = sr.r.disk.up.release(sr.id, 0)
	dm.k = looptest.NewKernel(sr.r.s, sr.id)
	var err error
	if dm.disk, err = looptest.NewDisk(dm.k, n.Disk(k), n.Pool()); err != nil {
		sr.r.t.Fatal(err)
	}
	id := n.Start(sim.MachineFunc(dm.bridge), nil)
	dm.dl.Cfg.Unread = func(peer core.NodeID) bool { return sr.r.s.Unread(id, peer) }
	// The network comes through the inbox here, unlike the driver's sockets: a node that stood still gets all it was sent at once.
	dm.l = loop.New(loop.Config{Node: sr.id, ID: uint16(id.Loop), Pool: n.Pool(), InboxSize: 1 << 13}, dm.k, dm, dm)
	if err := dm.l.AttachDisk(dm.disk); err != nil {
		sr.r.t.Fatal(err)
	}
	dm.lg = dm.l.AttachLog(nil, store.Log, chunkstore.FirstLogIO, chunkstore.EndLogIO, len(devicesOn)+1)
	dm.dl.Cfg.Host, dm.dl.Cfg.Rounds = dm.l, dm.lg
	dm.k.Attach(dm.l)
	n.AddActor(id, &devActor{Actor: looptest.Actor{K: dm.k, L: dm.l, Disk: dm.disk}, dm: dm})
	return dm
}

// bridge posts what the scheduler delivers to the loop's inbox; the loop finds its own resumes.
func (dm *devMachine) bridge(_ *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if ev.Kind != core.EvResumed {
		dm.inbox(ev)
	}
	return acts
}

func (dm *devMachine) inbox(ev *core.Event) {
	if !dm.l.Inbox().Post(ev) && dm.sr.r.loopErr == nil {
		dm.sr.r.loopErr = fmt.Errorf("device %#x's inbox is full", dm.dl.Cfg.Device)
	}
}

// post mails f to the loop.
func (dm *devMachine) post(f func(ctx *core.Context)) {
	dm.mail = append(dm.mail, f)
	dm.inbox(&core.Event{Kind: core.EvTimer, Timer: mailTimer})
}

// devActor makes the loop's passes, handing the scheduler the messages each sends.
type devActor struct {
	looptest.Actor
	dm *devMachine
}

func (a *devActor) Next(_ *core.Context, out []core.Action) []core.Action {
	a.Pass()
	out = append(out, a.dm.sends...)
	a.dm.sends = a.dm.sends[:0]
	return out
}

func (dm *devMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	dm.began()
	dm.dl.Begin(ctx)
	for len(dm.mail) > 0 && (ev.Kind != core.EvResumed || dm.sr.r.mailFirst) {
		f := dm.mail[0]
		dm.mail = dm.mail[1:]
		f(ctx)
	}
	if ev.Kind == core.EvPeerLost {
		dm.sr.r.s.DetachPeer(core.NodeID{Node: dm.sr.id, Loop: dm.dl.Cfg.Loop}, ev.Peer)
		dm.detachSends(ctx, ev.Peer)
	}
	if ev.Kind != core.EvTimer || ev.Timer != mailTimer {
		dm.dl.OnEvent(ctx, ev)
	}
	return dm.done(ctx, acts)
}

// detachSends gives each send to peer this pass has not handed the network yet a buffer of its own, as DetachPeer does those it has.
func (dm *devMachine) detachSends(ctx *core.Context, peer core.NodeID) {
	for i := range dm.sends {
		a := &dm.sends[i]
		if a.Kind != core.ActNetSend || a.Peer != peer || a.Reply || a.Msg.Buf == core.NoBuf {
			continue
		}
		data := ctx.Pool.Bytes(a.Msg.Buf)
		if b, err := ctx.Pool.Alloc(len(data)); err == nil {
			copy(ctx.Pool.Bytes(b), data)
			a.Msg.Buf, a.Reply = b, true
		}
	}
}

func (dm *devMachine) OnLog(ctx *core.Context, _ *loop.Log, ev *disklog.Event, acts []core.Action) []core.Action {
	dm.began()
	dm.dl.Out.Reset()
	dm.dl.OnLog(ctx, ev)
	return dm.done(ctx, acts)
}

// resumed checks the usage table of a store that starts serving on log against its index, before
// a replica settles on it a write replay held, and stops the run at the first mismatch.
func (dm *devMachine) resumed(log *disklog.Log) {
	if r := dm.sr.r; log != nil && r.usageErr == nil {
		if err := dm.dl.D.Store().CheckUsage(); err != nil {
			r.usageErr = fmt.Errorf("at %d device %#x as its store resumed: %w", r.s.Time(), dm.dl.Cfg.Device, err)
		}
	}
}

func (dm *devMachine) OnReply(_ *loop.Log, r loop.Reply) { dm.dl.OnReply(r) }

func (dm *devMachine) began() {
	if b := dm.sr.r.begin; b != nil {
		b(dm)
	}
}

// done serves the loop the store's log and mails the node what the device output for it.
func (dm *devMachine) done(ctx *core.Context, acts []core.Action) []core.Action {
	if d := dm.dl.D; d != nil && d.Replica() != nil && !dm.ran {
		dm.ran = true
		if e := d.Replica().Table().Epoch; e < dm.handed && dm.sr.r.startErr == nil {
			dm.sr.r.startErr = fmt.Errorf("at %d device %#x's replica starts on epoch %d, handed %d", dm.sr.r.s.Time(), dm.dl.Cfg.Device, e, dm.handed)
		}
	}
	dm.tableHeld()
	if dm.dl.D != nil {
		var log *disklog.Log
		if st := dm.dl.D.Store(); st != nil {
			log = st.Log()
		}
		if dm.lg.Log() != log {
			dm.resumed(log)
			dm.lg.Serve(log)
		}
	}
	if dm.sr.r.noMount {
		dm.dl.Out.Evicts = nil
	}
	if o, ok := dm.dl.Out.Clone(); ok {
		dm.sr.toNode(dm.dl.Cfg.Device, o)
	}
	if d := dm.dl.D; d != nil {
		for j, ok := d.Due(ctx); ok; j, ok = d.Due(ctx) {
			dm.post(func(ctx *core.Context) {
				j.Run(ctx.Pool)
				d.Install(ctx, j, &dm.dl.Out)
			})
		}
	}
	return append(acts, dm.dl.Out.Actions...)
}

// tableHeld notes the table the device's replica holds, and stops the run at a start's first one older than an earlier start's.
func (dm *devMachine) tableHeld() {
	d, r := dm.dl.D, dm.sr.r
	if d == nil || d.Replica() == nil || d.Replica().Table().Epoch == 0 {
		return
	}
	e, dev := d.Replica().Table().Epoch, dm.dl.Cfg.Device
	if !dm.tabled && e < r.held[dev] && r.olderErr == nil {
		r.olderErr = fmt.Errorf("at %d device %#x's replica restarts on table %d, an earlier start held %d", r.s.Time(), dev, e, r.held[dev])
	}
	dm.tabled, r.held[dev] = true, max(r.held[dev], e)
}

func (dm *devMachine) Read(loop.ConnID, []byte) {}
func (dm *devMachine) Closed(loop.ConnID)       {}
func (dm *devMachine) Accept(loop.ConnID)       {}
func (dm *devMachine) Flush() bool              { return false }

// Execute keeps a send for the scheduler and runs a disk action on the loop's disk.
func (dm *devMachine) Execute(a *core.Action) {
	if a.Kind == core.ActNetSend {
		if a.Peer == (core.NodeID{}) && dm.sr.r.zeroErr == nil {
			dm.sr.r.zeroErr = fmt.Errorf("node %d's device sent % x to the zero address", dm.sr.id, a.Msg.Body[:2])
		}
		if dm.sr.r.sent != nil {
			dm.sr.r.sent(dm, a)
		}
		if dm.sr.r.hold != nil && dm.sr.r.hold(dm, a) {
			return
		}
		dm.sends = append(dm.sends, *a)
		return
	}
	dm.disk.Execute(a)
}

// runDisk is how a run sets up its disks: the replicas of the pools it places, 0 for 2, their
// write_limit, 0 for the default, each storage log's replay window and merge step, 0 for disklog's, the
// consistency_interval of the voters' replicas, 0 for the default, and the most the network delays a message
// beyond its least delay.
// slowNet has one message in in take up to by longer than the jitter.
type slowNet struct {
	in uint64
	by core.Tick
}

type runDisk struct {
	jitter     core.Tick
	slow       slowNet
	replicas   int
	writeLimit uint8
	replay     uint64
	// step is the most output a merge installs at once, 0 for replay, and cleanFree the store's CleanFree.
	step      uint64
	cleanFree int
	// blocks is the size of each storage disk, by node and device, 0 for runBlocks.
	blocks     [3][2]uint64
	checkEvery core.Tick
	// unmounted has no storage node start a client session.
	unmounted bool
	// up is the run's rolling upgrade, nil for none.
	up *upgradeRun
	// writeRoom is the bytes clients' writes may hold of a storage node's pool, members' copies a chunk more, as a daemon limits them; 0 for no limit.
	writeRoom int
}
