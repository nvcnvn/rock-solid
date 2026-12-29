package chunkstore

import (
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A primary whose store was opened again asks for a new interval of each PG it is a member of in its first table, holds writes and serves no reads in its old interval, even if told it activated there, and serves once it has peered in the new one; a replica on a freshly formatted disk asks nothing.
func TestARestartedPrimaryTakesANewIntervalBeforeItServes(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	if len(c.asks) != 0 {
		t.Fatalf("fresh disks asked %+v", c.asks)
	}
	ch := chunkIn(pg0, 4, 0)
	w := c.write(pg0, ch, 0, []byte{1})
	c.until(w)
	c.s.CrashRandom(0)
	c.s.Restart(0)
	c.settle()
	pg3 := core.PGID{Pool: testPool, Index: 3}
	for i := range uint32(4) {
		if pg := (core.PGID{Pool: testPool, Index: i}); !slices.Contains(c.asks, PGFields{Epoch: c.table.Epoch, PG: pg, Interval: 1}) {
			t.Fatalf("no ask for %v: %+v", pg, c.asks)
		}
	}
	if len(c.asks) != 4 {
		t.Fatalf("asks %+v", c.asks)
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.Activate(ctx, pg0, 1, out) })
	held := c.write(pg0, ch, 1, []byte{2})
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read in the old interval: %v", st)
	}
	if _, ok := c.cl.replies[held]; ok {
		t.Fatal("a write answered in the old interval")
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2); setInterval(t, pg3, 2) }), true)
	c.until(held)
	if rp := c.reply(held); rp.Status != StatusOK || rp.Version != MakeVersion(2, 1) {
		t.Fatalf("the held write answered %+v", rp)
	}
	c.runFor(500_000)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read in the new interval: %v", st)
	}
}

// A late answer to a recovery read of an earlier start of a disk answers no read of the next. A
// restarted process keeps its loop's address, and a member may answer there a read the dead start
// sent, as one it parked for a table or whose disk read was slow, so each start numbers its
// requests from a base its seed draws. Disk 3 lacks a chunk disk 2 holds and is primary in each of
// three intervals, restarting before each of the last two, and crashes after each recovery read.
func TestAnEarlierStartsRecoveryReplyAnswersNoReadOfTheNext(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	var reads []Read
	var peers []core.NodeID
	c.onPass = func(d int, acts []core.Action) {
		for i := range acts {
			if a := &acts[i]; d == 2 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecoverRead {
				var rd Read
				if err := DecodeRead(a.Msg.Inline(), 0, &rd); err != nil {
					t.Fatal(err)
				}
				reads, peers = append(reads, rd), append(peers, a.Peer)
			}
		}
	}
	for start := range uint32(3) {
		if start > 0 {
			c.s.CrashRandom(2)
			c.s.Restart(2)
		}
		n := len(reads)
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, start+2)
			_, e := t.entry(pg0)
			e.Members = []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
		}), false)
		for range 1_000_000 {
			if len(reads) > n || !c.step() {
				break
			}
		}
		if len(reads) == n {
			t.Fatalf("start %d sent no recovery read", start+1)
		}
	}
	old, cur := reads[len(reads)-2], reads[len(reads)-1]
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		ev := core.Event{Kind: core.EvNetRecv, Peer: peers[len(peers)-2]}
		rp := Response{Kind: KindReadReply, ID: old.ID, Status: StatusUnfound}
		ev.Msg.Len = uint16(len(AppendResponse(ev.Msg.Body[:0], &rp)))
		r.OnEvent(ctx, &ev, out)
		if !slices.ContainsFunc(r.recs, func(rc recovery) bool { return rc.rid == cur.ID }) {
			t.Fatalf("start 2's answer to recovery read %d answered start 3's read %d", old.ID, cur.ID)
		}
	})
}

// Whatever base its start draws, a replica counts 2⁵⁵ requests before its IDs reach a member
// write's send count, which ack masks off: past that, no member write is ever answered.
func TestAReplicasRequestBaseLeavesRoomBelowTheSendCount(t *testing.T) {
	for _, seed := range []uint64{0, 1 << 23, 1<<24 - 1, math.MaxUint64} {
		r := NewReplica(ReplicaConfig{Seed: seed}, nil)
		for _, id := range []uint64{r.nextID, r.leaseID, r.peerID} {
			if id+1<<55 >= 1<<sendShift {
				t.Errorf("seed %#x: base %#x leaves %d requests below the send count", seed, id, 1<<sendShift-id)
			}
		}
	}
}

// Regression (seed 29984 of the fault run, issue #72): a member crashed 37 ms before the run's end
// replayed its current interval's acknowledged versions gated, and the run ended while its ask for
// the interval that settles them was still unsent, so it checked a member that mapped an older version.
func TestTheFaultRunWaitsForARestartedMembersAsk(t *testing.T) {
	t.Parallel()
	if _, err := runFaultsOn(t, 29984, 2, 24, nil, slotSeed(29984, 16), true, false); err != nil {
		t.Fatal(err)
	}
}

// A member restarted while a primary's missing list names a chunk as an image refuses the list while its store
// replays, which holds no index to check the image against yet, and persists it once the store serves.
func TestAMemberRefusesAMissingListWhileItsStoreReplays(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	_, e := c.table.entry(pg0)
	m := c.node(e.Members[1].Disk)
	var acks []Peering
	c.drop = func(n int, a *core.Action) bool {
		if a.Kind != core.ActNetSend || a.Peer != c.client || Kind(a.Msg.Body[1]) != KindPersistAck {
			return false
		}
		pool := c.s.Node(uint32(n)).Pool()
		var p Peering
		frame, data := Frame(pool, &a.Msg)
		if err := DecodePeering(frame, data, &p); err != nil {
			t.Fatal(err)
		}
		acks = append(acks, p)
		if a.Msg.Buf != core.NoBuf {
			pool.Free(a.Msg.Buf)
		}
		return true
	}
	f := c.pgFields(pg0)
	send := func() {
		ev := core.Event{Kind: core.EvNetRecv, Peer: c.client}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendPeering(nil, &Peering{Kind: KindPersist, ID: 77, Last: true, PG: f, Disk: e.Members[1].Disk, Run: c.reps[m].run,
			Images: []ChunkVersion{{Chunk: ch, Version: MakeVersion(f.Interval, 1)}}})))
		c.s.Node(uint32(m)).Feed(c.loops[m], ev)
	}
	c.s.CrashRandom(uint32(m))
	c.s.Restart(uint32(m))
	if c.reps[m].Store().Serving() {
		t.Fatal("the restarted store serves before it replays")
	}
	send()
	c.runFor(10_000_000)
	if len(acks) != 1 || acks[0].Decided != 0 {
		t.Fatalf("the list sent while the store replays was answered %+v", acks)
	}
	if !c.reps[m].Store().Serving() {
		t.Fatal("the restarted store never serves")
	}
	send()
	c.runFor(1_000_000)
	if len(acks) != 2 || acks[1].Decided != f.Interval {
		t.Fatalf("the list sent once the store serves was answered %+v", acks[1:])
	}
}
