package node

import (
	"bytes"
	"cmp"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// devBlocks is a device of 1 GiB, room for the log's reserve.
const devBlocks = 1 << 18

// devRun drives one Device on a simulated disk as its loop would, running disk actions one at a
// time.
type devRun struct {
	t          testing.TB
	disk       *sim.Disk
	ctx        core.Context
	d          *Device
	out        DeviceOutput
	work       []core.Action
	sent       []core.Action
	opened     *meta.OpenedDisk
	headerless uint64
	gaveUp     []disklog.LostAt // of the clone the node's loop takes
	failed     bool
	pages      looptest.Pages
	// peerAt is when the device's PeerTimer is armed for, 0 for none.
	peerAt core.Tick
	// counting has onEvent add the mallocs and bytes the device's calls allocate to allocs and
	// bytes, leaving out the simulated disk's and the harness's.
	counting      bool
	allocs, bytes uint64
	ms            runtime.MemStats

	// blocks is the device's size, devBlocks when 0, and tune changes its store's settings.
	blocks uint64
	tune   func(*chunkstore.Config)
	// jobs are the merge steps and cleaner jobs the device handed out, each run on a goroutine of
	// its own beside the device, as the daemon runs them, unless hold.
	jobs []devJob
	hold bool
}

// onEvent hands the device ev.
func (r *devRun) onEvent(ev *core.Event) {
	r.out.Reset()
	r.counted(func() { r.d.OnEvent(&r.ctx, ev, &r.out) })
}

// counted runs f, adding what it allocates to allocs and bytes while counting.
func (r *devRun) counted(f func()) {
	if !r.counting {
		f()
		return
	}
	runtime.ReadMemStats(&r.ms)
	m, n := r.ms.Mallocs, r.ms.TotalAlloc
	f()
	runtime.ReadMemStats(&r.ms)
	r.allocs, r.bytes = r.allocs+r.ms.Mallocs-m, r.bytes+r.ms.TotalAlloc-n
}

func newDevRun(t testing.TB, disk *sim.Disk) *devRun {
	return &devRun{t: t, disk: disk, ctx: core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(16<<20, 0)}}
}

// start starts the device with its source seeded with seed.
func (r *devRun) start(seed uint64) {
	r.out.Reset()
	cfg := storetest.Config()
	cfg.Log.NoReserve = false
	cfg.Pages = &r.pages
	if r.tune != nil {
		r.tune(&cfg)
	}
	r.d = NewDevice(&r.ctx, DeviceConfig{Device: 7, Blocks: cmp.Or(r.blocks, devBlocks), Class: "ssd", Loop: 3, Store: cfg, Seed: seed, Group: group}, &r.out)
	r.take()
}

// devJob is a job the device handed out, and once its goroutine starts, done, closed when it ends.
type devJob struct {
	Job
	done chan struct{}
}

// pagesBack checks that the device holds no page slab but its store's, which then gives all back.
func (r *devRun) pagesBack() {
	r.t.Helper()
	r.d.closeStore()
	if r.pages.Out != 0 {
		r.t.Fatalf("the device kept %d bytes of page slabs", r.pages.Out)
	}
}

func (r *devRun) take() {
	for _, a := range r.out.Actions {
		switch a.Kind {
		case core.ActSetTimer:
			if a.Timer == chunkstore.PeerTimer {
				r.peerAt = a.At
			}
		case core.ActNetSend:
			r.sent = append(r.sent, a)
		default:
			r.work = append(r.work, a)
		}
	}
	if r.out.Opened != nil {
		o := *r.out.Opened
		r.opened, r.headerless = &o, r.out.Headerless
		c, _ := r.out.Clone()
		r.gaveUp = c.Overwritten
	}
	r.failed = r.failed || r.out.Failed
	r.out.Actions = r.out.Actions[:0]
	for j, ok := r.d.Due(&r.ctx); ok; j, ok = r.d.Due(&r.ctx) {
		r.jobs = append(r.jobs, devJob{Job: j})
	}
}

// step runs the oldest disk action and hands the device its completion, or with none the oldest
// job the device handed out, as its worker would, and installs it; false once neither is left.
func (r *devRun) step() bool {
	for i := range r.jobs {
		if j := &r.jobs[i]; j.done == nil && !r.hold {
			job, pool, done := j.Job, r.ctx.Pool, make(chan struct{})
			j.done = done
			go func() {
				job.Run(pool)
				close(done)
			}()
		}
	}
	if len(r.work) == 0 && len(r.jobs) > 0 && !r.hold {
		j := r.jobs[0]
		r.jobs = r.jobs[1:]
		<-j.done
		r.out.Reset()
		r.d.Install(&r.ctx, j.Job, &r.out)
		r.take()
		return true
	}
	if len(r.work) == 0 {
		return r.nextPass()
	}
	a := r.work[0]
	r.work = r.work[1:]
	ev := r.disk.Execute(r.ctx.Pool, &a)
	r.onEvent(&ev)
	r.take()
	return true
}

// nextPass is the pass peering asked for at once, as it does one step a pass; false if it asked for none.
func (r *devRun) nextPass() bool {
	if r.peerAt == 0 || r.peerAt > r.ctx.Now+1 {
		return false
	}
	r.ctx.Now, r.ctx.Raw, r.peerAt = r.ctx.Now+1, r.ctx.Raw+1, 0
	r.onEvent(&core.Event{Kind: core.EvTimer, Timer: chunkstore.PeerTimer})
	r.take()
	return true
}

func (r *devRun) settle() {
	for r.step() {
	}
}

// Two starts over a device whose format a crash cut short draw different log IDs: the second
// formats it again under a log ID of its own source, or opens the first's log once its format
// landed; the device is reported opened only once its format settles.
func TestTwoStartsOverAFormatCutShortDrawDifferentLogIDs(t *testing.T) {
	_, first := chunkstore.StartDevice(core.NewRand(1), disklog.ErrNotFormatted)
	formattedAgain := 0
	for _, k := range formatSteps(t, false) {
		disk := sim.NewDisk(devBlocks)
		r := newDevRun(t, disk)
		r.start(1)
		for i := 0; i < k && r.step(); i++ {
		}
		if r.opened != nil {
			if r.opened.Log != first || r.opened.Device != 7 || r.opened.Blocks != devBlocks || r.opened.Reserve != devBlocks-r.d.st.Room() || r.opened.Class != "ssd" || r.opened.Loop != 3 || r.opened.Reserve == 0 {
				t.Fatalf("opened %+v, log %#x drawn", r.opened, first)
			}
			r.pagesBack()
			continue
		}
		disk.Crash(func(int, core.LBA) bool { return false })
		again := newDevRun(t, disk)
		again.start(2)
		again.settle()
		again.pagesBack()
		switch {
		case again.opened == nil || again.failed:
			t.Fatalf("%d disk actions: the second start opened %+v, failed %v", k, again.opened, again.failed)
		case again.opened.Log != first:
			formattedAgain++
		}
	}
	if formattedAgain == 0 {
		t.Fatal("no crash left the format to be made again")
	}
}

// A failed device's facts say whether it ever held rock-solid data, so disk failed can tell an
// operator which drive is safe to zero: no for a blank drive its format failed on, yes for one
// whose log, superblock copy or any rock-solid superblock it read, unknown for one not blank with
// no rock-solid superblock.
func TestAFailedDeviceSaysWhetherItHeldData(t *testing.T) {
	held := func(disk *sim.Disk, blocks uint64) ops.Disk {
		r := newDevRun(t, disk)
		r.blocks = blocks
		r.start(1)
		r.settle()
		var f ops.Facts
		r.d.Facts(&r.ctx, &f)
		r.pagesBack()
		return f.Disks[0]
	}
	if k := held(sim.NewDisk(devBlocks), 64); k.State != "failed" || k.HeldData != "no" {
		t.Errorf("a blank drive too small to format: %+v", k)
	}
	disk := sim.NewDisk(devBlocks)
	if k := held(disk, 0); k.State != "open" || k.HeldData != "" {
		t.Fatalf("a blank drive: %+v", k)
	}
	written := sim.NewDisk(devBlocks)
	w := writing(newDevRun(t, written))
	if !w.write(1) {
		t.Fatal("the write was not acknowledged")
	}
	w.pagesBack()
	record := core.LBA(devBlocks) - 1
	for string(written.Read(record, 1)[:4]) != "RSRC" {
		record--
	}
	later := bytes.Clone(written.Read(record, 1))
	later[4]++
	disklogtest.Seal(later)
	written.Put(record, later)
	if k := held(written, 0); k.State != "failed" || !strings.Contains(k.Error, "another release wrote") || k.HeldData != "yes" {
		t.Errorf("a drive with a record a later release wrote: %+v", k)
	}
	disk.Put(0, bytes.Repeat([]byte{0xa5}, core.BlockSize))
	if k := held(disk, 0); k.State != "failed" || !strings.Contains(k.Error, "copy") || k.HeldData != "yes" {
		t.Errorf("a formatted drive whose block 0 is junk: %+v", k)
	}
	g, _ := disklog.GeometryFor(devBlocks * core.BlockSize)
	orig := bytes.Clone(disk.Read(g.SuperblockCopyLBA(), 1))
	newer := bytes.Clone(orig)
	newer[8]++
	clear(newer[12:16])
	core.PutCRC32C(newer[12:], core.CRC32C(newer))
	disk.Put(0, newer)
	disk.Put(g.SuperblockCopyLBA(), newer)
	if k := held(disk, 0); k.State != "failed" || !strings.Contains(k.Error, disklog.ErrBadVersion.Error()) || k.HeldData != "yes" {
		t.Errorf("a drive a newer format version wrote: %+v", k)
	}
	damaged := bytes.Clone(orig)
	damaged[17] ^= 4
	disk.Put(0, damaged)
	disk.Put(g.SuperblockCopyLBA(), damaged)
	if k := held(disk, 0); k.State != "failed" || !strings.Contains(k.Error, disklog.ReasonDamaged) || k.HeldData != "yes" {
		t.Errorf("a drive whose superblocks are both damaged: %+v", k)
	}
	disk.Put(0, bytes.Repeat([]byte{0xa5}, core.BlockSize))
	disk.Put(g.SuperblockCopyLBA(), bytes.Repeat([]byte{0xa5}, core.BlockSize))
	if k := held(disk, 0); k.State != "failed" || k.HeldData != "unknown" {
		t.Errorf("a drive with junk in both superblocks: %+v", k)
	}
	foreign := sim.NewDisk(devBlocks)
	foreign.Put(16, bytes.Repeat([]byte{0xa5}, core.BlockSize))
	if k := held(foreign, 0); k.State != "failed" || !strings.Contains(k.Error, "byte 65536 is not zero") || k.HeldData != "unknown" {
		t.Errorf("a drive with a btrfs superblock: %+v", k)
	}
}

// A device with no valid superblock that is not blank is reported failed, with why in its facts,
// and left as it was.
func TestADeviceWithNoValidSuperblockFailsUntouched(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	g, err := disklog.GeometryFor(devBlocks * core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	junk := bytes.Repeat([]byte{0xa5}, core.BlockSize)
	disk.Put(0, junk)
	disk.Put(g.SuperblockCopyLBA(), junk)
	r := newDevRun(t, disk)
	r.start(1)
	r.settle()
	if !r.failed || r.opened != nil || r.d.Store() != nil {
		t.Fatalf("failed %v, opened %+v", r.failed, r.opened)
	}
	r.pagesBack()
	if !bytes.Equal(disk.Read(0, 1), junk) || !bytes.Equal(disk.Read(g.SuperblockCopyLBA(), 1), junk) {
		t.Fatal("a failed device was written")
	}
	var f ops.Facts
	r.d.Facts(&r.ctx, &f)
	if k := f.Disks[0]; k.State != "failed" || !strings.Contains(k.Error, disklog.ErrUnrecognized.Error()) {
		t.Fatalf("a failed device's facts: %+v", k)
	}
	r.out.Reset()
	r.d.Disks(&r.ctx, []meta.DiskAddr{{Disk: 1, Log: 0}}, 0, nil, &r.out)
	if r.d.Replica() != nil {
		t.Fatal("a failed device runs a replica")
	}
}

// A blank device whose format cannot write is reported failed and keeps none of the format's pages.
func TestADeviceWhoseFormatFailsGivesItsPagesBack(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	r := newDevRun(t, disk)
	r.start(1)
	r.settle()
	if !r.failed || r.opened != nil || r.d.Store() != nil {
		t.Fatalf("failed %v, opened %+v", r.failed, r.opened)
	}
	r.pagesBack()
}

// A device the process could not open, as a drive gone from the bus, is reported failed and the
// node reports it beside the device that opened, so the others still serve.
func TestADeviceThatCannotBeOpenedIsReportedFailed(t *testing.T) {
	r := newDevRun(t, nil)
	r.d = NewDevice(&r.ctx, DeviceConfig{Device: 7, Class: "ssd", Loop: 3, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl, Err: errors.New("no such device")}, &r.out)
	r.take()
	if !r.failed || r.opened != nil || r.d.Store() != nil || len(r.work) != 0 {
		t.Fatalf("failed %v, opened %+v, %d disk actions", r.failed, r.opened, len(r.work))
	}
	n := newRun(t, 1, 10)
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &r.out, &n.out)
	if nr := n.report(); !slices.Equal(nr.Failed, []uint64{7}) || len(nr.Opened) != 1 || nr.Opened[0].Device != 10 {
		t.Fatalf("the node reported opened %+v, failed %v", nr.Opened, nr.Failed)
	}
}

// The replica starts only once the membership names the device's log, as that disk, with the
// session table, placement table and authority handed to the device before it ran, and the loop of
// every disk the membership names: as the primary of a PG with a member on disk 4 it peers with
// disk 4's loop. A message before then is dropped.
func TestTheReplicaStartsAsTheDiskTheMembershipNames(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(devBlocks))
	r.start(1)
	r.settle()
	if r.opened == nil {
		t.Fatal("a blank device never opened")
	}
	r.out.Reset()
	r.d.Hand(&r.ctx, &Hand{Device: 7, Table: chunkstore.SessionTable{Version: 3, Next: 4}}, &r.out)
	pg := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 5}, {Disk: 4}}, Interval: 1}
	r.d.Table(&r.ctx, &chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 2, MinLive: 1, PGs: []chunkstore.PGEntry{pg}}}}, &r.out)
	r.d.Authority(&r.ctx, ctl, &r.out)
	ev := core.Event{Kind: core.EvNetRecv, Peer: ctl}
	if err := meta.EncodeTableFetch(r.ctx.Pool, group, &ev.Msg); err != nil {
		t.Fatal(err)
	}
	r.d.OnEvent(&r.ctx, &ev, &r.out)
	r.d.Disks(&r.ctx, []meta.DiskAddr{{Disk: 4, Log: r.opened.Log + 1}}, 0, nil, &r.out)
	if r.d.Replica() != nil || len(r.out.Actions) != 0 || r.out.Held != 0 {
		t.Fatalf("a replica ran before the membership named its log: %+v", r.out)
	}
	member := core.NodeID{Node: 6, Loop: 2}
	r.d.Disks(&r.ctx, []meta.DiskAddr{{Disk: 4, Log: r.opened.Log + 1, At: member}, {Disk: 5, Log: r.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}}, 0, nil, &r.out)
	if r.out.Held != 0 {
		t.Fatalf("the replica took the push from before it ran, sessions %d", r.out.Held)
	}
	r.answer(chunkstore.SessionTable{Version: 3, Next: 4})
	if r.d.Replica() == nil || r.out.Held != 3 || r.out.Epoch != 2 {
		t.Fatalf("the replica started holding sessions %d, epoch %d", r.out.Held, r.out.Epoch)
	}
	reported, peered := false, false
	for _, a := range r.out.Actions {
		reported = reported || a.Kind == core.ActNetSend && a.Peer == ctl
		peered = peered || a.Kind == core.ActNetSend && a.Peer == member
	}
	if !reported || !peered {
		t.Fatalf("the replica reported to its authority: %v; peered with disk 4's loop: %v", reported, peered)
	}
}

// A device whose log the membership never names, as a lost disk's log reported again is not,
// runs no replica and leaves the node's report: the version the running replica holds is reported.
func TestAnUnnamedDeviceDoesNotPinTheReport(t *testing.T) {
	a := newDevRun(t, sim.NewDisk(devBlocks))
	a.start(1)
	a.settle()
	b := newDevRun(t, sim.NewDisk(devBlocks))
	b.start(2)
	b.settle()
	r := newRun(t, 1)
	r.n.Opened(meta.OpenedDisk{Device: 1, Log: a.opened.Log})
	r.n.Opened(meta.OpenedDisk{Device: 2, Log: b.opened.Log})
	ds := []meta.DiskAddr{{Disk: 1, Log: a.opened.Log}}
	r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{Disks: ds}, m)
	})
	named := slices.Clone(r.out.Disks)
	hs := r.table(0, chunkstore.SessionTable{Version: 5, Next: 9})
	for dev, h := range hs {
		run := a
		if dev == 2 {
			run = b
		}
		run.out.Reset()
		run.d.Table(&run.ctx, &chunkstore.Table{Epoch: 1}, &run.out)
		run.d.Disks(&run.ctx, named, 0, nil, &run.out)
		h.Answers = run.d.asks
		run.d.Hand(&run.ctx, &h, &run.out)
		if run.d.Replica() != nil {
			r.n.Held(dev, run.out.Held)
			r.n.HeldEpoch(dev, run.out.Epoch)
		}
	}
	if b.d.Replica() != nil {
		t.Fatal("an unnamed device runs a replica")
	}
	if nr := r.report(); nr.Sessions != 5 {
		t.Fatalf("the running replica holds 5, the report says %d", nr.Sessions)
	}
}

// A replica restarted over its store asks for a new interval of its PG in its first table, and the
// device sends the ask to its authority, and again to the next one while no table answers it.
func TestARestartedReplicasAskGoesToItsAuthority(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	first := newDevRun(t, disk)
	first.start(1)
	first.settle()
	r := newDevRun(t, disk)
	r.start(2)
	r.settle()
	if r.opened == nil || r.opened.Log != first.opened.Log {
		t.Fatalf("the restart opened %+v", r.opened)
	}
	r.out.Reset()
	r.d.Authority(&r.ctx, ctl, &r.out)
	r.d.Disks(&r.ctx, []meta.DiskAddr{{Disk: 5, Log: r.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}}, 0, nil, &r.out)
	pg := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 5}}, Interval: 2, Activated: 2}
	r.d.Table(&r.ctx, &chunkstore.Table{Epoch: 3, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1, PGs: []chunkstore.PGEntry{pg}}}}, &r.out)
	asked := func(at core.NodeID) {
		t.Helper()
		var asks []chunkstore.PGFields
		for _, a := range r.out.Actions {
			if _, k, _, _ := meta.Peek(&a.Msg); a.Kind == core.ActNetSend && k == meta.KindAsks && a.Peer == at {
				got, err := meta.DecodeAsks(r.ctx.Pool, &a.Msg, nil)
				if err != nil {
					t.Fatal(err)
				}
				asks = append(asks, got...)
			}
		}
		if want := (chunkstore.PGFields{Epoch: 3, PG: core.PGID{Pool: 1}, Interval: 2}); !slices.Contains(asks, want) {
			t.Fatalf("asked %v for %+v, want %+v", at, asks, want)
		}
	}
	asked(ctl)
	next := core.NodeID{Node: ctl.Node + 1, Loop: ctl.Loop}
	r.out.Reset()
	r.d.Authority(&r.ctx, next, &r.out)
	r.ctx.Now += 2 * chunkstore.RetryAfter
	r.ctx.Raw = r.ctx.Now
	r.onEvent(&core.Event{Kind: core.EvTimer, Timer: chunkstore.RetryTimer})
	asked(next)
}

// The node's output reaches a device: the voter moved to, the membership naming its log, the
// session table for this device and not another's, and a placement table; a Raft group's message,
// which is the node loop's, is dropped.
func TestTheNodesOutputFeedsADevice(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(devBlocks))
	r.start(1)
	r.settle()
	pg := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 5}}, Interval: 1}
	o := Output{
		Moved: true, Ctl: ctl, Member: true,
		Disks: []meta.DiskAddr{{Disk: 5, Log: r.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}},
		Table: &chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1, PGs: []chunkstore.PGEntry{pg}}}},
	}
	r.out.Reset()
	r.d.Take(&r.ctx, &o, &r.out)
	r.d.Take(&r.ctx, &Output{Hands: []Hand{{Device: 8, Table: chunkstore.SessionTable{Version: 6, Next: 7}, Answers: r.d.asks},
		{Device: 7, Table: chunkstore.SessionTable{Version: 3, Next: 4}, Answers: r.d.asks}}}, &r.out)
	if r.d.Replica() == nil || r.out.Held != 3 || r.out.Epoch != 2 {
		t.Fatalf("the replica holds sessions %d, epoch %d", r.out.Held, r.out.Epoch)
	}
	if !slices.ContainsFunc(r.out.Actions, func(a core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == ctl }) {
		t.Fatal("the replica reported to no authority")
	}
	r.out.Reset()
	r.d.Take(&r.ctx, &Output{Table: o.Table}, &r.out)
	if r.out.Held != 0 || r.out.Epoch != 0 {
		t.Fatalf("an unchanged replica output sessions %d, epoch %d", r.out.Held, r.out.Epoch)
	}
	live := r.ctx.Pool.(*sim.Pool).Live()
	ev := core.Event{Kind: core.EvNetRecv, Peer: ctl}
	if err := meta.EncodeTable(r.ctx.Pool, group, o.Table, &ev.Msg); err != nil {
		t.Fatal(err)
	}
	r.out.Reset()
	r.d.OnEvent(&r.ctx, &ev, &r.out)
	if len(r.out.Actions) != 0 || r.ctx.Pool.(*sim.Pool).Live() != live {
		t.Fatalf("a group message gave %d actions", len(r.out.Actions))
	}
}

var client = core.NodeID{Node: 3}

// answer hands the device t as the control plane's answer to its newest session table ask, the
// only table a store holding none takes.
func (r *devRun) answer(t chunkstore.SessionTable) {
	r.d.Hand(&r.ctx, &Hand{Device: 7, Table: t, Answers: r.d.asks}, &r.out)
}

// toDevice hands the device the node's last output, cloned as the process mails it between loops,
// and runs the disk actions that follow.
func toDevice(n *run, d *devRun) {
	o, ok := n.out.Clone()
	if !ok {
		return
	}
	d.out.Reset()
	d.d.Take(&d.ctx, &o, &d.out)
	d.take()
	d.settle()
}

// replies are the client's answers among what the device sent.
func (r *devRun) replies() []chunkstore.Response {
	var rps []chunkstore.Response
	for _, a := range r.sent {
		frame, data := chunkstore.Frame(r.ctx.Pool, &a.Msg)
		var rp chunkstore.Response
		if a.Peer == client && chunkstore.DecodeResponse(frame, data, &rp) == nil {
			rps = append(rps, rp)
		}
	}
	return rps
}

// A node and a device wired as the process wires them: the node's output cloned into Device.Take,
// the device's into Node.Take. A write of a session newer than the device's table waits and the
// node fetches the table; a table pushed meanwhile that does not know the session leaves the write
// waiting; the fetch's answer acknowledges it when it knows the session, and refuses it when not.
func TestOnlyTheAnswerToItsFetchSettlesAWaitingWrite(t *testing.T) {
	for _, knows := range []bool{true, false} {
		d := newDevRun(t, sim.NewDisk(devBlocks))
		d.start(1)
		d.settle()
		n := newRun(t, 1)
		n.out.Reset()
		n.n.Take(&n.ctx, 7, &DeviceOutput{Opened: d.opened}, &n.out)
		ds := []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}}
		n.from(ctl, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeDisks(pool, group, &meta.Membership{Disks: ds}, m)
		})
		toDevice(n, d)
		tbl := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
			PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}}, Interval: 1, Activated: 1}}}}}
		n.from(ctl, func(pool core.BufPool, m *core.Msg) error { return meta.EncodeTable(pool, group, &tbl, m) })
		toDevice(n, d)
		// The replica peers, and so activates PG 0, only once its start's lease wait is over.
		d.ctx.Now, d.ctx.Raw = d.ctx.Now+60_000_000, d.ctx.Raw+60_000_000
		d.out.Reset()
		d.d.OnEvent(&d.ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.PeerTimer}, &d.out)
		d.take()
		d.settle()

		u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: 1, PG: chunkstore.PGFields{Epoch: 2, PG: core.PGID{Pool: 1}, Interval: 1},
			Session: 5, Incarnation: 1, Chunk: core.ChunkID{Volume: 1, Inode: 7}, Len: core.BlockSize}
		ev := core.Event{Kind: core.EvNetRecv, Peer: client}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], chunkstore.AppendUpdate(nil, &u)))
		buf, err := d.ctx.Pool.AllocZeroed(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		ev.Msg.Buf = buf
		d.out.Reset()
		d.d.OnEvent(&d.ctx, &ev, &d.out)
		d.take()
		o, _ := d.out.Clone()
		n.out.Reset()
		n.n.Take(&n.ctx, 7, &o, &n.out)
		token := n.fetch()
		d.settle()
		if rps := d.replies(); len(rps) != 0 || token == 0 {
			t.Fatalf("a write of session 5 before any table knew it: answered %+v, fetch %d", rps, token)
		}

		n.table(0, chunkstore.SessionTable{Version: 1, Next: 2, Live: []uint64{1}})
		toDevice(n, d)
		if rps := d.replies(); len(rps) != 0 {
			t.Fatalf("a pushed table answered the waiting write: %+v", rps)
		}

		answer, want := chunkstore.SessionTable{Version: 2, Next: 6, Live: []uint64{1, 5}}, chunkstore.StatusOK
		if !knows {
			answer, want = chunkstore.SessionTable{Version: 2, Next: 3, Live: []uint64{1, 2}}, chunkstore.StatusRefused
		}
		n.table(token, answer)
		toDevice(n, d)
		if rps := d.replies(); len(rps) != 1 || rps[0].ID != u.ID || rps[0].Status != want {
			t.Fatalf("the fetch's answer %+v gave %+v", answer, rps)
		}
	}
}

// A device started with a voter reports to it before any move.
func TestADeviceReportsToTheVoterItStartsWith(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(devBlocks))
	cfg := storetest.Config()
	cfg.Log.NoReserve = false
	r.d = NewDevice(&r.ctx, DeviceConfig{Device: 7, Blocks: devBlocks, Class: "ssd", Loop: 3, Store: cfg, Seed: 1, Group: group, Ctl: ctl}, &r.out)
	r.take()
	r.settle()
	r.out.Reset()
	r.d.Disks(&r.ctx, []meta.DiskAddr{{Disk: 5, Log: r.opened.Log}}, 0, nil, &r.out)
	if !slices.ContainsFunc(r.out.Actions, func(a core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == ctl }) {
		t.Fatal("the replica reported to no authority")
	}
}

// A delta that reaches the device before its replica runs is dropped; the replica, starting on no
// table after the start's fetch got lost, asks the node for the whole table, which nothing else
// would fetch.
func TestAReplicaStartedBehindADroppedDeltaFetchesTheTable(t *testing.T) {
	d := newDevRun(t, sim.NewDisk(devBlocks))
	d.start(1)
	d.settle()
	n := newRun(t, 1)
	n.out.Reset()
	n.n.Start(&n.ctx, &n.out)
	if len(n.sends(meta.KindTableFetch)) != 1 {
		t.Fatal("the start sent no table fetch")
	}
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &DeviceOutput{Opened: d.opened}, &n.out)
	dl := chunkstore.Delta{Epoch: 3}
	n.from(ctl, func(pool core.BufPool, m *core.Msg) error { return meta.EncodeDelta(pool, group, &dl, m) })
	toDevice(n, d)
	ds := []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}}
	n.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{Disks: ds}, m)
	})
	o, _ := n.out.Clone()
	d.out.Reset()
	d.d.Take(&d.ctx, &o, &d.out)
	do, _ := d.out.Clone()
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &do, &n.out)
	if len(n.sends(meta.KindTableFetch)) != 1 {
		t.Fatal("a replica started behind a dropped delta fetched no table")
	}
	n.ctx.Now += Interval
	n.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
	if len(n.sends(meta.KindTableFetch)) != 1 {
		t.Fatal("the heartbeat after a lost fetch sent no table fetch")
	}
}

// A node whose start's table fetch gets lost fetches again on its next heartbeat: the replica,
// holding no table, parks a write and asks for a session table, refuses it once the node's fetch
// answers, and once the retry's placement table lands the same write is acknowledged.
func TestALostTableFetchIsMadeUpBeforeAWriteIsAcknowledged(t *testing.T) {
	d := newDevRun(t, sim.NewDisk(devBlocks))
	d.start(1)
	d.settle()
	n := newRun(t, 1)
	n.out.Reset()
	n.n.Start(&n.ctx, &n.out)
	if len(n.sends(meta.KindTableFetch)) != 1 {
		t.Fatal("the start sent no table fetch")
	}
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &DeviceOutput{Opened: d.opened}, &n.out)
	ds := []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}}
	n.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{Disks: ds}, m)
	})
	toDevice(n, d)

	write := func(id core.RequestID) []chunkstore.Response {
		u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: id, PG: chunkstore.PGFields{Epoch: 2, PG: core.PGID{Pool: 1}, Interval: 1},
			Session: 5, Incarnation: 1, Chunk: core.ChunkID{Volume: 1, Inode: 7}, Len: core.BlockSize}
		ev := core.Event{Kind: core.EvNetRecv, Peer: client}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], chunkstore.AppendUpdate(nil, &u)))
		buf, err := d.ctx.Pool.AllocZeroed(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		ev.Msg.Buf = buf
		d.sent = nil
		d.out.Reset()
		d.d.OnEvent(&d.ctx, &ev, &d.out)
		d.take()
		o, _ := d.out.Clone()
		n.out.Reset()
		n.n.Take(&n.ctx, 7, &o, &n.out)
		d.settle()
		return d.replies()
	}
	if rps := write(1); len(rps) != 0 {
		t.Fatalf("a write with no session table answered %+v", rps)
	}
	n.table(n.n.token(), chunkstore.SessionTable{Version: 1, Next: 6, Live: []uint64{5}})
	toDevice(n, d)
	if rps := d.replies(); len(rps) != 1 || rps[0].Status == chunkstore.StatusOK {
		t.Fatalf("a write with no table answered %+v", rps)
	}

	n.ctx.Now += Interval
	n.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
	if len(n.sends(meta.KindTableFetch)) != 1 {
		t.Fatal("the heartbeat after a lost table fetch sent none")
	}
	tbl := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}}, Interval: 1, Activated: 1}}}}}
	n.from(ctl, func(pool core.BufPool, m *core.Msg) error { return meta.EncodeTable(pool, group, &tbl, m) })
	toDevice(n, d)
	d.ctx.Now, d.ctx.Raw = d.ctx.Now+60_000_000, d.ctx.Raw+60_000_000
	d.out.Reset()
	d.d.OnEvent(&d.ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.PeerTimer}, &d.out)
	d.take()
	d.settle()
	if rps := write(2); len(rps) != 1 || rps[0].Status != chunkstore.StatusOK {
		t.Fatalf("a write after the retry's table answered %+v", rps)
	}
}

// The membership hands the replica each disk's size and fill and each pool's grants outstanding,
// which admission counts: a plain write to a PG whose other member, disk 6, would pass write_limit
// with its share of the grants is refused for space.
func TestTheMembershipGivesAdmissionTheDisksAndGrants(t *testing.T) {
	d := newDevRun(t, sim.NewDisk(devBlocks))
	d.start(1)
	d.settle()
	n := newRun(t, 1)
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &DeviceOutput{Opened: d.opened}, &n.out)
	m := meta.Membership{Disks: []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}},
		{Disk: 6, Log: 0x66, At: core.NodeID{Node: 5}, Blocks: 1000, Live: 300, Filled: true}}, Grants: []meta.PoolGrant{{Pool: 1, Grant: 300}}}
	n.from(ctl, func(pool core.BufPool, msg *core.Msg) error { return meta.EncodeDisks(pool, group, &m, msg) })
	toDevice(n, d)
	tbl := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 2, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}, {Disk: 6, Mark: chunkstore.MarkDown}}, Interval: 1, Activated: 1}}}}}
	n.from(ctl, func(pool core.BufPool, msg *core.Msg) error { return meta.EncodeTable(pool, group, &tbl, msg) })
	toDevice(n, d)
	d.answer(chunkstore.SessionTable{Version: 1, Next: 6, Live: []uint64{5}})

	u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: 1, PG: chunkstore.PGFields{Epoch: 2, PG: core.PGID{Pool: 1}, Interval: 1},
		Session: 5, Incarnation: 1, Chunk: core.ChunkID{Volume: 1, Inode: 7}, Len: core.BlockSize}
	ev := core.Event{Kind: core.EvNetRecv, Peer: client}
	ev.Msg.Len = uint16(copy(ev.Msg.Body[:], chunkstore.AppendUpdate(nil, &u)))
	buf, err := d.ctx.Pool.AllocZeroed(core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	ev.Msg.Buf = buf
	d.out.Reset()
	d.d.OnEvent(&d.ctx, &ev, &d.out)
	d.take()
	d.settle()
	if rps := d.replies(); len(rps) != 1 || rps[0].Status != chunkstore.StatusNoSpace {
		t.Fatalf("a write past write_limit on disk 6 answered %+v", rps)
	}
}

// A pool set with a lower write_limit reaches the replica in the membership: a write to a PG whose
// other member, disk 6, is at 30% passes under the disk's default limit and is refused for space
// once the membership carries the pool's write_limit of 25%.
func TestThePoolsWriteLimitReachesTheReplica(t *testing.T) {
	d := newDevRun(t, sim.NewDisk(devBlocks))
	d.start(1)
	d.settle()
	n := newRun(t, 1)
	n.out.Reset()
	n.n.Take(&n.ctx, 7, &DeviceOutput{Opened: d.opened}, &n.out)
	m := meta.Membership{Disks: []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}},
		{Disk: 6, Log: 0x66, At: core.NodeID{Node: 5}, Blocks: 1000, Live: 300, Filled: true}}, Grants: []meta.PoolGrant{{Pool: 1}}}
	n.from(ctl, func(pool core.BufPool, msg *core.Msg) error { return meta.EncodeDisks(pool, group, &m, msg) })
	toDevice(n, d)
	tbl := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 2, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}, {Disk: 6, Mark: chunkstore.MarkDown}}, Interval: 1, Activated: 1}}}}}
	n.from(ctl, func(pool core.BufPool, msg *core.Msg) error { return meta.EncodeTable(pool, group, &tbl, msg) })
	toDevice(n, d)
	d.answer(chunkstore.SessionTable{Version: 1, Next: 6, Live: []uint64{5}})
	d.ctx.Now, d.ctx.Raw = d.ctx.Now+60_000_000, d.ctx.Raw+60_000_000
	d.out.Reset()
	d.d.OnEvent(&d.ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.PeerTimer}, &d.out)
	d.take()
	d.settle()
	if !d.write(1) {
		t.Fatal("a write under disk 6's default write_limit was refused")
	}
	m.Grants[0].WriteLimit = 25
	n.from(ctl, func(pool core.BufPool, msg *core.Msg) error { return meta.EncodeDisks(pool, group, &m, msg) })
	toDevice(n, d)
	if d.writeTo(2, 8) {
		t.Fatal("a write past the pool's write_limit of 25% on disk 6 was acknowledged")
	}
}

// A plan is handed to a hosted replica only once the membership gives a loop for every voter's
// disk: a plan short of one would have its leader remove that voter, and add it again under the
// same ID once its disk's loop is back, a replica that already learned its removal.
func TestAPlanWithAVoterOfNoLoopIsNotHandedOn(t *testing.T) {
	g := meta.Group{ID: 5, LastID: 3, Boot: 3, Voters: []meta.Replica{{ID: 1, Node: 4, Disk: 1}, {ID: 2, Node: 5, Disk: 2}, {ID: 3, Node: 6, Disk: 3}}}
	ds := []meta.DiskAddr{{Disk: 1, At: core.NodeID{Node: 4, Loop: 1}}, {Disk: 3, At: core.NodeID{Node: 6, Loop: 2}}}
	if ps, all := metaPeers(&g, ds); all || len(ps) != 2 {
		t.Fatalf("a membership without disk 2 gives peers %+v, the whole plan: %v", ps, all)
	}
	ds = append(ds, meta.DiskAddr{Disk: 2, At: core.NodeID{Node: 5, Loop: 1}})
	if ps, all := metaPeers(&g, ds); !all || len(ps) != 3 {
		t.Fatalf("a membership with every disk gives peers %+v, the whole plan: %v", ps, all)
	}
}

// What a start says of a block it waits for, and of the records it gave up, reaches the node's loop, which logs it.
func TestACloneHoldsWhatAStartWaitsForAndGaveUp(t *testing.T) {
	if c, ok := (&DeviceOutput{Rereading: 9}).Clone(); !ok || c.Rereading != 9 {
		t.Errorf("a wait alone: %v, block %d", ok, c.Rereading)
	}
	d := writingDevice(t)
	d.write(9)
	x, ok := d.d.st.Index().Lookup(1, core.ChunkID{Volume: 1, Inode: 7}, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of the chunk's block")
	}
	d.writeTo(10, 8)
	disklogtest.RotHeader(d.disk, x.Header, 60, 1)
	r := newDevRun(t, d.disk)
	r.start(2)
	r.settle()
	if len(r.gaveUp) != 1 || r.gaveUp[0].LBA != x.Header {
		t.Errorf("the device's clones name %+v as given up; want block %d", r.gaveUp, x.Header)
	}
}
