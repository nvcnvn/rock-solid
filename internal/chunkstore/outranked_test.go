package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// outrankedRecord is the disk of a store that acknowledged a write of chunk 1, and a round of each shard, in the first record of a segment. A start got
// zeros for that record and its segment's header and opened without them, and the store took a write of chunk 6 since. Both blocks read well again.
func outrankedRecord(t *testing.T, owners ...uint32) (r *raftRig, x logRecord) {
	t.Helper()
	geo := disklog.Geometry{SegmentBlocks: 1024, SegmentCount: 24}
	cfg := raftConfig()
	cfg.Log.MaxReplayBytes = 32 << 20 // so that no checkpoint follows the record
	r = newRaftRig(t, cfg, geo, owners...)
	// The PG decided before, so that the older version of chunk 1 alone looks like all the disk ever took of it.
	r.s.Persist(&r.ctx, 1<<39, testPool, 0, 1, 1, nil, nil, &r.out)
	r.take()
	r.settle()
	buf, err := r.pool.Alloc(core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	r.chunkIDs++
	r.calls.Open(r.chunkIDs, "chunk write", r.ctx.Now)
	r.s.Write(&r.ctx, Request{Pool: testPool, ID: r.chunkIDs, Chunk: chunk(1), Len: core.BlockSize, Buf: buf, Interval: 1, Session: 1, Incarnation: 1, Request: 1, Oldest: 1, PGs: 1}, &r.out)
	r.take()
	r.settle()
	hot := func() disklog.LaneView { return r.s.Log().Lanes(nil)[0] }
	for hot().Segment == 0 || hot().RoomLeft > 60 {
		r.chunkWrite(chunk(2), fill(4*core.BlockSize, 2))
		r.settle()
	}
	was := hot().Segment
	r.chunkWrite(chunk(2), fill(core.BlockSize, 2)) // While it is in flight, the next ones share a record.
	r.chunkWrite(chunk(1), fill(60*core.BlockSize, 1))
	for _, k := range r.shards {
		r.write(k, 2, 300)
	}
	r.settle()
	for _, l := range r.logRecords(geo) {
		if l.at == geo.LBA(hot().Segment, 1) {
			x = l
		}
	}
	if hot().Segment == was || !x.holds(disklog.EntryWrite) || x.raft() != (len(owners) > 0) {
		t.Fatalf("segment %d after %d, its first record %+v", hot().Segment, was, x)
	}
	read, zeros := bytes.Clone(r.disk.Read(x.at-1, 2)), make([]byte, 2*core.BlockSize)
	r.disk.Put(x.at-1, zeros)
	r.restartRemote(owners...)
	if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() != 0 || len(r.s.Outranked()) != 0 {
		t.Fatalf("the start that misreads the record: serving %v, lost LSN %d, %v", r.s.Serving(), r.s.LostLSN(), err)
	}
	r.chunkWrite(chunk(6), fill(core.BlockSize, 6))
	r.settle()
	if !bytes.Equal(r.disk.Read(x.at-1, 2), zeros) {
		t.Fatal("the store used the segment again")
	}
	r.disk.Put(x.at-1, read)
	return r, x
}

// checkOutranked checks that the store serves and answers peering as past lost record x: chunk 1 whole at no version.
func (r *raftRig) checkOutranked(x logRecord, owners ...uint32) {
	r.t.Helper()
	if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() != x.lsn || !slices.Equal(r.s.Outranked(), []uint64{x.lsn}) {
		r.t.Fatalf("serving %v, %v, lost LSN %d, outranked %v; want it to serve and %d lost", r.s.Serving(), err, r.s.LostLSN(), r.s.Outranked(), x.lsn)
	}
	peer, _, err := r.s.PeerState(testPool, 0, 1, nil)
	i := slices.IndexFunc(peer, func(p ChunkPeer) bool { return p.Chunk == chunk(1) })
	if err != nil || !r.s.LostPG(testPool, 0, 1) || i < 0 || peer[i].Whole != 0 {
		r.t.Fatalf("PG lost %v, report %+v, %v; want it lost and chunk 1 whole at no version", r.s.LostPG(testPool, 0, 1), peer, err)
	}
	for _, o := range owners {
		if !slices.ContainsFunc(r.mail, func(m raftshard.Mail) bool {
			return m.Kind == raftshard.MailRecovered && m.Shard == o && m.Base == x.lsn
		}) {
			r.t.Fatalf("shard %d is not halted at LSN %d", o, x.lsn)
		}
	}
}

// A start finds an acknowledged record that the one before it did not see: the disk answers peering as past a lost record, and halts the replica of
// each round in it. So does each later start, wherever the power cuts one off, until the PG's next decision is in a checkpoint.
func TestARecordOneStartDidNotSeeIsLostUntilThePGDecides(t *testing.T) {
	t.Parallel()
	for _, owners := range [][]uint32{nil, {9}} {
		r, x := outrankedRecord(t, owners...)
		cuts := 0
		for _, land := range []bool{true, false} {
			for n := 0; r.cutStart(n, land, owners...); n++ {
				cuts++
			}
		}
		if cuts < 4 {
			t.Fatalf("%d starts cut", cuts)
		}
		for start := range byte(3) {
			r.restartRemote(owners...)
			r.checkOutranked(x, owners...)
			r.chunkWrite(chunk(7), fill(core.BlockSize, start))
			r.settle()
		}
		r.s.Persist(&r.ctx, 1<<40, testPool, 0, 1, 1<<10, nil, nil, &r.out)
		r.take()
		r.settle()
		if err := r.s.Err(); err != nil || r.s.LostPG(testPool, 0, 1) {
			t.Fatalf("PG lost %v after its decision, %v", r.s.LostPG(testPool, 0, 1), err)
		}
		if len(owners) > 0 {
			continue // The halted replica holds the replay floor before the record.
		}
		r.cfg = raftConfig()
		r.restartRemote()
		r.checkOutranked(x)
		r.s.Persist(&r.ctx, 1<<40+1, testPool, 0, 1, 1<<10+1, nil, nil, &r.out)
		r.take()
		for i := range byte(200) {
			r.chunkWrite(chunk(8), fill(60*core.BlockSize, i))
			r.settle()
		}
		for range 2 {
			r.restartRemote()
			if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() != 0 || r.s.LostPG(testPool, 0, 1) {
				t.Fatalf("past a checkpoint: serving %v, lost LSN %d, PG lost %v, %v", r.s.Serving(), r.s.LostLSN(), r.s.LostPG(testPool, 0, 1), err)
			}
			if got := r.readChunk(chunk(8)); got[0] != 199 {
				t.Fatalf("chunk 8 starts with %d, want its last write", got[0])
			}
		}
	}
}

// A store that hosts the shard of such a round cannot halt it, and refuses the disk, with nothing written.
func TestAStoreHostingRaftRefusesARecordOneStartDidNotSee(t *testing.T) {
	t.Parallel()
	r, _ := outrankedRecord(t, 7)
	r.failsOpenAtTwoRestarts(t, func() {
		n := newKVShard(t, 7, r.maxPiece)
		r.s.AddRaft(7, n.st, n)
	})
}
