package chunkstore

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// replicaWrite sends disk node+1 a primary's whole-block write of block 0 of ch at version v, as if from its primary.
func (c *rcluster) replicaWrite(node int, ch core.ChunkID, v uint64, edit ...func(*Update)) core.RequestID {
	c.nextID++
	id := c.nextID
	u := Update{Kind: KindReplicaWrite, ID: id, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Version: v}
	for _, f := range edit {
		f(&u)
	}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(node)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
		a.Msg.Buf, _ = ctx.Pool.AllocZeroed(core.BlockSize)
		c.cl.sent[id] = a.Msg.Buf
		return append(acts, a)
	})
	return id
}

// refuse makes disk 3 refuse pg0's writes, its table marking it in maintenance in the same interval, until the returned func restores the cluster's table.
func (c *rcluster) refuse() func() {
	refusing := cloneTable(c.table)
	_, e := refusing.entry(pg0)
	e.Members[2].Mark = MarkMaint
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.table = refusing })
	return func() { c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.table = c.table }) }
}

// A write ordered while a member's resend is due waits behind it: 1.2 never reaches disk 3 before 1.1.
func TestANewWriteToAMemberWaitsBehindTheResend(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 2, false)
	w1 := c.write(pg0, ch, 0, []byte{1})
	key := [2]core.NodeID{c.loops[0], c.loops[2]}
	for c.lost[key] == 0 && c.step() {
	}
	c.s.Heal(0, 2)
	w2 := c.write(pg0, ch, core.BlockSize, []byte{2})
	c.settle()
	for _, w := range []core.RequestID{w1, w2} {
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("answered %+v", rp)
		}
	}
	if b0, b1 := c.diskBlock(2, ch, 0), c.diskBlock(2, ch, 1); b0[0] != 1 || b1[0] != 2 {
		t.Fatalf("disk 3 maps block 0 as %x and block 1 as %x", b0[0], b1[0])
	}
}

// Disk 2 gets 1.1 twice and its disk fails the first: the second is answered with the first's failure, not acknowledged.
func TestADuplicateIsAnsweredWithItsOriginalsOutcome(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Node(1).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	first, again := c.replicaWrite(1, ch, MakeVersion(1, 1)), c.replicaWrite(1, ch, MakeVersion(1, 1))
	c.settle()
	if rp := c.reply(first); rp.Status == StatusOK {
		t.Fatalf("a write the disk failed answered %+v", rp)
	}
	if rp := c.reply(again); rp.Status == StatusOK {
		t.Fatalf("its duplicate answered %+v", rp)
	}
}

// Disk 3, back up, gets interval 3's recovery write of ch again once it holds it, as a network
// that delivers a message twice may: it acknowledges the copy, which the spec takes as the one
// message it is, and records no failure of a version it holds.
func TestADuplicatedRecoveryWriteIsNoFailure(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 1)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.writeWhole(pg0, ch, 0, 1, 2)
	var rec Update
	var data []byte
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d != 2 || ev.Kind != core.EvNetRecv || data != nil {
			return false
		}
		frame, n := Frame(ctx.Pool, &ev.Msg)
		if DecodeUpdate(frame, n, &rec) == nil && rec.Kind == KindRecover && rec.Chunk == ch {
			data = slices.Clone(ctx.Pool.Bytes(ev.Msg.Buf))
		}
		return false
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.settle()
	if data == nil {
		t.Fatal("disk 3 got no recovery write")
	}
	c.nextID++
	id := c.nextID
	rec.ID = id
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(2)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &rec)))
		a.Msg.Buf, _ = ctx.Pool.Alloc(len(data))
		copy(ctx.Pool.Bytes(a.Msg.Buf), data)
		c.cl.sent[id] = a.Msg.Buf
		return append(acts, a)
	})
	c.settle()
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the copy answered %+v", rp)
	}
	if f := c.reps[2].failed; len(f) != 0 {
		t.Fatalf("disk 3 records failed versions %+v", f)
	}
	c.blockIs(2, ch, 0, 2)
}

// A write that waited behind a base read is ordered after a table that drops its pool: it is refused, not sent.
func TestAWriteOrderedAfterItsPGLeftTheTableIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	w := c.write(pg0, ch, 10, []byte{1})
	for len(c.reps[0].vers) == 0 && c.step() {
	}
	gone := c.next(func(t *Table) { t.Pools = nil })
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, gone, out) })
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
}

// Both edge blocks of a write fail their CRC32C at the primary: both come from another member.
func TestTwoRottenEdgeBlocksAreBothFetched(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 2, 0xaa)
	for _, b := range []uint16{2, 3} {
		e, _ := c.reps[0].Store().Index().Lookup(testPool, ch, b)
		c.s.Node(0).Disk(0).FlipBit(e.BlockLBA(b), 4000, 1)
	}
	data := make([]byte, core.BlockSize)
	for i := range data {
		data[i] = 1
	}
	w := c.write(pg0, ch, 2*core.BlockSize+10, data)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("answered %+v", rp)
	}
	for d := range 3 {
		b2, b3 := c.diskBlock(d, ch, 2), c.diskBlock(d, ch, 3)
		if b2[9] != 0xaa || b2[10] != 1 || b3[9] != 1 || b3[10] != 0xaa || b3[4000] != 0xaa {
			t.Fatalf("disk %d merged % x and % x", d+1, b2[9:11], []byte{b3[9], b3[10], b3[4000]})
		}
	}
}

// Disk 3 refuses 1.1 of an absent chunk: the client hears a refusal, the primary asks for interval 2, orders nothing more in 1 and writes nothing over the absent chunk. Peering, standing in, drops 1.1, and the write held meanwhile is 2.1 on every member, merged on no trace of 1.1.
func TestAFailedVersionEndsTheInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	restore := c.refuse()
	w := c.write(pg0, ch, 10, []byte{1, 2, 3})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
	if _, ok := c.reps[0].Store().Index().Chunk(testPool, ch); ok {
		t.Fatal("the primary maps the absent chunk")
	}
	if len(c.asks) != 1 || c.asks[0] != (PGFields{Epoch: c.table.Epoch, PG: pg0, Interval: 1}) {
		t.Fatalf("asks %+v", c.asks)
	}
	restore()
	next := c.write(pg0, ch, 20, []byte{4})
	c.settle()
	if rp, ok := c.cl.replies[next]; ok {
		t.Fatalf("a write after the failure answered %+v in interval 1", rp)
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	c.settle()
	if rp := c.reply(next); rp.Status != StatusOK || rp.Version != MakeVersion(2, 1) {
		t.Fatalf("the held write answered %+v once peering dropped 1.1", rp)
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); got[10] != 0 || got[20] != 4 {
			t.Fatalf("disk %d maps % x", d+1, []byte{got[10], got[20]})
		}
	}
}

// 1.1 waits for cut-off disk 3 when interval 2 marks it down: peering keeps 1.1, which every member it reached live in interval 1 holds, and it is then mapped and acknowledged.
func TestPeeringKeepsAPendingVersionOfAnEndedInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 2, false)
	w := c.write(pg0, ch, 0, []byte{1})
	c.runFor(100_000)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("answered without disk 3")
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
		t.Fatalf("answered %+v", rp)
	}
	if got := c.readNow(pg0, ch, 0, 1); got[0] != 1 {
		t.Fatalf("read %d", got[0])
	}
}

// Disk 2 is in maintenance, so disk 3 is the only member 1.1 is sent to, and it refuses it: the refusal ends the version without the primary failing.
func TestARefusalFromTheOnlyMemberSentToEndsTheVersion(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[1].Mark = MarkMaint
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	c.refuse()
	w := c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
}

// A partial write waits for its base read when interval 2 begins, and peering settles the chunk at 1.1 once the read completes: the waiting write is refused and never ordered, and the next write is 2.1 on every member.
func TestAWriteWaitingWhenItsIntervalEndsIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	w := c.write(pg0, ch, 10, []byte{1})
	for len(c.reps[0].vers) == 0 && c.step() {
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	next := c.write(pg0, ch, 20, []byte{2})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("the waiting write answered %+v", rp)
	}
	if rp := c.reply(next); rp.Status != StatusOK || rp.Version != MakeVersion(2, 1) {
		t.Fatalf("the next write answered %+v", rp)
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); got[10] != 0xaa || got[20] != 2 {
			t.Fatalf("disk %d maps % x", d+1, []byte{got[10], got[20]})
		}
	}
}

// A partial write of chunk A waits for its base read when a write to chunk B spends B's counter, which ends the interval: the waiting write is refused at once.
func TestAWriteWaitingWhenAnotherChunkEndsTheIntervalIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	a, b := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1)
	c.writeWhole(pg0, a, 0, 1, 0xaa)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		buf, _ := ctx.Pool.AllocZeroed(core.BlockSize)
		r.Store().Write(ctx, Request{Pool: testPool, ID: 1 << 60, Chunk: b, Len: core.BlockSize, Buf: buf, Version: MakeVersion(1, math.MaxUint32)}, &r.sout)
		r.drain(ctx, out)
	})
	c.settle()
	w := c.write(pg0, a, 10, []byte{1})
	for len(c.reps[0].vers) == 0 && c.step() {
	}
	c.nextID++
	spend := c.nextID
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		u := Update{Kind: KindWrite, ID: spend, Oldest: sendOnceOldest(spend), PG: c.pgFields(pg0), Session: 1, Incarnation: 1, Chunk: b, Len: core.BlockSize}
		ev := core.Event{Kind: core.EvNetRecv, Peer: c.client}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendUpdate(nil, &u)))
		ev.Msg.Buf, _ = ctx.Pool.AllocZeroed(core.BlockSize)
		r.OnEvent(ctx, &ev, out)
	})
	if slices.ContainsFunc(c.reps[0].vers, func(v version) bool { return v.msgID == w && !v.done }) {
		t.Fatal("the waiting write is still pending once the interval ended")
	}
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("the waiting write answered %+v", rp)
	}
	if v := c.newest(1, a); v != MakeVersion(1, 1) {
		t.Fatalf("disk 2 holds %#x", v)
	}
}

// The primary's copy of a base is rotten and disk 2, which it asks first, is cut off: once the connection is lost it asks disk 3.
func TestABaseIsAskedOfTheNextMemberWhenOneIsLost(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	e, _ := c.reps[0].Store().Index().Lookup(testPool, ch, 2)
	c.s.Node(0).Disk(0).FlipBit(e.BlockLBA(2), 4000, 1)
	c.s.Partition(0, 1, false)
	w := c.write(pg0, ch, 2*core.BlockSize, []byte{1})
	c.runFor(50_000)
	c.s.Heal(0, 1)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("answered %+v", rp)
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 2); got[0] != 1 || got[4000] != 0xaa {
			t.Fatalf("disk %d merged on % x", d+1, []byte{got[0], got[4000]})
		}
	}
}

// Settle is refused once the primary has activated the PG's interval, since the chunk's next versions could then take the numbers of those it drops.
func TestSettleIsRefusedOnceThePGIsActive(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 1)
	var err error
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { err = r.Settle(ctx, testPool, ch, 0, out) })
	if !errors.Is(err, ErrActive) {
		t.Fatalf("Settle in an active interval: %v", err)
	}
}

// Disk 2's store fails 1.1, a write to a volume being deleted. A punch frees such a volume's chunk all the same, but 1.2, one sent after it, is refused, so the member never holds 1.2 without 1.1.
func TestAMemberRefusesTheVersionsAfterOneItFailed(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.reps[1].Store().SetSessions(SessionTable{Version: 1, Next: 2, Live: []uint64{1}, Deleting: []DeletingVolume{{Pool: testPool, Volume: ch.Volume, Since: 1, Round: 1}}})
	first := c.replicaWrite(1, ch, MakeVersion(1, 1))
	c.until(first)
	next := c.replicaWrite(1, ch, MakeVersion(1, 2), func(u *Update) { u.Kind, u.Off, u.Len = KindReplicaPunch, 10, 100 })
	c.settle()
	for _, w := range []core.RequestID{first, next} {
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("answered %+v", rp)
		}
	}
	if v := c.newest(1, ch); v != 0 {
		t.Fatalf("disk 2 holds %#x", v)
	}
}

// Disk 3 refuses 1.1 while its table marks it in maintenance in the same interval: once marked up again it refuses 1.2 too, so it never logs 1.2 without 1.1.
func TestAMemberThatRefusesAVersionRefusesTheLaterOnes(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	restore := c.refuse()
	first := c.replicaWrite(2, ch, MakeVersion(1, 1))
	c.until(first)
	restore()
	next := c.replicaWrite(2, ch, MakeVersion(1, 2))
	c.settle()
	for _, w := range []core.RequestID{first, next} {
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("answered %+v", rp)
		}
	}
	if v := c.newest(2, ch); v != 0 {
		t.Fatalf("disk 3 holds %#x", v)
	}
}

// Disk 2 restarts and gets 1.1 and then 1.2 while its store still recovers, and 1.3 once it serves: it refuses all three,
// and their trace records say the store was not serving when the first failed, the one member refusal a traced run's
// restart causes.
func TestARecoveringMemberRefusesWrites(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.conformBegin()
	c.s.CrashRandom(1)
	for !c.s.Node(1).Up() && c.step() {
	}
	for _, v := range []uint64{MakeVersion(1, 1), MakeVersion(1, 2)} {
		if c.reps[1].Store().Serving() {
			t.Fatal("the store serves as it restarts")
		}
		w := c.replicaWrite(1, ch, v)
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("answered %+v", rp)
		}
	}
	for !c.reps[1].Store().Serving() && c.step() {
	}
	w := c.replicaWrite(1, ch, MakeVersion(1, 3))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v once serving", rp)
	}
	var unready []uint64
	for line := range bytes.Lines(c.s.Trace()) {
		r, err := trace.Parse(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil {
			t.Fatal(err)
		}
		if r.Name == trace.OutMemberFail {
			unready = append(unready, r.Fields[4])
		}
	}
	if !slices.Equal(unready, []uint64{1, 1, 1}) {
		t.Fatalf("member refusals' unready fields %v, want [1 1 1]", unready)
	}
}

// Disk 3, on a table where pg0 has moved on to interval 2, refuses a version of interval 1 its primary sends, and then a
// recovery write of interval 1. Its trace says so, as the primary's Fail refuses the clients and ends the interval, which the
// spec's PastRefuses and PastRefusesRecovery take.
func TestAMemberPastTheIntervalRecordsItsRefusal(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.conformBegin()
	later := cloneTable(c.table)
	_, e := later.entry(pg0)
	e.Interval++
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.table = later })
	for _, edit := range []func(*Update){func(*Update) {}, func(u *Update) { u.Kind, u.Len, u.Source = KindRecover, core.ChunkSize, 1 }} {
		w := c.replicaWrite(2, ch, MakeVersion(1, 1), edit)
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("answered %+v", rp)
		}
	}
	var past [][2]uint64
	for line := range bytes.Lines(c.s.Trace()) {
		r, err := trace.Parse(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil {
			t.Fatal(err)
		}
		if r.Name == trace.OutPastRefused {
			past = append(past, [2]uint64{r.Fields[1], r.Fields[2]})
		}
	}
	if !slices.Equal(past, [][2]uint64{{MakeVersion(1, 1), 0}, {MakeVersion(1, 1), 1}}) {
		t.Fatalf("past refusals %#x, want the write's of 1.1, then the recovery's of interval 1", past)
	}
}

// Disk 3, cut off, acknowledges 1.2 and then refuses 1.1, as a member does that logged both and refuses 1.1 sent again after the acknowledgment was lost: 1.2 has committed and waits behind 1.1, and the primary still asks for the next interval, whose peering settles both.
func TestAFailureBelowACommittedVersionStillAsks(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 2, false)
	w1, w2 := c.write(pg0, ch, 0, []byte{1}), c.write(pg0, ch, 1, []byte{2})
	c.runFor(5_000)
	from3 := func(rp Response) {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 2}}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &rp)))
		c.s.Node(0).Feed(c.loops[0], ev)
	}
	from3(Response{Kind: KindAck, ID: core.RequestID(c.reps[0].vers[1].req), Version: MakeVersion(1, 2)})
	if !c.reps[0].vers[1].commit {
		t.Fatal("1.2 did not commit")
	}
	from3(Response{Kind: KindAck, ID: core.RequestID(c.reps[0].vers[0].req), Status: StatusRefused, Epoch: 1, Interval: 1})
	c.s.Heal(0, 2)
	c.settle()
	if len(c.asks) != 1 {
		t.Fatalf("asks %+v", c.asks)
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	c.settle()
	for _, w := range []core.RequestID{w1, w2} {
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("answered %+v", rp)
		}
	}
}

// Disk 2's acknowledgment of 1.1's first send, which a lost connection left unanswered, arrives once 1.1 has gone out again: the primary keeps 1.1's buffer until the second send has its answer too.
func TestALateAcknowledgmentKeepsTheBufferOfASendAgain(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 1, false)
	c.write(pg0, ch, 0, []byte{1})
	for c.lost[[2]core.NodeID{c.loops[0], c.loops[1]}] == 0 && c.step() {
	}
	c.s.Heal(0, 1)
	for len(c.reps[0].vers) > 0 && c.reps[0].vers[0].out&1 == 0 && c.step() {
	}
	if len(c.reps[0].vers) == 0 {
		t.Fatal("1.1 was not sent again")
	}
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 1}}
	ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &Response{Kind: KindAck, ID: core.RequestID(c.reps[0].vers[0].req), Version: MakeVersion(1, 1)})))
	c.s.Node(0).Feed(c.loops[0], ev)
	c.settle()
}

// Disk 1's index rebuilds while 1.1 waits for cut-off disk 3. The rebuilt index maps 1.1, as a restart's would, so disk 1 refuses 1.1's client, refuses pg0's reads and asks for interval 2, to peer again as after a restart.
func TestAnIndexRebuildEndsTheIntervalsItsDiskLeads(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 1)
	c.s.Partition(0, 2, false)
	w := c.write(pg0, ch, 0, []byte{9})
	c.runFor(100_000)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.indexBroken(ctx, lsm.ErrCheck, &r.sout)
		r.st.pump(ctx, &r.sout)
		r.drain(ctx, out)
	})
	c.s.Heal(0, 2)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("1.1 answered %+v after the rebuild", rp)
	}
	if !slices.Contains(c.asks, PGFields{Epoch: c.table.Epoch, PG: pg0, Interval: 1}) {
		t.Fatalf("asks %+v", c.asks)
	}
	rd := c.read(pg0, ch, 0, 1, 0)
	c.until(rd)
	if rp := c.reply(rd); rp.Status != StatusRefused {
		t.Fatalf("a read after the rebuild answered %+v", rp)
	}
}

// Disk 1 orders 1.1 while disk 3 is cut off, and interval 2 makes disk 2 the primary with disk 1 an up member. Disk 1 refuses 1.1's client and keeps 1.1 gated until it persists interval 2's list, which keeps 1.1, so the new primary's write of interval 2 is answered once the cut heals, and disk 1 frees 1.1's buffer.
func TestADemotedPrimaryKeepsItsPendingVersionsGatedUntilItsNextDecision(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 2, false)
	w1 := c.write(pg0, ch, 0, []byte{1})
	c.runFor(100_000)
	moved := c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1}}
		e.Interval = 2
	})
	c.s.Heal(0, 2)
	c.publish(moved, true)
	c.settle()
	if rp := c.reply(w1); rp.Status != StatusRefused {
		t.Fatalf("1.1 answered %+v once disk 1 lost its lead", rp)
	}
	w2 := c.write(pg0, ch, 1, []byte{2})
	c.settle()
	if rp, ok := c.cl.replies[w2]; !ok || rp.Status != StatusOK || intervalOf(rp.Version) != 2 {
		t.Fatalf("the new primary's write answered %+v %v", rp, ok)
	}
	if n := len(c.reps[0].vers); n != 0 {
		t.Fatalf("disk 1 holds %d versions", n)
	}
}

// 1.1 of an absent chunk goes only to disk 3, disk 2 being in maintenance, and disk 3 refuses it. No member holds 1.1, so only the primary can name the chunk to peering: Activate refuses while 1.1 is pending and Unsettled lists the chunk. Once peering drops 1.1 the PG activates, and the next write is 2.1 on every member, merged on no trace of 1.1.
func TestActivateWaitsForEveryPendingVersionToBeSettled(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[1].Mark = MarkMaint
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	restore := c.refuse()
	w := c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
	restore()
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		if err := r.Activate(ctx, pg0, 2, out); !errors.Is(err, ErrUnresolved) {
			t.Fatalf("Activate with 1.1 pending: %v", err)
		}
		if got := r.Unsettled(pg0, nil); !slices.Equal(got, []core.ChunkID{ch}) {
			t.Fatalf("unsettled %v, want %v", got, ch)
		}
		if err := r.Settle(ctx, testPool, ch, 0, out); err != nil {
			t.Fatal(err)
		}
		if err := r.Activate(ctx, pg0, 2, out); err != nil {
			t.Fatalf("Activate once 1.1 was dropped: %v", err)
		}
	})
	c.join(pg0, 2)
	next := c.write(pg0, ch, 1, []byte{2})
	c.settle()
	if rp := c.reply(next); rp.Status != StatusOK || rp.Version != MakeVersion(2, 1) {
		t.Fatalf("the write after activation answered %+v", rp)
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); d != 1 && (got[0] != 0 || got[1] != 2) {
			t.Fatalf("disk %d maps % x", d+1, got[:2])
		}
	}
}

// A write whose chunk spent its counter after its PG's lead moved away is refused rather than dropped unanswered.
func TestASpentCounterWithNoLeadRefusesTheWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	pg1 := core.PGID{Pool: testPool, Index: 1}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.vers = append(r.vers, version{req: 1, client: c.client, msgID: 99, u: Update{Kind: KindWrite, ID: 99, PG: PGFields{PG: pg1}, Chunk: chunkIn(pg1, 4, 0)}})
		r.counterSpent(ctx, len(r.vers)-1, core.NoBuf, out)
	})
	c.settle()
	if rp := c.reply(99); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
}

// A table naming more up members of a PG than a primary fans out to makes its writes refused, not the primary panic. Its peering cannot reach the members no loop owns, so the test activates the PG.
func TestAPGWiderThanThePrimaryFansOutToRefusesWrites(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		for d := uint32(4); d <= maxMembers+2; d++ {
			e.Members = append(e.Members, Member{Disk: d})
		}
		e.Interval = 2
	}), false)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.Activate(ctx, pg0, 2, out) })
	w := c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
}

// The primary's own disk fails 1.2's write: its client is refused, and so is that of 1.3 behind it if the primary took it before the failure, holding it for the next interval otherwise; the primary asks for interval 2 once.
func TestThePrimarysOwnDiskFailingAVersionEndsTheInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	w1 := c.write(pg0, ch, 10, []byte{1})
	w2 := c.write(pg0, ch, 20, []byte{2})
	c.settle()
	if rp := c.reply(w1); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
	if rp, ok := c.cl.replies[w2]; ok && rp.Status != StatusRefused || !ok && len(c.reps[0].leads[0].held) != 1 {
		t.Fatalf("1.3 answered %+v, or neither answered nor held", rp)
	}
	if len(c.asks) != 1 || c.asks[0] != (PGFields{Epoch: c.table.Epoch, PG: pg0, Interval: 1}) {
		t.Fatalf("asks %+v", c.asks)
	}
}

// A primary whose PG names an up member no loop is known for asks the other members for a base,
// fans its writes out and, once a cut to disk 2 heals, resends them to the others alone: a send to
// the zero address fails the run. The PG is activated, as its peering cannot reach that member.
func TestNoReplicaSendsToAMemberWithNoKnownLoop(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Members = slices.Insert(e.Members, 1, Member{Disk: 9})
		e.Interval = 2
	}), false)
	c.join(pg0, 2)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.Activate(ctx, pg0, 2, out) })
	e, _ := c.reps[0].Store().Index().Lookup(testPool, ch, 2)
	c.s.Node(0).Disk(0).FlipBit(e.BlockLBA(2), 4000, 1)
	c.s.Partition(0, 1, false)
	w := c.write(pg0, ch, 2*core.BlockSize, []byte{1})
	c.runFor(MemberTimeoutAfter / 2)
	c.s.Heal(0, 1)
	c.runFor(MemberTimeoutAfter / 4)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatalf("a write disk 9 never acknowledged answered %+v", c.reply(w))
	}
	if got := c.diskBlock(1, ch, 2); got[0] != 1 || got[4000] != 0xaa {
		t.Fatalf("disk 2 holds % x", []byte{got[0], got[4000]})
	}
}

// A primary peering a PG that names an up member no loop is known for asks the others alone: a
// send to the zero address fails the run.
func TestNoPeeringAskToAMemberWithNoKnownLoop(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Members = slices.Insert(e.Members, 1, Member{Disk: 9})
		e.Interval = 2
	}), false)
	c.runFor(MemberTimeoutAfter / 4)
}

// The primary's store fails a partial write as it orders it once the base read is back, its pool
// exhausted: the client hears the failure, and as no member was sent the version, the interval
// stays open: the next write takes the failed one's number, 1.2, and is acknowledged, and the
// primary asks for no interval.
func TestAWriteFailedBeforeItIsOrderedKeepsTheInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	st := c.reps[0].Store()
	st.cfg.MergeCache = 0
	c.write(pg0, ch, 0, bytes.Repeat([]byte{1}, core.BlockSize))
	c.settle()
	w := c.write(pg0, ch, 10, bytes.Repeat([]byte{2}, 3*core.BlockSize))
	for c.step() {
		if ci, ok := st.chunkOf[PoolChunk{testPool, ch}]; ok && len(st.chunks[ci].waiting) > 0 {
			break
		}
	}
	var held []core.IOBuf
	exhaust := func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		for b, err := ctx.Pool.Alloc(core.BlockSize); err == nil; b, err = ctx.Pool.Alloc(core.BlockSize) {
			held = append(held, b)
		}
	}
	for c.call(0, exhaust); c.cl.replies[w] == (Response{}) && c.step(); c.call(0, exhaust) {
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		for _, b := range held {
			ctx.Pool.Free(b)
		}
	})
	if rp := c.reply(w); rp.Status == StatusOK {
		t.Fatalf("the write the pool failed answered %+v", rp)
	}
	next := c.write(pg0, ch, 20, bytes.Repeat([]byte{3}, 3*core.BlockSize))
	c.settle()
	if len(c.asks) != 0 {
		t.Fatalf("the primary asked %+v", c.asks)
	}
	if rp := c.reply(next); rp.Status != StatusOK || rp.Version != MakeVersion(1, 2) {
		t.Fatalf("the next write answered %+v", rp)
	}
}

// Disk 2 logs 1.1 and then gets 1.1 again, as a duplicated or resent replica write brings it: the spec's MemberFail
// refuses only a version the member has not logged, so it must not refuse the copy, nor 1.2 after it. Seed 387423 of
// TestConformSweepSeeds, drawing duplicates, fails its conformance check on such a refusal ("no step" for its mfail).
func TestAMemberDoesNotRefuseAVersionItLogged(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	for i, v := range []uint64{MakeVersion(1, 1), MakeVersion(1, 1), MakeVersion(1, 2)} {
		w := c.replicaWrite(1, ch, v)
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("send %d of version %#x answered %+v", i+1, v, rp)
		}
	}
}

// Disk 2 logs 1.1 and 1.2, then gets 1.1 again: a version logged and since superseded is logged all the same, and the
// spec's MemberFail refuses only an unlogged one, so the copy is answered OK, as its first was.
func TestAMemberDoesNotRefuseAVersionItLoggedBeforeItsNewest(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	for i, v := range []uint64{MakeVersion(1, 1), MakeVersion(1, 2), MakeVersion(1, 1), MakeVersion(1, 3)} {
		w := c.replicaWrite(1, ch, v)
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("send %d of version %#x answered %+v", i+1, v, rp)
		}
	}
}

// Disk 2 logs 1.1 whole and restarts; replay holds 1.1 back, unmapped, for the next decision. 1.1 comes again, as the
// primary's resend brings it once the link heals: the spec's restart keeps a durable version in the member's log, and
// MemberFail refuses only an unlogged one, so the member answers OK while its index still maps block 0 at no version.
// The fault run's "acknowledges only once it maps every block" check counted only the index and failed on this (#203).
func TestAMemberAnswersAVersionItsReplayHoldsBack(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	v := MakeVersion(1, 1)
	w := c.replicaWrite(1, ch, v)
	c.until(w)
	c.s.Crash(1, func(int, int, core.LBA) bool { return false })
	c.s.Restart(1)
	for !(c.s.Node(1).Up() && c.reps[1].Store().Serving()) && c.step() {
	}
	w = c.replicaWrite(1, ch, v)
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the copy of %#x after the restart answered %+v", v, rp)
	}
	if b, at, ok := unheld(c.reps[1].Store(), PoolChunk{testPool, ch}, 0, core.BlockSize, v); ok {
		t.Fatalf("disk 2 acknowledged %#x and holds block %d only at %#x", v, b, at)
	}
}

// unheld is the first block of off..off+n of chunk c that store s neither maps at version v or later nor holds in a
// durable record at v or later that it has yet to map, as replay holds one back for the next decision, with the version
// it maps that block at; ok is false when s holds every block.
func unheld(s *Store, c PoolChunk, off, n uint32, v uint64) (b uint16, at uint64, ok bool) {
	first, last := spanOf(off, n)
	for b = first; b <= last; b++ {
		if e, _ := s.Index().Lookup(c.Pool, c.Chunk, b); e.Version < v && !pendingHolds(s, c, b, v) {
			return b, e.Version, true
		}
	}
	return 0, 0, false
}

func pendingHolds(s *Store, c PoolChunk, b uint16, v uint64) bool {
	ci, ok := s.chunkOf[c]
	if !ok {
		return false
	}
	for _, oi := range s.chunks[ci].pending {
		o := &s.ops[oi]
		if o.version < v || o.dropped || o.torn || o.err != nil {
			continue
		}
		for _, it := range o.items {
			k := it.entry.Kind
			if it.state == itemDurable && (k == disklog.EntryWrite || k == disklog.EntryPunch || k == disklog.EntrySlot) && b >= it.entry.First && int(b) < int(it.entry.First)+int(it.entry.Count) {
				return true
			}
		}
	}
	return false
}

// The primary sends 1.1 to disk 2 on a new connection and only then takes the PeerLost of the one before, which ends that send for it. Disk 2's answer comes before the primary sends 1.1 again, or after: the write is acknowledged, both disks hold it, and no buffer is left out.
func TestAnAnswerToASendAnOlderLinksLossEndedDoesNoHarm(t *testing.T) {
	for name, late := range map[string]core.Tick{"before the next send": 0, "after the next send": 2 * ResendAfter} {
		t.Run(name, func(t *testing.T) {
			c := newRCluster(t, rtable(4, 2))
			ch := chunkIn(pg0, 4, 0)
			c.s.Queue(0, 1, late)
			data := bytes.Repeat([]byte{7}, core.BlockSize)
			w := c.write(pg0, ch, 0, data)
			for (len(c.reps[0].vers) == 0 || c.reps[0].vers[0].out&1 == 0) && c.step() {
			}
			c.s.Node(0).Feed(c.loops[0], core.Event{Kind: core.EvPeerLost, Peer: c.loops[1]})
			c.settle()
			if rp := c.reply(w); rp.Status != StatusOK {
				t.Fatalf("the write was answered %+v", rp)
			}
			for d := range 2 {
				if !bytes.Equal(c.diskBlock(d, ch, 0), data) {
					t.Errorf("disk %d does not hold the write", d+1)
				}
			}
			if n := len(c.reps[0].vers); n != 0 {
				t.Errorf("the primary still keeps %d writes", n)
			}
			if err := c.s.DriverContract(); err != nil {
				t.Error(err)
			}
		})
	}
}
