package node

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// writingDevice is a device whose replica, disk 5, is the active primary of PG 1.0, a member of
// PG 1.1 behind disk 6 and knows session 5.
func writingDevice(tb testing.TB) *devRun { return writing(newDevRun(tb, sim.NewDisk(devBlocks))) }

// writing starts d as writingDevice describes.
func writing(d *devRun) *devRun {
	d.start(1)
	d.settle()
	d.out.Reset()
	d.d.Table(&d.ctx, &chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}}, Interval: 1, Activated: 1},
			{Members: []chunkstore.Member{{Disk: 6}, {Disk: 5}}, Interval: 1, Activated: 1}}}}}, &d.out)
	d.d.Disks(&d.ctx, []meta.DiskAddr{{Disk: 5, Log: d.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}, {Disk: 6, Log: 66, At: core.NodeID{Node: 9, Loop: 1}}}, 0, nil, &d.out)
	d.answer(chunkstore.SessionTable{Version: 2, Next: 6, Live: []uint64{5}})
	d.take()
	d.settle()
	d.ctx.Now, d.ctx.Raw = d.ctx.Now+60_000_000, d.ctx.Raw+60_000_000
	d.out.Reset()
	d.d.OnEvent(&d.ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.PeerTimer}, &d.out)
	d.take()
	d.settle()
	return d
}

// write has the device take a one-block write of session 5 to inode 7, settles it and reports whether it was acknowledged.
func (r *devRun) write(id uint64) bool { return r.writeTo(id, 7) }

// writeTo has the device take a one-block write of session 5 to inode, settles it and reports whether it was acknowledged.
func (r *devRun) writeTo(id uint64, inode core.InodeID) bool {
	return r.writeAt(id, inode, 0, core.BlockSize)
}

// writeAt has the device take a write of n bytes at off of session 5 to inode, settles it and reports whether it was acknowledged.
func (r *devRun) writeAt(id uint64, inode core.InodeID, off, n uint32) bool {
	r.submit(id, inode, off, n)
	r.settle()
	rps := r.replies()
	for _, a := range r.sent {
		if a.Msg.Buf != core.NoBuf {
			r.ctx.Pool.Free(a.Msg.Buf)
		}
	}
	r.sent = r.sent[:0]
	return len(rps) == 1 && rps[0].Status == chunkstore.StatusOK
}

// submit hands the device a write of n bytes at off of session 5 to inode, leaving its disk I/O unfinished.
func (r *devRun) submit(id uint64, inode core.InodeID, off, n uint32) {
	u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: core.RequestID(id), PG: chunkstore.PGFields{Epoch: 2, PG: core.PGID{Pool: 1}, Interval: 1},
		Session: 5, Incarnation: 1, Chunk: core.ChunkID{Volume: 1, Inode: inode}, Off: off, Len: n, Oldest: id}
	ev := core.Event{Kind: core.EvNetRecv, Peer: client}
	ev.Msg.Len = uint16(len(chunkstore.AppendUpdate(ev.Msg.Body[:0], &u)))
	buf, err := r.ctx.Pool.AllocZeroed(int(n))
	if err != nil {
		r.t.Fatal(err)
	}
	ev.Msg.Buf = buf
	r.onEvent(&ev)
	r.take()
}

func TestADeviceReportsItsDiskMembersAndReplicas(t *testing.T) {
	d := writingDevice(t)
	if !d.write(1) {
		t.Fatal("the write was not acknowledged")
	}
	held, err := d.ctx.Pool.Alloc(5 * core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	var f ops.Facts
	d.ctx.Now += 300_000
	d.d.Facts(&d.ctx, &f)
	d.ctx.Pool.Free(held)
	if u := d.ctx.Pool.(*sim.Pool).Use(); len(f.Loops) != 1 || f.Loops[0] != (ops.Loop{Loop: 3, PoolBytes: uint64(u.Bytes), Used: uint64(u.Used + 5*core.BlockSize),
		Live: uint64(u.Live + 1), LargestFree: f.Loops[0].LargestFree, RecoveryBytes: disklog.RecoveryBytes(d.d.cfg.Store.Log)}) || f.Loops[0].LargestFree == 0 || f.Loops[0].RecoveryBytes == 0 {
		t.Fatalf("loops %+v; the pool, its buffer freed, %+v", f.Loops, u)
	}
	k := f.Disks[0]
	if len(f.Disks) != 1 || k.Loop != 3 || k.Device != 7 || k.State != "open" || k.Store != "serving" || k.Disk != 5 || k.Log != disklog.LogDigest(d.opened.Log) || k.Log == d.opened.Log || k.Blocks != devBlocks ||
		k.Reserve != d.d.st.Log().ReserveBlocks() || k.Room != d.d.st.Room() || k.Room == 0 || k.Epoch != 2 || k.Sessions != 2 || k.Run == 0 {
		t.Fatalf("disk %+v", f.Disks)
	}
	// Peering's last passes, each 1 µs, may lie in the window too.
	if age := k.Admission.WindowAgeUs; age < 300_000 || age > 300_010 || k.Admission != (ops.Admission{Measured: true, SharePercent: 100, Tokens: k.Admission.Tokens, WindowAgeUs: age}) || k.Admission.Tokens <= 0 {
		t.Fatalf("admission %+v, its window opened by the write 300ms ago, the floor's tokens in its bucket", k.Admission)
	}
	want := []ops.Member{{Disk: 5, Pool: 1, PG: 0, Interval: 1, Role: "primary", Active: true, State: "active", Decided: 1, Activated: 1},
		{Disk: 5, Pool: 1, PG: 1, Interval: 1, Role: "member", Activated: 1}}
	if !reflect.DeepEqual(f.Members, want) {
		t.Fatalf("members %+v, before the replica's first heartbeat", f.Members)
	}
	if tb := f.Table; tb.Epoch != 2 || len(tb.Pools) != 1 || len(tb.Pools[0].PGs) != 2 || !slices.Equal(tb.Pools[0].PGs[1].Members, []ops.TableMember{{Disk: 6, Mark: "up"}, {Disk: 5, Mark: "up"}}) {
		t.Fatalf("table %+v", tb)
	}
}

// A disk whose checkpoint fails for want of room says so in its facts, with how many did and when.
func TestADiskReportsItsFailedCheckpoints(t *testing.T) {
	d := newDevRun(t, sim.NewDisk(devBlocks))
	d.tune = func(c *chunkstore.Config) { c.Log.MaxReplayBytes = 16 << 10 }
	writing(d)
	fill := func() ops.LogFill {
		var f ops.Facts
		d.d.Facts(&d.ctx, &f)
		return f.Disks[0].LogFill
	}
	if f := fill(); f.FailedCheckpoints != 0 || f.CheckpointFailedAgeUs != 0 {
		t.Fatalf("before any failed: %+v", f)
	}
	log := d.d.st.Log()
	for id := uint64(1); fill().FailedCheckpoints == 0; id++ {
		if id == 100 {
			t.Fatal("no checkpoint failed")
		}
		d.submit(id, 7, 0, core.BlockSize)
		log.SetNoRoom(true)
		d.settle()
		log.SetNoRoom(false)
	}
	d.ctx.Now += 300_000
	if f := fill(); f.FailedCheckpoints != 1 || f.CheckpointFailedAgeUs != 300_000 {
		t.Fatalf("300 ms after one failed: %+v", f)
	}
}

// A device whose start dropped its log's last round under a segment header that is gone, which damage
// to an acknowledged round looks like too, says so with its opening and in its disk's facts.
func TestADeviceReportsARoundDroppedUnderNoHeader(t *testing.T) {
	for damaged, want := range map[bool]uint64{false: 0, true: 1} {
		d := writingDevice(t)
		if damaged {
			d.disk.Put(d.d.st.Log().Superblock().LBA(1, 0), make([]byte, core.BlockSize))
		}
		r := newDevRun(t, d.disk)
		r.start(2)
		r.settle()
		var f ops.Facts
		r.d.Facts(&r.ctx, &f)
		if k := f.Disks[0]; k.State != "open" || k.Headerless != want || r.headerless != want {
			t.Errorf("damaged %v: disk %s, headerless LSN %d in its facts and %d as it opened; want open and %d", damaged, k.State, k.Headerless, r.headerless, want)
		}
	}
}

// factsRun is a writing device and a copy of its facts that writes and fill take turns at.
type factsRun struct {
	*devRun
	f  ops.Facts
	id uint64
}

func newFactsRun(tb testing.TB) *factsRun {
	r := &factsRun{devRun: writingDevice(tb), id: 1}
	r.fill()
	if len(r.f.Members) != 2 || r.f.Members[0].Role != "primary" {
		tb.Fatalf("the device's members %+v miss its lead", r.f.Members)
	}
	return r
}

func (r *factsRun) fill() {
	r.f.Reset()
	r.d.Facts(&r.ctx, &r.f)
}

// step has the device take a write, and copy its facts if facts.
func (r *factsRun) step(facts bool) {
	r.id++
	if !r.write(r.id) {
		r.t.Fatalf("write %d was not acknowledged", r.id)
	}
	if facts {
		r.counted(r.fill)
	}
}

// A device's facts, its members' and replicas' and its log's streams among them, reuse the arrays
// of its last answer, also while its primary's oldest write waits on a disk.
func TestDeviceFactsAllocateNothing(t *testing.T) {
	r := newFactsRun(t)
	for range 3 {
		r.step(false)
	}
	r.fill()
	if g := r.f.Disks[0].Segments; g.Streams[0].Stream != "hot" || g.Streams[2].Stream != "meta" || g.Streams[0].Used+g.Streams[1].Used+g.Streams[2].Used != g.Used || g.Streams[0].Live == 0 {
		t.Fatalf("the device's segments by stream %+v", g)
	}
	if n := testing.AllocsPerRun(100, r.fill); n != 0 {
		t.Fatalf("a device's facts allocate %v times per answer", n)
	}
	r.id++
	r.submit(r.id, 7, 0, core.BlockSize)
	r.fill()
	if w := r.f.Members[0].OldestWriteWaits; len(w) == 0 {
		t.Fatalf("the primary's write waits on no disk: %+v", r.f.Members[0])
	}
	if n := testing.AllocsPerRun(100, r.fill); n != 0 {
		t.Fatalf("a device's facts allocate %v times per answer while a write waits", n)
	}
}

// A primary's oldest write, as a disk's oldest I/O, ages from the end of the loop's latest stop when
// that is later: while the loop stood still it could answer nothing.
func TestAWriteAgesFromTheEndOfALoopStop(t *testing.T) {
	r := newFactsRun(t)
	r.id++
	r.submit(r.id, 7, 0, core.BlockSize)
	r.ctx.Now += 6_000_000
	r.ctx.Stood = r.ctx.Now - 1_000_000
	r.fill()
	if m := r.f.Members[0]; m.Writes != 1 || m.OldestWriteAgeUs != 1_000_000 {
		t.Fatalf("the primary's member %+v, want one write 1s old", m)
	}
}

// A leader handing its leadership on, as one whose node is to stop does, says in its facts to which replica.
func TestALeaderHandingItsLeadershipOnSaysToWhom(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.until(5*Interval, func() bool { return false })
	l := r.leader()
	if l < 0 {
		t.Fatal("no voter leads")
	}
	id := uint32(l) + firstVoter
	ctx := r.s.Node(id).Context()
	handing := func() uint64 {
		var rep CtlReport
		var f ops.Facts
		rep.Facts(&ctx, r.vs[l].h, id, 1, &f)
		return f.Replicas[0].HandingTo
	}
	if to := handing(); to != 0 {
		t.Fatalf("a leader that hands nothing on is handing to %d", to)
	}
	if !r.until(2*Interval, func() bool {
		r.vs[l].h.Shard().Raft().SetMaintenance([]uint32{id})
		return handing() != 0
	}) {
		t.Fatal("a leader whose node is marked for maintenance never says it hands its leadership on")
	}
}

// The leading voter's facts, its soft state among them, reuse the arrays of its last answer, the
// placement stalls of two pools a drain leaves outside their margins included.
func TestLeaderFactsAllocateNothing(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	r.pools = 2
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.until(5*Interval, func() bool { return false })
	l := r.leader()
	if l < 0 {
		t.Fatal("no voter leads")
	}
	id := uint32(l) + firstVoter
	ctx := r.s.Node(id).Context()
	var rep CtlReport
	var f ops.Facts
	fill := func() {
		f.Reset()
		rep.Facts(&ctx, r.vs[l].h, id, 1, &f)
	}
	fill()
	if f.Leader == nil || len(f.Leader.Pools) == 0 || len(f.Leader.Disks) == 0 || len(f.Leader.PGs) == 0 {
		t.Fatalf("the leader's facts hold no soft state to copy: %+v", f.Leader)
	}
	c, disk := r.vs[l].h.Control(), f.Leader.Disks[0].Disk
	if len(c.SessionTable().Sessions) == 0 {
		t.Fatal("no session")
	}
	sess := c.SessionTable().Sessions[0].ID
	n := len(c.SessionTable().Sessions)
	for i := range uint64(2 * ops.MaxMountLines) {
		c.SessionTable().Sessions = append(c.SessionTable().Sessions, meta.SessionEntry{ID: 1<<40 + i, Node: 9})
	}
	if fill(); f.Leader.Pools[0].UnheardMounts < 2*ops.MaxMountLines || len(f.Leader.Pools[0].UnheardFrom) != ops.MaxMountLines {
		t.Errorf("%d mounts not heard from, %d named", f.Leader.Pools[0].UnheardMounts, len(f.Leader.Pools[0].UnheardFrom))
	}
	c.SessionTable().Sessions = c.SessionTable().Sessions[:n]
	if err := c.Evict(sess, 3, 1); !errors.Is(err, meta.ErrBarred) {
		t.Fatalf("an eviction asked at the leader's start: %v", err)
	}
	if fill(); len(f.Leader.Refused) != 1 || f.Leader.Refused[0] != (ops.RefusedEviction{Session: sess, AskedBy: 3, AgeUs: ctx.Now - 1}) {
		t.Errorf("the leader's facts list the refused evictions %+v", f.Leader.Refused)
	}
	for _, d := range c.Disks() {
		if !slices.ContainsFunc(f.Ctl.Disks, func(k ops.RecordedDisk) bool {
			return k.Disk == d.ID && k.Log == disklog.LogDigest(d.Log) && k.Log != d.Log
		}) {
			t.Errorf("the record's facts %+v do not show disk %d under the digest of its log ID %d", f.Ctl.Disks, d.ID, d.Log)
		}
	}
	for i, op := range []meta.AdminOp{meta.AdminDrain, meta.AdminUndrain, meta.AdminDrain} {
		a := meta.Admin{Op: op, Disk: disk, Audit: meta.AuditInfo{At: 1, Command: "disk drain", Args: "1", Operator: "ops"}}
		if err := c.Drain(disk, op == meta.AdminDrain); err != nil {
			t.Fatal(err)
		}
		c.Audit(&a, chunkstore.Pool{}, "")
		if !r.until(2*Interval, func() bool { fill(); return len(f.Ctl.AuditLog) > i }) {
			t.Fatalf("command %d's audit entry never reached the leader's facts", i)
		}
	}
	if fill(); len(f.Leader.Pools) != 2 || len(f.Leader.Pools[0].Stalls) == 0 || len(f.Leader.Pools[1].Stalls) == 0 {
		t.Fatal("the leader's facts explain no stall of the drain under way in each pool")
	}
	voter := firstVoter + (uint32(l)+1)%uint32(len(r.vs))
	if err := c.Maintenance(ctx.Now, voter, 60_000_000, false, false); err != nil {
		t.Fatal(err)
	}
	if fill(); len(f.Leader.VoterMarks) != 1 || f.Leader.VoterMarks[0] != (ops.VoterMark{Node: voter, LeftUs: 60_000_000}) {
		t.Fatalf("the leader's facts list the marks of voters with no disk as %+v", f.Leader.VoterMarks)
	}
	if n := testing.AllocsPerRun(100, fill); n != 0 {
		t.Fatalf("the leader's facts allocate %v times per answer", n)
	}
}

// refusedCommit halts r's first leader and drains a disk there, and returns its voter once the commit is refused, or none.
func refusedCommit(t *testing.T, r *nodesRun) (id uint32, v *voterRep) {
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	haltVoter(r, 0, false)
	var c *meta.Control
	if !r.until(setupWithin, func() bool {
		i := slices.IndexFunc(r.vs[:], func(v *voterRep) bool {
			return v.h != nil && v.h.Control() != nil && v.h.Shard().Halted() != 0
		})
		if i < 0 {
			return false
		}
		id, v = uint32(i)+firstVoter, r.vs[i]
		if n := v.h.Control(); n != c {
			c = n
			if err := c.Drain(1, true); err != nil {
				t.Fatal(err)
			}
		}
		return c.Detector() == nil
	}) {
		return 0, nil
	}
	return id, v
}

// A leader that a comparison halted has its next commit refused at once, reads the record again and watches no disk until its next
// event: its facts answer all the same, as an operator asks for them then.
func TestAHaltedLeaderThatWatchesNoDiskAnswers(t *testing.T) {
	var r *nodesRun
	var v *voterRep
	id := uint32(0)
	seeds.Find(t, 0, 20, "a halted leader that has a commit refused", func(seed uint64) bool {
		r = newNodesRunOf(t, seed, loopPlants{}, compareOften)
		id, v = refusedCommit(t, r)
		return v != nil
	})
	ctx := r.s.Node(id).Context()
	var rep CtlReport
	var f ops.Facts
	if rep.Facts(&ctx, v.h, id, 1, &f); f.Leader == nil || f.Ctl == nil {
		t.Fatalf("the halted leader answers leader %v, record %v", f.Leader != nil, f.Ctl != nil)
	}
}

// A control-plane voter that cannot read the control record it applied answers with its replica and
// no record, not its copy of an older one, which is how status tells it.
func TestAVoterThatCannotReadTheRecordAnswersWithNone(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	i := (r.leader() + 1) % len(r.vs)
	id := uint32(i) + firstVoter
	var rep CtlReport
	var f ops.Facts
	fill := func() {
		ctx := r.s.Node(id).Context()
		f.Reset()
		rep.Facts(&ctx, r.vs[i].h, id, 1, &f)
	}
	if fill(); f.Ctl == nil || len(f.Replicas) != 1 {
		t.Fatalf("voter %d answers record %v and %d replicas", id, f.Ctl != nil, len(f.Replicas))
	}
	st := r.vs[i].h.Shard().State()
	var res meta.Result
	if err := st.Apply(&meta.Txn{Ops: []meta.Op{meta.Put([]byte{meta.SpaceCtl, meta.CtlAudit}, nil)}}, &res); err != nil {
		t.Fatal(err)
	}
	at := f.Replicas[0].Applied
	if !r.until(5*Interval, func() bool { fill(); return f.Replicas[0].Applied > at }) {
		t.Fatal("the voter applied nothing more")
	}
	if f.Ctl != nil {
		t.Fatal("the voter answers with a record it cannot read")
	}
}

// Each voter's facts give the hash of its last check and the marker it took it at, which the
// upgrade's walk compares.
func TestReplicaFactsGiveTheLastCheck(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	facts := func(i int) ops.Replica {
		id := uint32(i) + firstVoter
		ctx := r.s.Node(id).Context()
		var rep CtlReport
		var f ops.Facts
		rep.Facts(&ctx, r.vs[i].h, id, 1, &f)
		return f.Replicas[0]
	}
	if !r.until(10*Interval, func() bool {
		for i := range r.vs {
			if k, first := facts(i), facts(0); !k.Checks || k.CheckIndex == 0 || k.CheckIndex != first.CheckIndex || k.CheckHash == 0 || k.CheckHash != first.CheckHash {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("the voters' facts give %+v, %+v", facts(0), facts(1))
	}
}

// A storage node down past node_down_after while every other disk drains leaves its disk's members
// nowhere to go, and the leader's facts name the first PG placement finds no disk for.
func TestLeaderFactsNameAPGWithNowhereToGo(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.until(5*Interval, func() bool { return false })
	l := r.leader()
	if l < 0 {
		t.Fatal("no voter leads")
	}
	id, c := uint32(l)+firstVoter, r.vs[l].h.Control()
	down := uint32(firstStore + len(devicesOn) - 1)
	var disk uint32
	c.EachDisk(func(d meta.DiskEntry) {
		if d.Node == down {
			disk = d.ID
		} else if err := c.Drain(d.ID, true); err != nil {
			t.Fatal(err)
		}
	})
	r.crash(down, 600*Interval, r.s.Time()+600*Interval)
	ctx := r.s.Node(id).Context()
	var rep CtlReport
	var f ops.Facts
	var ld ops.LeaderDisk
	if !r.until(60*Interval, func() bool {
		f.Reset()
		rep.Facts(&ctx, r.vs[l].h, id, 1, &f)
		i := slices.IndexFunc(f.Leader.Disks, func(d ops.LeaderDisk) bool { return d.Disk == disk })
		ld = f.Leader.Disks[i]
		return ld.Mark == "down"
	}) {
		t.Fatalf("disk %d on the crashed node never read down: %+v", disk, ld)
	}
	if ld.Nowhere == nil || !slices.ContainsFunc(f.Ctl.Table.Pools[0].PGs[ld.Nowhere.PG].Members, func(m ops.TableMember) bool { return m.Disk == disk }) {
		t.Fatalf("the leader names %+v for down disk %d", ld.Nowhere, disk)
	}
}

// A facts request copies the device's part on its loop between writes, reusing the part's arrays:
// the copy allocates nothing, and writes allocate as often with facts requested as without. The
// allocs/op and B/op reported are the device's own, the simulated disk's and the harness's left
// out; ns/op includes the counting's stops of the world.
func BenchmarkWriteWhileFactsRequested(b *testing.B) {
	var allocs [2]uint64
	for i, facts := range []bool{false, true} {
		r := newFactsRun(b)
		r.counting = true
		for range 300 {
			r.step(facts)
		}
		allocs[i] = r.allocs
	}
	if allocs[0] != allocs[1] {
		b.Fatalf("300 writes allocate %d times with facts requested, %d without", allocs[1], allocs[0])
	}
	for _, facts := range []bool{false, true} {
		b.Run(map[bool]string{false: "baseline", true: "facts"}[facts], func(b *testing.B) {
			r := newFactsRun(b)
			r.counting = true
			b.ReportAllocs()
			for b.Loop() {
				r.step(facts)
			}
			b.ReportMetric(float64(r.allocs)/float64(b.N), "allocs/op")
			b.ReportMetric(float64(r.bytes)/float64(b.N), "B/op")
		})
	}
}

// A session table the node cannot decode is dropped and counted in its facts, so a node stuck on
// an older table because of a format drift says why.
func TestANodeCountsTheSessionTablesItRefusesAsMalformed(t *testing.T) {
	r := newRun(t, 1, 10)
	if hs := r.table(0, chunkstore.SessionTable{Version: 2, Acked: 3}); len(hs) != 0 {
		t.Fatalf("a malformed table handed %+v", hs)
	}
	r.table(0, chunkstore.SessionTable{Version: 2, Next: 5})
	var f ops.Facts
	r.n.Facts(&r.ctx, &f)
	if f.Map.SessionsMalformed != 1 || f.Map.Sessions != 2 {
		t.Fatalf("facts after one malformed table and one good %+v", f.Map)
	}
}

// A frame a disk cannot decode is counted in its facts by kind: one whose first byte is no wire version of this
// release, one of a kind only a later release knows, and a heartbeat with a field a later release appended.
func TestADiskCountsTheFramesItCannotDecode(t *testing.T) {
	d := writing(newDevRun(t, sim.NewDisk(devBlocks)))
	beat := chunkstore.AppendHeartbeat(nil, &chunkstore.Heartbeat{Run: 1, Raw: 1})
	version, kind := bytes.Clone(beat), bytes.Clone(beat)
	version[0], kind[1] = 9, 200
	recv := func(frame []byte) {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 9, Loop: 1}}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], frame))
		d.onEvent(&ev)
		d.take()
	}
	recv(beat)
	var f ops.Facts
	if d.d.Facts(&d.ctx, &f); len(f.Dropped) != 0 {
		t.Fatalf("after a heartbeat of this release the disk dropped %+v", f.Dropped)
	}
	recv(version)
	recv(kind)
	recv(append(beat, 1))
	f = ops.Facts{}
	d.d.Facts(&d.ctx, &f)
	if want := []ops.DroppedFrames{{Loop: 3, Kind: "unknown", Frames: 2}, {Loop: 3, Kind: "heartbeat", Frames: 1}}; !slices.Equal(f.Dropped, want) {
		t.Fatalf("the disk dropped %+v, want %+v", f.Dropped, want)
	}
}

// A disk past a record its replay could not read names its PGs still lost in its facts, also once a
// checkpoint passed the record and a later replay no longer sees it.
func TestADisksFactsNameItsLostPGsPastACheckpoint(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	open := func() *devRun {
		r := newDevRun(t, disk)
		r.tune = func(c *chunkstore.Config) { c.Log.MaxReplayBytes = 256 << 10 }
		return writing(r)
	}
	d := open()
	c := core.ChunkID{Volume: 1, Inode: 7}
	for core.PGIndexOf(c.Hash(), 2) != 1 {
		c.Inode++
	}
	write := func(block uint16, version uint64) {
		buf, err := d.ctx.Pool.AllocZeroed(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		var o chunkstore.Output
		d.d.st.Write(&d.ctx, chunkstore.Request{Pool: 1, ID: version, Chunk: c, Off: uint32(block) * core.BlockSize, Len: core.BlockSize, Buf: buf, Version: version}, &o)
		d.work = append(d.work, o.Actions...)
		d.settle()
	}
	write(0, chunkstore.MakeVersion(1, 1))
	write(1, chunkstore.MakeVersion(1, 2))
	x, ok := d.d.st.Index().Lookup(1, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of the chunk's block")
	}
	disklogtest.RotHeader(disk, x.Header, 60, 1)
	d = open()
	want, lost := []ops.PGName{{Pool: 1, PG: 0}, {Pool: 1, PG: 1}}, d.d.st.LostLSN()
	var f ops.Facts
	d.d.Facts(&d.ctx, &f)
	if fl := f.Disks[0].Floor; lost == 0 || fl.Lost != lost || !slices.Equal(fl.LostPGs, want) {
		t.Fatalf("after the lossy restart: lost LSN %d, floor %+v; want PGs 1.0 and 1.1 lost", lost, fl)
	}
	past := []chunkstore.PastInterval{{Interval: 1, MinLive: 1, Members: []chunkstore.Member{{Disk: 5}}}}
	p := open()
	p.out.Reset()
	p.d.Table(&p.ctx, &chunkstore.Table{Epoch: 3, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}}, Interval: 2, Activated: 1, Past: past},
			{Members: []chunkstore.Member{{Disk: 6}, {Disk: 5}}, Interval: 1, Activated: 1}}}}}, &p.out)
	p.take()
	p.settle()
	f = ops.Facts{}
	p.d.Facts(&p.ctx, &f)
	if m := f.Members[0]; m.PG != 0 || m.State != "peering" || !slices.Equal(m.PeerLost, []uint32{5}) {
		t.Errorf("PG 1.0, whose one disk passed a lost record: %+v; want it peering with disk 5 named lost", m)
	}
	for i := uint32(1); d.d.st.Log().ReplayFloor() <= lost; i++ {
		if i == 2000 {
			t.Fatalf("replay floor %d, not past the lost record %d", d.d.st.Log().ReplayFloor(), lost)
		}
		write(uint16(i%8), chunkstore.MakeVersion(2, i))
	}
	d, f = open(), ops.Facts{}
	d.d.Facts(&d.ctx, &f)
	if fl := f.Disks[0].Floor; d.d.st.LostLSN() != 0 || fl.Lost != 0 || !slices.Equal(fl.LostPGs, want) {
		t.Fatalf("past a checkpoint: lost LSN %d, floor %+v; want PGs 1.0 and 1.1 still lost", d.d.st.LostLSN(), fl)
	}
}

// Each DownState the detector gives names its own cause in the leader's facts.
func TestDownCauseNamesEachCause(t *testing.T) {
	for want, st := range map[string]chunkstore.DownState{
		"silent": {}, "stalled": {Stalled: true}, "failed": {Failed: true},
		"full": {Failed: true, Full: true},
	} {
		if got := downCause(st); got != want {
			t.Errorf("downCause(%+v) = %q, want %q", st, got, want)
		}
	}
}

// A control-plane voter with no host, as one whose -format failed stays, still reports its loop's pool, a buffer it
// holds counted in used and live: the voter302 review built a harness to count a leak that facts already showed.
func TestAVoterWithNoHostReportsItsPool(t *testing.T) {
	d := writingDevice(t)
	held, err := d.ctx.Pool.Alloc(3 * core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	defer d.ctx.Pool.Free(held)
	var f ops.Facts
	new(CtlReport).Facts(&d.ctx, nil, 1, 1, &f)
	if u := d.ctx.Pool.(*sim.Pool).Use(); len(f.Loops) != 1 || f.Loops[0].Used != uint64(u.Used) || f.Loops[0].Live != uint64(u.Live) || u.Live == 0 {
		t.Fatalf("loops %+v; the pool %+v", f.Loops, u)
	}
}
