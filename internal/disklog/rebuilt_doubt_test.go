package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// cutAtEach opens copies of the disk build leaves, cutting the power at each write and flush in turn of the first start, every
// subset of what it wrote landing, and hands check what the next start finds.
func cutAtEach(t *testing.T, build func() *harness, check func(h *harness, stop, sub int, res *recovered)) {
	t.Helper()
	subsets, cuts := 1, 0
	for stop, crashed := 1, true; crashed; stop++ {
		for sub := 0; sub < subsets && crashed; sub++ {
			h, n := build(), 0
			_, crashed = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < stop {
					return false
				}
				subsets = 1 << h.disk.Unflushed()
				h.disk.Crash(func(i int, _ core.LBA) bool { return sub>>i&1 != 0 })
				return true
			})
			if crashed {
				cuts++
			}
			check(h, stop, sub, h.recover(disklog.ModeOpen))
		}
	}
	if cuts < 3 {
		t.Fatalf("%d cuts of a start that writes a header back and erases another", cuts)
	}
}

// roundsAtDepth2 is a disk of commit_depth 2 with n durable one-block writes in the hot lane, and their headers' blocks by LSN.
func roundsAtDepth2(t *testing.T, n int) (*harness, map[uint64]core.LBA) {
	t.Helper()
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 16, cfg)
	for i := range n {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	at := map[uint64]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[ev.LSN] = ev.LBA
	}
	return h, at
}

func doubts(res *recovered, idx uint32) bool {
	return slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
}

// LSN 3, a Raft round, is acknowledged and its header's first sector is gone. Only the header of LSN 5, a round in flight whose
// neighbour LSN 4 never landed, proves it durable, and the start erases that one. Wherever the power goes, LSN 3 replays.
func TestARebuiltHeaderIsWrittenBackBeforeTheHeaderThatProvesItIsErased(t *testing.T) {
	cutAtEach(t, func() *harness {
		h, _ := roundsAtDepth2(t, 2)
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
		three := h.lastHeader()
		h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
		h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
		recs := h.landAll()
		h.crashLanding(recs[len(recs)-1])
		h.damageSector(core.NewRand(1), three, 0, sectorDamage["zeros"])
		return h
	}, func(h *harness, stop, sub int, res *recovered) {
		if res.err != nil || res.durable != 3 || !slices.Contains(res.lsns(), 3) {
			t.Fatalf("cut at write or flush %d, landing %b: %v, replayed %v up to %d; the acknowledged Raft round is gone", stop, sub, res.err, res.lsns(), res.durable)
		}
	})
}

// LSN 2 is lost, and only the header of LSN 3 proves it. LSN 3's first sector never landed, so its round was never
// acknowledged, or it rotted: its write is in doubt at every start, LSN 2 lost at every one, and LSN 3 never replays.
func TestARebuiltHeaderBehindALostRecordIsInDoubt(t *testing.T) {
	cutAtEach(t, func() *harness {
		h := slotHarness(t, 1024, 16, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
		two := h.lastHeader()
		h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
		three := h.lastHeader()
		h.crashLanding()
		disklogtest.RotHeader(h.disk, two, 60, 1)
		h.damageSector(core.NewRand(1), three, 0, sectorDamage["zeros"])
		return h
	}, func(h *harness, stop, sub int, res *recovered) {
		for start := 2; start <= 4; start++ {
			if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || !slices.Equal(res.lsns(), []uint64{1}) || !doubts(res, 3) {
				t.Fatalf("cut at write or flush %d, landing %b, start %d: %v, replayed %v, lost %v, in doubt %v; want LSN 1 alone, 2 lost and 3 in doubt",
					stop, sub, start, res.err, res.lsns(), lostLSNs(res), res.doubted)
			}
			h.crashLanding()
			res = h.recover(disklog.ModeOpen)
		}
	})
}

// LSN 3, a Raft round, and LSN 4, a write, go out together and are acknowledged. The first sector of LSN 3's header is gone, and
// nothing proves LSN 3 durable, so the log ends before it: LSN 4's write is in doubt at every start, wherever the power goes.
func TestAWriteBehindARaftRoundWithARebuiltHeaderIsInDoubt(t *testing.T) {
	cutAtEach(t, func() *harness {
		h, _ := roundsAtDepth2(t, 2)
		h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
		h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
		recs := h.landAll()
		h.run()
		h.crashLanding()
		h.damageSector(core.NewRand(1), recs[0], 0, sectorDamage["zeros"])
		return h
	}, func(h *harness, stop, sub int, res *recovered) {
		if res.err != nil || !doubts(res, 9) {
			t.Fatalf("cut at write or flush %d, landing %b: %v, replayed %v, in doubt %v: LSN 4's acknowledged write is gone without a word", stop, sub, res.err, res.lsns(), res.doubted)
		}
	})
}

// The header of LSN 2 takes two blocks. Two sectors of the second read as other bytes, so LSN 2 is lost, and read well again later:
// their parity does not bring back the first sector the start wrote over, not even once that sector rots too.
func TestTheParityDoesNotBringALostRecordBack(t *testing.T) {
	for _, rots := range []bool{false, true} {
		h := slotHarness(t, 1024, 16, testConfig(0))
		h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		for i := range uint32(120) {
			h.submit(disklog.Hot, h.chunkWrite(100+i, 0, 1, 2))
		}
		h.run()
		two := h.lastHeader()
		if d, err := h.headerAt(two); err != nil || d.Layout.HeaderBlocks != 2 {
			t.Fatalf("setup: %v, %d header blocks", err, d.Layout.HeaderBlocks)
		}
		h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
		h.crashLanding()
		sound := h.read(two+1, 1)
		h.damageSector(core.NewRand(1), two, 9, sectorDamage["other bytes"])
		h.damageSector(core.NewRand(2), two, 12, sectorDamage["other bytes"])
		if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{2}) {
			t.Fatalf("setup: lost %v, want LSN 2", lostLSNs(res))
		}
		h.crashLanding()
		h.disk.Put(two+1, sound)
		if rots {
			h.damageSector(core.NewRand(1), two, 0, sectorDamage["zeros"])
			if res := h.recover(disklog.ModeOpen); res.err == nil && !slices.Equal(lostLSNs(res), []uint64{2}) {
				t.Fatalf("the dead header rotted: lost %v, replayed %v; want LSN 2 lost or the log corrupt", lostLSNs(res), res.lsns())
			}
			continue
		}
		h.wantLost(3, 2)
	}
}

// The newest record, a Raft round, reads twice without its header's first sector, then fails the read of its data for a while,
// then reads well. The start judges it by what it reads last: the round replays, and nothing is written over it.
func TestAHeaderThatReadsWellInTheEndIsNotJudgedByItsMisread(t *testing.T) {
	h := slotHarness(t, 1024, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	two := h.lastHeader()
	h.crashLanding()
	sound, from := h.read(two, 1), h.ctx.Now
	h.damageSector(core.NewRand(1), two, 0, sectorDamage["zeros"])
	h.failWhen = func(a core.Action) core.DiskError {
		if h.ctx.Now > from+core.Tick(300*1000) {
			h.disk.Put(two, sound)
			return core.DiskOK
		}
		if a.Kind == core.ActDiskRead && a.LBA <= two+1 && two+1 < a.LBA+core.LBA(a.Len/core.BlockSize) {
			return core.DiskIO
		}
		return core.DiskOK
	}
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 2 || !slices.Equal(res.lsns(), []uint64{1, 2}) {
		t.Fatalf("%v, replayed %v up to %d; want both records", res.err, res.lsns(), res.durable)
	}
}

// LSN 2, a Raft round behind which the log goes on, has a rotted block and no first sector in its header. A start names the shards
// it held from its header, and so does the next one though another sector of that header rots between them.
func TestARebuiltHeaderOfALostRaftRoundIsWrittenBack(t *testing.T) {
	h := slotHarness(t, 1024, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	two := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.crashLanding()
	h.disk.FlipBit(two+1, 7, 1)
	for start, sector := range []int{0, 3} {
		h.damageSector(core.NewRand(1), two, sector, sectorDamage["other bytes"])
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || len(res.lostRecords) != 1 || len(res.lostRecords[0].Entries) != 1 {
			t.Fatalf("start %d: %v, lost %+v; want LSN 2 lost with its header's one entry", start+1, res.err, res.lostRecords)
		}
		h.crashLanding()
	}
}

// Two rounds in flight are cut, LSN 2 with nothing landed and LSN 3, whose header takes two blocks, without its first sector, so that no
// start sees it. Then LSN 2 fills the gap and LSN 3 goes to the other lane, both acknowledged. The next start keeps both, and has the
// writes of the round it dropped neither back nor in doubt, as LSN 3 is another record now.
func TestARebuiltHeaderOfAnLSNGivenOutAgainIsNotInDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Cold, h.write(1, 1, 1))
	h.put(disklog.Hot, h.write(1, 1, 1))
	dropped := h.longBehind(h.write(2, 1, 2))
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba > dropped || lba == dropped && s != 0 })
	before := h.reopen().durable
	h.put(disklog.Hot, h.write(3, 1, 3))
	if end := h.lastHeader() + 2; end != dropped {
		t.Fatalf("setup: the gap ends at %d, not before the dropped round at %d", end, dropped)
	}
	h.put(disklog.Cold, h.write(4, 1, 4))
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != before+2 || len(res.doubted) != 0 || replaysChunk(res, 1000) {
		t.Fatalf("%v, durable %d of %d, %d writes in doubt; the dropped round is back: %v", res.err, res.durable, before+2, len(res.doubted), replaysChunk(res, 1000))
	}
}
