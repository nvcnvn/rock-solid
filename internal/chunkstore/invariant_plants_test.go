package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A bug planted in the store breaks the invariant it violates, which the registry names.
func TestPlantedBugsBreakTheirInvariants(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		want  string
		plant plants
		run   func(h *harness)
	}{
		{invVersions, plants{forgetVersion: true}, func(h *harness) {
			h.sync(h.write(chunkC, 0, fill(10, 1), 0))
			h.sync(h.write(chunkC, 0, fill(10, 2), 0))
		}},
		{invRebuild, plants{rebuildSkipsFreezes: true}, func(h *harness) {
			h.sync(h.write(chunkC, 0, fill(10, 1), 0))
			h.sync(h.write(chunkC, 0, fill(10, 2), 1))
			h.rebuild()
		}},
		{invReplay, plants{}, func(h *harness) {
			h.sync(h.write(chunkC, 0, fill(3*core.BlockSize, 1), 0))
			h.sync(h.punch(chunkC, 0, core.BlockSize, 0))
			h.disk.Crash(func(int, core.LBA) bool { return false })
			h.plant = plants{replayDropsPunches: true}
			h.recoverStore(disklog.ModeOpen)
		}},
		{invPunched, plants{punchKeepsHead: true}, func(h *harness) {
			h.sync(h.write(chunkC, 0, fill(3*core.BlockSize, 1), 0))
			h.sync(h.punch(chunkC, 100, 2*core.BlockSize, 0))
		}},
	} {
		t.Run(c.want, func(t *testing.T) {
			h := newHarness(t, testConfig())
			h.s.plant, h.catch = c.plant, true
			err := violated(func() { c.run(h) })
			if violationOf(err) != c.want {
				t.Fatalf("broke %v", err)
			}
			t.Log(err)
		})
	}
}

// A bug planted in the cleaner or the store's handling of space breaks the invariant it violates:
// on a primed store, a guard that lets a victim's copies cost a segment, copies applied over the
// writes that landed while a held job was out, and a victim freed with its blocks live; on a
// store with a reserve of 4 segments, whose cleaner runs only for writes waiting for room, items
// failed with NoSpace while the cleaner has a victim.
func TestPlantedCleanerBugsBreakTheirInvariants(t *testing.T) {
	t.Parallel()
	newBlocks := func(h *harness) {
		for i := range 64 * 64 {
			h.write(chunk(uint32(10+i/64)), uint32(i%64)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
			h.settle()
		}
	}
	overwrites := func(h *harness) {
		r := core.NewRand(13)
		h.s.cfg.CleanFree = 4
		for range 600 {
			overwrite(h, r, []core.ChunkID{chunk(1), chunk(2)}, 64)
		}
	}
	atReserve := func(h *harness) {
		r := core.NewRand(13)
		for range 600 {
			overwrite(h, r, []core.ChunkID{chunk(1), chunk(2)}, 64)
		}
	}
	for _, c := range []struct {
		want  string
		plant plants
		log   disklog.Plants
		off   []string
		run   func(h *harness)
	}{
		{invGain, plants{noGainGuard: true}, disklog.Plants{}, nil, newBlocks},
		{invMove, plants{moveOverWrites: true}, disklog.Plants{}, nil, func(h *harness) {
			h.hold = true
			h.s.cfg.CleanFree = 100
			h.readNow(chunk(1), 0, 1)
			victim := victimOf(h.t, h, h.held[0])
			lo, hi := cleanGeo.LBA(victim, 0), cleanGeo.LBA(victim+1, 0)
			for _, c := range []core.ChunkID{chunk(1), chunk(2)} {
				for b := range uint16(64) {
					if e, ok := h.s.Index().Lookup(testPool, c, b); ok && e.BlockLBA(b) >= lo && e.BlockLBA(b) < hi {
						h.sync(h.write(c, uint32(b)*core.BlockSize, fill(core.BlockSize, 7), 0))
					}
				}
			}
			h.hold = false
			h.settle()
		}},
		{invReuse, plants{freeLive: true}, disklog.Plants{}, []string{invUsage, invPools}, overwrites},
		{invUsage, plants{freeLive: true}, disklog.Plants{}, nil, overwrites},
		{invNamed, plants{}, disklog.Plants{PiecesDeadAtOnce: true}, nil, atReserve},
		{invNamed, plants{}, disklog.Plants{CleanableIgnoresReplay: true}, nil, atReserve},
		{invNoSpace, plants{noSpaceWithVictim: true}, disklog.Plants{}, nil, func(h *harness) {
			r := core.NewRand(1)
			for range 2200 {
				overwrite(h, r, []core.ChunkID{chunk(1), chunk(2), chunk(3), chunk(4)}, 64)
			}
		}},
	} {
		t.Run(c.want, func(t *testing.T) {
			cfg := cleanConfig()
			cfg.Log.Plants = c.log
			h := primedWith(t, cfg)
			if c.want == invNoSpace {
				cfg := cleanConfig()
				cfg.Log.Reserve, cfg.CleanFree = 4, -1
				h = newHarnessOn(t, cfg, cleanGeo)
				h.merging = true
			}
			h.s.plant, h.catch = c.plant, true
			for _, off := range c.off {
				h.inv.Off(off)
			}
			err := violated(func() { c.run(h) })
			if violationOf(err) != c.want {
				t.Fatalf("broke %v", err)
			}
			t.Log(err)
		})
	}
}

// Planted violation: a header of this log on a free segment at the open sequence the recovered log
// opens its next segment at, as a recovery that resumes at the newest header's sequence instead of
// one past it leaves the disk, breaks invOpenSeqs when the recovery's headers are read.
func TestAHeaderAtTheNextOpenSequenceBreaksOpenSeqs(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, fill(10, 1), 0))
	restart(h)
	log := h.s.Log()
	sb := log.Superblock()
	free := uint32(1)
	for ; free < sb.SegmentCount; free++ {
		if u, _ := log.Usage(free); u.State == disklog.SegmentFree {
			break
		}
	}
	hdr, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: sb.LogID, Seq: log.NextOpenSeq(), Index: free, Stream: disklog.Hot})
	if err != nil {
		t.Fatal(err)
	}
	h.disk.Put(sb.LBA(free, 0), hdr)
	h.catch = true
	err = violated(func() {
		h.headersOnDisk()
		h.holds()
	})
	if violationOf(err) != invOpenSeqs {
		t.Fatalf("broke %v", err)
	}
	t.Log(err)
}
