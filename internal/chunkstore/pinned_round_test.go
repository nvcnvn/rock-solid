package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// readChunk is the first block of chunk c as the store reads it.
func (r *raftRig) readChunk(c core.ChunkID) []byte {
	r.t.Helper()
	r.chunkIDs++
	r.lastRead = nil
	r.calls.Open(r.chunkIDs, "chunk read", r.ctx.Now)
	r.s.Read(&r.ctx, Request{Pool: testPool, ID: r.chunkIDs, Chunk: c, Len: core.BlockSize}, &r.out)
	r.take()
	r.settle()
	return r.lastRead
}

// clean runs the cleaner's jobs until it has none.
func (r *raftRig) clean() {
	r.settle()
	for j := r.s.CleanDue(); j != nil; j = r.s.CleanDue() {
		j.Run(r.pool)
		r.s.InstallClean(&r.ctx, j, &r.out)
		r.take()
		r.settle()
	}
}

// cutStart starts the store with the shards owners and cuts the power once the start has done n writes and flushes, all of what it wrote
// landing or none; false when it does no more than n.
func (r *raftRig) cutStart(n int, land bool, owners ...uint32) bool {
	r.t.Helper()
	r.beginRemote(owners...)
	for !r.s.Serving() && r.s.Err() == nil {
		if len(r.queue) > 0 && (r.queue[0].Kind == core.ActDiskWrite || r.queue[0].Kind == core.ActDiskFsync) {
			if n--; n < 0 {
				r.queue = nil
				r.disk.Crash(func(int, core.LBA) bool { return land })
				return true
			}
		}
		if !r.step() {
			break
		}
	}
	return false
}

// pinnedRound is a store and a record on its disk that holds writes of chunks 1 and 2 and a round of shard 9, behind the index's checkpoint and
// pinned by the shard, whose replay is not past it.
func pinnedRound(t *testing.T, geo disklog.Geometry) (*raftRig, logRecord) {
	t.Helper()
	cfg := raftConfig()
	cfg.Replicas = func(uint32, disklog.Replica, uint64) error { return nil }
	r := newRaftRig(t, cfg, geo, 9)
	r.chunkWrite(chunk(0), fill(core.BlockSize, 1))
	r.settle()
	r.chunkWrite(chunk(1), fill(core.BlockSize, 2))
	r.chunkWrite(chunk(2), fill(core.BlockSize, 3))
	r.write(r.shards[0], 2, 300)
	r.settle()
	var rec logRecord
	for _, x := range r.logRecords(geo) {
		if x.raft() && x.holds(disklog.EntryWrite) {
			rec = x
		}
	}
	r.restartRemote(9)
	r.s.RemoteReplay(9, rec.lsn-1)
	for i := range uint32(40) {
		r.chunkWrite(chunk(10+i%8), fill(60*core.BlockSize, byte(i)))
		r.settle()
	}
	r.restartRemote(9)
	if e, ok := r.s.Index().Lookup(testPool, chunk(2), 0); !ok || rec.n == 0 || e.Header != rec.at || r.s.replayLSN < rec.lsn {
		t.Fatalf("chunk 2 at %+v, the index from LSN %d; want it in record %d behind the checkpoint", e, r.s.replayLSN, rec.lsn)
	}
	return r, rec
}

// A record holds two client writes and a round of shard 9. The index's checkpoint passes it while shard 9, whose replay is behind, pins it. Then
// the block of the round goes bad. Each start halts the shard, and gives the round's block, which the index maps no chunk to, bytes that
// fail its checksum, so that the halted replica never finds its round again. The two chunks read as written throughout: past a power cut anywhere in such a start, at
// later starts, and once the shard is gone and the cleaner has moved them.
func TestWritingOverAPinnedRoundLeavesTheChunksOfItsRecordAlone(t *testing.T) {
	geo := disklog.Geometry{SegmentBlocks: 512, SegmentCount: 32}
	reads := func(r *raftRig, when string) {
		t.Helper()
		if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() != 0 {
			t.Fatalf("%s: serving %v, %v, PGs lost at %d", when, r.s.Serving(), err, r.s.LostLSN())
		}
		for i := uint32(1); i <= 2; i++ {
			if b := r.readChunk(chunk(i)); !bytes.Equal(b, fill(core.BlockSize, byte(i+1))) {
				t.Fatalf("%s: chunk %d reads as %v", when, i, b[:min(4, len(b))])
			}
		}
	}
	cuts := 0
	for _, damage := range []sim.FaultEffect{sim.FailIO, sim.DamageRead} {
		for _, land := range []bool{false, true} {
			for n := 0; ; n++ {
				r, rec := pinnedRound(t, geo)
				bad := rec.at + rec.n - 1
				round := r.disk.Read(bad, 1)
				r.disk.StickyBad(bad, bad, damage)
				cut := r.cutStart(n, land, 9)
				// The disk heals a bad block at a write, also one the cut drops. That start had told nobody of a loss.
				healed := cut && r.disk.StickyBadLeft(bad, bad) == 0 && bytes.Equal(r.disk.Read(bad, 1), round)
				if cut {
					cuts++
				}
				for start := 1; start <= 2; start++ {
					r.restartRemote(9)
					halted := slices.ContainsFunc(r.mail, func(m raftshard.Mail) bool { return m.Kind == raftshard.MailRecovered && m.Base == rec.lsn })
					if at := r.s.Overwritten(); healed && !halted && len(at) == 0 {
						reads(r, "round read again")
						continue
					} else if !halted || len(at) != 1 || at[0].LBA != bad {
						t.Fatalf("damage %v, cut after %d landing %v, start %d: halted %v, wrote over %+v; want block %d alone", damage, n, land, start, halted, at, bad)
					}
					reads(r, "pinned")
				}
				r.s.RemoveRemote(9, r.s.log.DurableLSN())
				r.s.cfg.CleanFree = int(geo.SegmentCount)
				moved := func() bool {
					e, ok := r.s.Index().Lookup(testPool, chunk(2), 0)
					return ok && e.Header != rec.at
				}
				for i := uint32(0); i < 200 && !moved(); i++ {
					r.chunkWrite(chunk(10+i%8), fill(60*core.BlockSize, byte(i)))
					r.clean()
				}
				if !moved() {
					seg := uint32(rec.at / core.LBA(geo.SegmentBlocks))
					u, _ := r.s.log.Usage(seg)
					why, _, _ := r.s.judge(seg, 1<<20)
					t.Fatalf("the cleaner never moved the record's chunks: %+v, %s, replay floor %d, free %d, lost LSN %d, stats %+v", u, why, r.s.log.ReplayFloor(), r.s.log.FreeSegments(), rec.lsn, r.s.cl.stats)
				}
				reads(r, "moved")
				r.restartRemote()
				reads(r, "after a start")
				if !cut {
					break
				}
			}
		}
	}
	if cuts < 8 {
		t.Fatalf("%d starts cut; want each write and flush of the four kinds", cuts)
	}
}
