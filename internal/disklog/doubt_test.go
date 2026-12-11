package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Under commit_depth, records 4 (bad chunk block) and 5 (whole) are both dropped; both
// may have been acknowledged (5 only once 4 was), so both writes must be in doubt.
func TestEveryRecordPastTheTornOneIsInDoubt(t *testing.T) {
	for _, depth := range []int{2, 3} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = depth
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(3)
			for i := 3; i < 5; i++ {
				h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
			}
			h.stepWrites()
			h.crashLanding(74, 75, 77, 78, 79)
			res := h.reopen()
			h.wantLSNs(res, lsnRange(1, 3))
			var vs []uint64
			for _, e := range res.doubted {
				vs = append(vs, e.Version)
			}
			if fmt.Sprint(vs) != "[4 5]" {
				t.Fatalf("doubted versions %v, want [4 5]", vs)
			}
		})
	}
}

// badBlobLog logs records 1 (write 1) and 2 (write 2 and a Raft blob), rots record 2's blob
// block and crashes, and returns record 2's durable event.
func badBlobLog(t *testing.T, cfg disklog.Config) (*harness, disklog.Event) {
	h := formatted(t, gib, cfg)
	h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 3))
	h.run()
	d := h.eventsOf(disklog.Durable)
	i := slices.IndexFunc(d, func(ev disklog.Event) bool { return ev.LSN == 2 })
	if i < 0 {
		t.Fatalf("no LSN 2 among %+v", d)
	}
	blob := d[i].LBA + core.LBA(d[i].HeaderBlocks) + 1
	h.disk.StickyBad(blob, blob, sim.DamageRead)
	h.crashLanding()
	return h, d[i]
}

// The last record holds a chunk write and a blob, and its blob block fails its checksum. The
// record may have been acknowledged, so its chunk write is in doubt, at every restart until a
// decision: its header is marked in doubt, unless the DoubtInMemory plant keeps the doubt in
// memory only.
func TestABadBlobBlockInTheLastRecordLeavesItsWriteInDoubt(t *testing.T) {
	for _, plant := range []bool{false, true} {
		t.Run(fmt.Sprint("DoubtInMemory=", plant), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.Plants.DoubtInMemory = plant
			h, _ := badBlobLog(t, cfg)
			for _, restart := range []int{1, 2} {
				res := h.reopen()
				if want := restart == 1 || !plant; slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Version == 2 }) != want {
					t.Fatalf("restart %d: version 2 in doubt %v, want %v: %+v", restart, !want, want, res.doubted)
				}
				h.crashLanding()
			}
		})
	}
}

// Records 4 (a blob alone) and 5 (a chunk write) are in flight together under commit_depth 2,
// and 4's blob block rots. Both may have been acknowledged (5 only once 4 was), so 5's write is
// in doubt, as it is past a record with a bad chunk block.
func TestAWritePastARecordWithABadBlobBlockIsInDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 4))
	h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 5))
	h.run()
	var four, five *disklog.Event
	d := h.eventsOf(disklog.Durable)
	for i := range d {
		switch d[i].LSN {
		case 4:
			four = &d[i]
		case 5:
			five = &d[i]
		}
	}
	if four == nil || five == nil {
		t.Fatalf("records %+v", d)
	}
	if r := h.record(*five); r.Record.Durable >= 4 || len(h.record(*four).Entries) != 1 {
		t.Fatalf("record 5 names %d durable, record 4 holds %+v; want 4 a blob alone, in flight with 5", r.Record.Durable, h.record(*four).Entries)
	}
	blob := four.LBA + core.LBA(four.HeaderBlocks)
	h.disk.StickyBad(blob, blob, sim.DamageRead)
	h.crashLanding()
	for _, restart := range []string{"first", "second"} {
		res := h.reopen()
		if !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Version == 5 }) {
			t.Fatalf("%s restart replayed %v; the acknowledged write past the record with a bad blob block is not in doubt: %+v", restart, res.lsns(), res.doubted)
		}
		h.crashLanding()
	}
}

// A record before the replay point whose blob block rotted is no record replay drops: its write
// is in the store's index, not in doubt.
func TestABadBlobBlockBeforeTheReplayPointLeavesNoDoubt(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 3))
	h.run()
	two := h.eventsOf(disklog.Durable)[1]
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(10+i), 0, 1, uint64(10+i)))
	}
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	blob := two.LBA + core.LBA(two.HeaderBlocks) + 1
	h.disk.StickyBad(blob, blob, sim.DamageRead)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.doubted) != 0 {
		t.Fatalf("recovery %v; doubted versions %v, want none", res.err, doubtedVersions(res))
	}
}
