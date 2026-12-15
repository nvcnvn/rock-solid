package chunkstore

import (
	"bytes"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Primary 3 and member 1 both lack the chunk disk 2 holds, so primary 3 reads it from disk 2, and each
// one's record of its copy names disk 2, the member's by the recovery write.
func TestARecoveredRecordNamesItsSource(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	c.conformBegin()
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
	}), true)
	c.settle()
	got := map[uint32]uint64{}
	for line := range bytes.Lines(c.s.Trace()) {
		r, err := trace.Parse(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil {
			t.Fatal(err)
		}
		if r.Name == trace.OutRecovered {
			got[r.Node+1] = r.Fields[2]
		}
	}
	if want := (map[uint32]uint64{1: 2, 3: 2}); !maps.Equal(got, want) {
		t.Fatalf("recovered records by disk name sources %v, want %v", got, want)
	}
}

// Primary 3's recovery write of the chunk it lacks waits on its member, then a table moves the
// primary: the store's answer still makes its record, which the spec's check of a late write reads.
func TestALeadThatLeftStillRecordsItsRecovery(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	c.conformBegin()
	c.drop = func(d int, a *core.Action) bool {
		return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecover
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
	}), true)
	c.settle()
	if n := recoveredRecords(t, c, 2); n != 0 {
		t.Fatalf("primary 3 recorded %d recoveries with no member's answer", n)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), false)
	c.settle()
	if n := recoveredRecords(t, c, 2); n != 1 {
		t.Fatalf("primary 3 recorded %d recoveries after it left the lead, want 1", n)
	}
}

// Primary 3's recovery write of the chunk it lacks waits on its member and then fails, as when a
// write of the chunk ordered before it fails, and a table moves the primary: demotion leaves the
// write gated, and the next interval's decision, which lists the chunk on disk 3 again, keeps and
// lands it, so its answer still makes the record (the primary-change run's seed 15 found it).
func TestARecoveryEndedByAFailedWriteStillRecordsItsLanding(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	c.conformBegin()
	c.drop = func(d int, a *core.Action) bool {
		return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecover
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
	}), true)
	c.settle()
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		i := slices.IndexFunc(r.vers, func(v version) bool { return v.recover })
		if i < 0 {
			t.Fatal("primary 3 ordered no recovery write")
		}
		r.fail(ctx, i, Response{Status: StatusRefused}, out)
		r.drain(ctx, out)
	})
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), false)
	c.settle()
	if x := c.listed(2, ch); x.ListedIn != 3 || x.Whole != x.Listed {
		t.Fatalf("disk 3 holds %+v", x)
	}
	if n := recoveredRecords(t, c, 2); n != 1 {
		t.Fatalf("primary 3 recorded %d recoveries for the write its store landed, want 1", n)
	}
}

func recoveredRecords(t *testing.T, c *rcluster, node uint32) (n int) {
	for line := range bytes.Lines(c.s.Trace()) {
		r, err := trace.Parse(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil {
			t.Fatal(err)
		}
		if r.Name == trace.OutRecovered && r.Node == node {
			n++
		}
	}
	return n
}

// heldBehindAdmission leaves interval 3's recovery write of ch, a chunk of pg on table tbl, which disk 3 lacks, and then a
// client write of another chunk of pg waiting in the primary's store behind third, a chunk of PG 3,
// which the primary also leads, whose write admission holds while its members do not answer it, and
// then lifts the hold with no pump, as a refilled bucket does before its timer runs.
func heldBehindAdmission(t *testing.T, tbl Table, pg core.PGID) (*rcluster, core.ChunkID) {
	c := newRCluster(t, tbl)
	ch, other, third := chunkIn(pg, 4, 0), chunkIn(pg, 4, 1), chunkIn(core.PGID{Pool: testPool, Index: 3}, 4, 0)
	c.writeWhole(pg, ch, 0, 1, 1)
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkDown) }), true)
	c.writeWhole(pg, ch, 0, 1, 2)
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d == 0 || ev.Kind != core.EvNetRecv {
			return false
		}
		var u Update
		frame, data := Frame(ctx.Pool, &ev.Msg)
		if DecodeUpdate(frame, data, &u) != nil || u.Chunk != third {
			return false
		}
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		return true
	}
	st := c.reps[0].Store()
	pending := func(x core.ChunkID) bool {
		ci, ok := st.chunkOf[PoolChunk{testPool, x}]
		return ok && len(st.chunks[ci].pending) > 0
	}
	c.write(core.PGID{Pool: testPool, Index: 3}, third, 0, []byte{4})
	for !pending(third) && c.step() {
	}
	gate := st.chunkOf[PoolChunk{testPool, third}]
	st.adm.held, st.adm.heldHead, st.chunks[gate].held = []int32{gate}, 0, true
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkUp) }), true)
	waiting := func(x core.ChunkID) bool {
		ci, ok := st.chunkOf[PoolChunk{testPool, x}]
		return ok && len(st.chunks[ci].waiting) > 0
	}
	for !waiting(ch) && c.step() {
	}
	c.write(pg, other, 0, []byte{3})
	for !waiting(other) && c.step() {
	}
	if !pending(third) || !waiting(ch) || !waiting(other) {
		t.Fatalf("held: admission's head %v, recovery write %v, client write %v", pending(third), waiting(ch), waiting(other))
	}
	st.adm.heldHead, st.chunks[gate].held, c.intake = 1, false, nil
	return c, ch
}

// With interval 3's recovery write and a client write held behind admission, interval 4 begins
// (#112). Dropping interval 3's waiting writes admits the recovery write in its turn, so the
// primary orders it against the blocks interval 3's writes covered in ch, or not at all, and
// interval 4's recovery brings disk 3 the chunk.
func TestARecoveryWriteAdmittedAsItsIntervalEndsKeepsItsCover(t *testing.T) {
	t.Parallel()
	c, ch := heldBehindAdmission(t, rtable(4, 2), pg0)
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 4) }), true)
	c.runFor(RetryAfter / 2)
	c.settle()
	if x := c.listed(2, ch); x.ListedIn != 0 {
		t.Fatalf("disk 3 holds %+v after interval 4's recovery", x)
	}
	c.blockIs(2, ch, 0, 2)
}
