package chunkstore

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lostRoundThenNewest is the disk of a store with shards, whose log ends in a record of two client writes and a round of shard 9, a write, and the
// newest record, a round of the shard at last or, for -1, a write. That round rots and the header of the newest record, at newest, is unreadable.
func lostRoundThenNewest(t *testing.T, geo disklog.Geometry, last int, shards ...uint32) (r *raftRig, lost logRecord, newest core.LBA) {
	r = newRaftRig(t, raftConfig(), geo, shards...)
	r.chunkWrite(chunk(0), fill(core.BlockSize, 1))
	r.settle()
	r.chunkWrite(chunk(1), fill(core.BlockSize, 2))
	r.chunkWrite(chunk(2), fill(core.BlockSize, 3))
	r.write(r.shards[0], 2, 300)
	r.settle()
	r.chunkWrite(chunk(3), fill(core.BlockSize, 4))
	r.settle()
	if last >= 0 {
		r.write(r.shards[last], 2, 300)
	} else {
		r.chunkWrite(chunk(4), fill(core.BlockSize, 5))
	}
	r.settle()
	l := r.logRecords(geo)
	for _, x := range l {
		if x.raft() && x.holds(disklog.EntryWrite) {
			lost = x
		}
	}
	newest = l[len(l)-1].at
	if lost.n == 0 || l[len(l)-1].lsn != lost.lsn+2 || l[len(l)-1].raft() != (last >= 0) {
		t.Fatalf("lost record %+v, newest %+v", lost, l[len(l)-1])
	}
	r.disk.FlipBit(lost.at+lost.n-1, 60, 1)
	r.disk.StickyBad(newest, newest, sim.FailIO)
	return r, lost, newest
}

// refusesAt starts the store three times and wants each start refused at block bad, the lost record left as it was.
func (r *raftRig) refusesAt(bad core.LBA, lost logRecord, owners ...uint32) {
	r.t.Helper()
	was := bytes.Clone(r.disk.Read(lost.at, uint64(lost.n)))
	for start := 1; start <= 3; start++ {
		r.restartRemote(owners...)
		var ue *disklog.UnreadError
		if err := r.s.Err(); r.s.Serving() || !errors.As(err, &ue) || ue.Rule != disklog.RuleOutsideRecord || ue.LBA != bad {
			r.t.Fatalf("start %d: serving %v, %v; want it refused at block %d", start, r.s.Serving(), err, bad)
		}
		if !bytes.Equal(was, r.disk.Read(lost.at, uint64(lost.n))) {
			r.t.Fatalf("start %d wrote over the lost record", start)
		}
	}
}

// The round of shard 9 is lost and halts its replica. The bad block behind it holds the newest record, which the start can't know: a round of
// shard 10 there would be forgotten with no word, so the store fails to open, and writes nothing. A disk that hosts shard 9 alone opens: it is halted, and the
// loss has every PG decide again, whatever write lay there.
func TestAStoreForgetsNoRoundOfAReplicaALostRoundDoesNotHalt(t *testing.T) {
	geo := disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 16}
	r, lost, newest := lostRoundThenNewest(t, geo, 1, 9, 10)
	r.refusesAt(newest, lost, 9, 10)

	for _, last := range []int{-1, 0} {
		r, lost, _ := lostRoundThenNewest(t, geo, last, 9)
		for start := 1; start <= 3; start++ {
			r.restartRemote(9)
			if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() != lost.lsn {
				t.Fatalf("shard 9 alone, start %d: serving %v past lost LSN %d, %v; want it to serve past %d", start, r.s.Serving(), r.s.LostLSN(), err, lost.lsn)
			}
			r.chunkWrite(chunk(5), fill(core.BlockSize, byte(start)))
			r.settle()
		}
	}
}

// As above with shard 9 alone, and the index's checkpoint passes the lost round, which the halted replica pins: the PGs take the disk's word
// again. A write acknowledged since is the newest record, and its header is unreadable: nothing would say that it is gone, so the store fails to open.
func TestAStoreForgetsNoWriteBesideALostRoundItsCheckpointPassed(t *testing.T) {
	geo := disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 12}
	r, lost, _ := lostRoundThenNewest(t, geo, -1, 9)
	r.cfg.Replicas = func(uint32, disklog.Replica, uint64) error { return nil }
	r.restartRemote(9)
	r.s.RemoteReplay(9, lost.lsn-1)
	for i := range uint32(200) {
		r.chunkWrite(chunk(i%8), fill(60*core.BlockSize, byte(i)))
		r.settle()
	}
	r.restartRemote(9)
	halted := slices.ContainsFunc(r.mail, func(m raftshard.Mail) bool { return m.Kind == raftshard.MailRecovered && m.Base == lost.lsn })
	if err := r.s.Err(); err != nil || r.s.LostLSN() != 0 || !halted {
		t.Fatalf("%v, lost LSN %d for the index; want the checkpoint past LSN %d, still lost to shard 9", err, r.s.LostLSN(), lost.lsn)
	}
	r.chunkWrite(chunk(9), fill(core.BlockSize, 9))
	r.settle()
	l := r.logRecords(geo)
	newest := l[len(l)-1].at
	r.disk.StickyBad(newest, newest, sim.FailIO)
	r.refusesAt(newest, lost, 9)
}
