package looptest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestABadRaftEntryBlockPastTheCheckpointFailsOnlyItsShardReplica has a sticky bad block in a
// record past the replay floor holding a round of replica 0 alone, durable records of both
// replicas after it. Replay passes the record as lost, but its header names whose round it held:
// the store opens, no PG is lost, replica 0 halts as on a lost log on the rounds before the
// record, and replica 1 serves. The checkpoints since keep the record in the replay, so each of
// four restarts, six due checkpoints apart, halts replica 0 again with no error.
func TestABadRaftEntryBlockPastTheCheckpointFailsOnlyItsShardReplica(t *testing.T) {
	sh := newMetaShards(t, storetest.Config(), 0, 1)
	sh.tick()
	for range 4 {
		for _, i := range sh.on {
			sh.propose(i, 4, 600)
		}
	}
	sh.propose(0, 4, 600)
	last := sh.r.S.Log().DurableLSN()
	sh.propose(0, 4, 600)
	sh.propose(1, 4, 600)
	var rec raftRecord
	for _, r := range raftRecords(sh) {
		if r.owners == 1<<0 && r.lsn < last {
			rec = r
		}
	}
	if floor := sh.r.S.Log().ReplayFloor(); rec.lsn <= floor || rec.lsn >= sh.r.S.Log().DurableLSN() {
		t.Fatalf("the last record holding a round of replica 0 alone, LSN %d, is not between the replay floor %d and the durable LSN %d", rec.lsn, floor, sh.r.S.Log().DurableLSN())
	}
	sh.sd.D.StickyBad(rec.blob, rec.blob, sim.DamageRead)
	both := sh.on
	for restart := range 4 {
		sh.on = both
		sh.r.Restart()
		if lost := sh.r.S.LostLSN(); lost != 0 {
			t.Fatalf("restart %d: the store passed a record holding only rounds and took PGs lost at %d", restart, lost)
		}
		sh.on = []int{1}
		sh.tick()
		halted := sh.reps[0].a.Shard()
		if sh.reps[0].a.Err() != nil || halted == nil || halted.Halted() == 0 || halted.HaltCause() != meta.HaltLostLog {
			t.Fatalf("restart %d: replica 0, whose round at LSN %d was lost, runs: %v", restart, rec.lsn, sh.reps[0].a.Err())
		}
		for range 6 {
			sh.r.S.RemoteFull()
			sh.propose(1, 4, 600)
		}
		sh.check(1)
		if floor := sh.r.S.Log().ReplayFloor(); floor >= rec.lsn {
			t.Fatalf("restart %d: the replay floor passed the lost record at %d: %d", restart, rec.lsn, floor)
		}
	}
}

// A record past the replay floor holding rounds of both replicas, its blob block bad: both
// halt as on a lost log at each of three restarts with no checkpoint between, the store opens
// and no PG is lost.
func TestABadBlockUnderBothReplicasRoundsHaltsBothAtEveryRestart(t *testing.T) {
	sh := newMetaShards(t, storetest.Config(), 0, 1)
	sh.tick()
	for range 6 {
		for _, i := range sh.on {
			sh.propose(i, 4, 600)
		}
	}
	last := sh.r.S.Log().DurableLSN()
	sh.propose(0, 4, 600)
	sh.propose(1, 4, 600)
	var rec raftRecord
	for _, r := range raftRecords(sh) {
		if r.owners == 3 && r.lsn < last {
			rec = r
		}
	}
	if floor := sh.r.S.Log().ReplayFloor(); rec.lsn <= floor {
		t.Fatalf("no record holding rounds of both replicas past the replay floor %d before LSN %d", floor, last)
	}
	sh.sd.D.StickyBad(rec.blob, rec.blob, sim.DamageRead)
	both := sh.on
	for restart := range 3 {
		sh.on = both
		sh.r.Restart()
		if lost := sh.r.S.LostLSN(); lost != 0 {
			t.Fatalf("restart %d: PGs lost at %d", restart, lost)
		}
		sh.r.Settle()
		for _, i := range both {
			s := sh.reps[i].a.Shard()
			if s == nil || s.Halted() == 0 || s.HaltCause() != meta.HaltLostLog {
				t.Fatalf("restart %d: replica %d, whose round at LSN %d was lost, runs: %v", restart, i, rec.lsn, sh.reps[i].a.Err())
			}
		}
	}
}

// A record past the replay floor holding a round of replica 0 and chunk writes, its blob block
// bad: replica 0 halts, replica 1 serves, and the store opens with its PGs lost at the record. Once the index's checkpoint has
// passed it, the PGs are whole, and a start writes over no block of it but the round's bad one.
func TestABadBlobBlockUnderARoundAndChunkWritesHaltsTheReplicaAndLosesThePGs(t *testing.T) {
	sh := newMetaShards(t, storetest.Config(), 0, 1)
	sh.tick()
	var c core.ChunkID
	for n := range 24 {
		rep := sh.reps[0]
		for range 2 {
			rep.next++
			rep.keys[rep.next] = []byte(fmt.Sprintf("\x01k%06d", rep.next))
			rep.pending = append(rep.pending, rep.next)
		}
		sh.loops[0].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer, IO: 600})
		c.Index = uint32(n + 1)
		sh.r.Write(c, 0, bytes.Repeat([]byte{byte(n + 1)}, core.BlockSize), 1)
		sh.r.Settle()
	}
	last := sh.r.S.Log().DurableLSN()
	sh.propose(0, 4, 600)
	sh.propose(1, 4, 600)
	var rec raftRecord
	for _, r := range raftRecords(sh) {
		if r.owners == 1<<0 && r.writes > 0 && r.lsn < last {
			rec = r
		}
	}
	if floor := sh.r.S.Log().ReplayFloor(); rec.lsn <= floor {
		t.Fatalf("no record holding a round of replica 0 and chunk writes past the replay floor %d before LSN %d", floor, last)
	}
	sh.sd.D.StickyBad(rec.blob, rec.blob, sim.DamageRead)
	both := sh.on
	for restart := range 2 {
		sh.on = both
		sh.r.Restart()
		if lost := sh.r.S.LostLSN(); lost != rec.lsn {
			t.Fatalf("restart %d: PGs lost at %d, want %d", restart, lost, rec.lsn)
		}
		sh.on = []int{1}
		sh.tick()
		if s := sh.reps[0].a.Shard(); s == nil || s.HaltCause() != meta.HaltLostLog {
			t.Fatalf("restart %d: replica 0, whose round at LSN %d was lost, runs: %v", restart, rec.lsn, sh.reps[0].a.Err())
		}
		sh.propose(1, 4, 600)
		sh.check(1)
	}
	for n := 0; sh.r.S.LostLSN() != 0; n++ {
		if n == 20 {
			t.Fatal("the index's replay never passed the lost record")
		}
		for i := range 6 {
			sh.r.S.RemoteFull()
			sh.r.OK(sh.r.Write(c, uint32(i)*core.BlockSize, bytes.Repeat([]byte{byte(n)}, core.BlockSize), 1))
			sh.propose(1, 4, 600)
		}
		sh.on = both
		sh.r.Restart()
		sh.on = []int{1}
		sh.tick()
	}
	if s := sh.reps[0].a.Shard(); s == nil || s.HaltCause() != meta.HaltLostLog {
		t.Fatalf("replica 0 no longer finds its round at LSN %d lost: %v", rec.lsn, sh.reps[0].a.Err())
	}
	if at := sh.r.S.Overwritten(); len(at) != 1 || at[0].LBA != rec.blob {
		t.Fatalf("a start wrote over %+v, whose record the index maps chunks to; want block %d alone, the round's", at, rec.blob)
	}
}

// raftRecord is a record on the disk holding Raft rounds: its LSN, the replicas whose rounds it
// holds as bits of their loop, its chunk blocks and the LBA of its blob block, after them.
type raftRecord struct {
	lsn    uint64
	owners uint
	writes uint32
	blob   core.LBA
}

// raftRecords finds the records on sh's disk holding Raft rounds, by their headers.
func raftRecords(sh *metaShards) []raftRecord {
	d := sh.sd.D
	seg := uint64(sh.r.S.Log().Superblock().SegmentBlocks)
	var rs []raftRecord
	for lba := core.LBA(0); uint64(lba) < d.Blocks(); lba++ {
		b := d.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		at := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		h, err := disklog.DecodeHeader(d.Read(lba, 16), at, uint32(seg-uint64(lba)%seg), nil)
		if err != nil {
			continue
		}
		r := raftRecord{lsn: h.Record.LSN}
		for _, e := range h.Entries {
			if e.HasBlocks() {
				r.writes += uint32(e.Count)
			}
			for _, i := range []int{0, 1} {
				if e.IsRaft() && e.Owner == metaOwner(i) {
					r.owners |= 1 << i
				}
			}
		}
		if r.owners != 0 {
			r.blob = lba + core.LBA(uint32(h.Layout.HeaderBlocks)+r.writes)
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b raftRecord) int { return int(a.lsn) - int(b.lsn) })
	return rs
}

// A metadata leader whose disk fails (a round answered with an error) stops for good while its
// node keeps renewing its followers' grants: it ends its lease, and answers an ask about it as
// gone, so a follower supporting it elects another leader rather than stall its group. The node
// routes an ask naming a replica it holds to that replica (node.Device), so the replica answers.
func TestAFailedLeaderAnswersAnAskAboutItGone(t *testing.T) {
	sh := newMetaShards(t, shardReplay(), 1)
	sh.tick()
	rep := sh.reps[1]
	ctx := sh.loops[1].Context()
	sh.sd.D.Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	sh.propose(1, 1, 10)
	sh.r.Settle()
	if rep.a.Err() == nil {
		t.Fatal("the replica's round did not fail")
	}
	if rep.a.Shard().Raft().LeaseRead(ctx) {
		t.Fatal("the failed replica serves lease reads")
	}
	body := binary.LittleEndian.AppendUint64([]byte{core.ProtoGroup}, rep.group)
	body = append(body, 5)
	for _, v := range []uint64{rep.a.ReplicaID() + 1, rep.a.ReplicaID(), 0, 0, 0} {
		body = binary.LittleEndian.AppendUint64(body, v)
	}
	var msg core.Msg
	if err := msg.SetInline(body); err != nil {
		t.Fatal(err)
	}
	if _, id, ok := raftshard.Asked(&msg); !ok || id != rep.a.ReplicaID() {
		t.Fatal("not an ask about the replica")
	}
	asker := core.NodeID{Node: 77}
	acts := rep.a.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: asker, Msg: msg}, nil)
	for _, a := range acts {
		if a.Kind == core.ActNetSend && a.Peer == asker {
			return
		}
	}
	t.Fatalf("the failed replica (%v) left an ask about it unanswered: %d actions", rep.a.Err(), len(acts))
}
