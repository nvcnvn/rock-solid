package chunkstore

import (
	"cmp"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// logRecord is a record of the store's log whose header reads: n blocks from at.
type logRecord struct {
	lsn     uint64
	at, n   core.LBA
	entries []disklog.Entry
}

func (x logRecord) raft() bool {
	return slices.ContainsFunc(x.entries, func(e disklog.Entry) bool { return e.IsRaft() })
}

func (x logRecord) holds(k disklog.EntryKind) bool {
	return slices.ContainsFunc(x.entries, func(e disklog.Entry) bool { return e.Kind == k })
}

// logRecords is the records on the disk, in LSN order.
func (r *raftRig) logRecords(geo disklog.Geometry) (l []logRecord) {
	for lba := core.LBA(0); uint64(lba) < r.disk.Blocks(); lba++ {
		b := r.disk.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		at := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		if h, err := disklog.DecodeHeader(r.disk.Read(lba, 16), at, uint32(geo.SegmentBlocks)-at.Offset, nil); err == nil {
			l = append(l, logRecord{h.Record.LSN, lba, core.LBA(h.Layout.Blocks()), slices.Clone(h.Entries)})
		}
	}
	slices.SortFunc(l, func(a, b logRecord) int { return cmp.Compare(a.lsn, b.lsn) })
	return l
}

// restartRemote starts the store again, whose shards, owners, all run elsewhere, and runs what that sets going.
func (r *raftRig) restartRemote(owners ...uint32) {
	r.t.Helper()
	r.beginRemote(owners...)
	for n := 0; n < settleSteps && (r.step() || r.timerAt != 0); n++ {
		if len(r.queue) == 0 && r.timerAt != 0 {
			r.ctx.Now, r.timerAt = max(r.ctx.Now, r.timerAt), 0
			r.s.OnEvent(&r.ctx, &core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer}, &r.out)
			r.take()
		}
	}
}

// beginRemote is restartRemote up to the first event.
func (r *raftRig) beginRemote(owners ...uint32) {
	r.t.Helper()
	r.s.Close()
	r.shards = nil
	r.queue, r.timerAt, r.out, r.held, r.mail = nil, 0, Output{}, nil, nil
	r.pool = sim.NewPool(32<<20, 0)
	r.ctx.Pool = r.pool
	var err error
	if r.s, err = Open(&r.ctx, r.cfg, r.disk.Blocks(), &r.out); err != nil {
		r.t.Fatal(err)
	}
	for _, o := range owners {
		r.s.AddRemote(o, 2, o, disklog.Replica{Group: uint64(o) + 1, ID: 2})
	}
	r.take()
}

// A store with a remote Raft shard. One record holds two client writes and a round of the shard, whose block rots, and a free block past the
// newest record of the slot lane, idle since the first write, fails its reads. The first start halts that one replica and serves, and so does
// each start after it: the record it lost is the only one there ever was to lose.
func TestAStoreThatHaltedAReplicaOverALostRoundOpensAgain(t *testing.T) {
	geo := disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 16}
	r := newRaftRig(t, raftConfig(), geo, 9)
	k := r.shards[0]
	r.chunkWrite(chunk(9), pattern(9, core.ChunkSize))
	r.settle()
	r.chunkWrite(chunk(0), fill(core.BlockSize, 1))
	r.settle()
	r.chunkWrite(chunk(1), fill(core.BlockSize, 2))
	r.chunkWrite(chunk(2), fill(core.BlockSize, 3))
	r.write(k, 2, 300)
	r.settle()
	r.chunkWrite(chunk(3), fill(core.BlockSize, 4))
	r.settle()

	var round, slotEnd core.LBA
	for _, x := range r.logRecords(geo) {
		if x.holds(disklog.EntrySlot) {
			slotEnd = x.at + x.n
		} else if x.raft() && x.holds(disklog.EntryWrite) {
			round = x.at + x.n - 1
		}
	}
	if round == 0 || slotEnd == 0 {
		t.Fatalf("a round beside a write at %d, a slot record to %d; want both", round, slotEnd)
	}
	disklogtest.RotHeader(r.disk, round, 60, 1)
	bad := slotEnd + 300 // past the first MiB of the segment, a bad block in which fails the start
	r.disk.StickyBad(bad, bad, sim.FailIO)

	for start := 1; start <= 3; start++ {
		r.restartRemote(9)
		if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() == 0 {
			t.Fatalf("start %d: serving %v past lost LSN %d, %v; want it to serve past the lost round", start, r.s.Serving(), r.s.LostLSN(), err)
		}
	}
}

// As above, with the record the last of its segment. The halted replica keeps the log from before its round, so while it waits for
// its replacement the store fills the disk with writes, checkpoints and cleans, and frees every segment but the record's: a restart needs its header
// to say whose round was lost.
func TestAStoreThatServesOnBesideAHaltedReplicaOpensAgain(t *testing.T) {
	const segment = 4096
	geo := disklog.Geometry{SegmentBlocks: segment, SegmentCount: 12}
	cfg := raftConfig()
	cfg.Log.MaxReplayBytes = 8 << 20
	r := newRaftRig(t, cfg, geo, 9, 10, 11)
	write := func(idx uint32, blocks int) {
		r.chunkWrite(chunk(idx%8), fill(blocks*core.BlockSize, byte(idx)))
		r.settle()
	}
	r.chunkWrite(chunk(9), pattern(9, core.ChunkSize))
	r.settle()
	for room := core.LBA(segment); room >= 60; {
		write(uint32(room), 40)
		l := r.logRecords(geo)
		room = segment - (l[len(l)-1].at+l[len(l)-1].n)%segment
	}
	r.chunkWrite(chunk(1), fill(core.BlockSize, 2))
	r.chunkWrite(chunk(2), fill(core.BlockSize, 3))
	r.write(r.shards[0], 2, 300)
	r.settle()
	write(3, 60) // opens the next segment
	var mixed, slot, next logRecord
	for _, x := range r.logRecords(geo) {
		switch {
		case x.raft() && x.holds(disklog.EntryWrite):
			mixed = x
		case x.holds(disklog.EntrySlot):
			slot = x
		case x.lsn == mixed.lsn+1:
			next = x
		}
	}
	if mixed.n == 0 || slot.n == 0 || next.at/segment == mixed.at/segment {
		t.Fatalf("a round beside a write in LSN %d, the next record in its segment, or no slot write", mixed.lsn)
	}
	r.disk.FlipBit(mixed.at+mixed.n-1, 60, 1)
	bad := slot.at + slot.n + 300
	r.disk.StickyBad(bad, bad, sim.FailIO)
	r.cfg.Replicas = func(uint32, disklog.Replica, uint64) error { return nil }
	r.restartRemote(9, 10, 11)
	r.s.RemoteReplay(9, mixed.lsn-1)
	r.s.RemoteReplay(10, r.s.log.DurableLSN())
	r.s.RemoteReplay(11, r.s.log.DurableLSN())
	for i := range uint32(400) {
		write(i, 60)
	}
	if err := r.s.Err(); err != nil {
		t.Fatal(err)
	}
	for start := 2; start <= 4; start++ {
		r.restartRemote(9, 10, 11)
		halted := slices.ContainsFunc(r.mail, func(m raftshard.Mail) bool {
			return m.Shard == 9 && m.Kind == raftshard.MailRecovered && m.Base == mixed.lsn
		})
		if err := r.s.Err(); err != nil || !r.s.Serving() || !halted {
			t.Fatalf("start %d: serving %v, shard 9 halted at LSN %d: %v, %v; want both", start, r.s.Serving(), mixed.lsn, halted, err)
		}
	}
}
