package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// runFaultsOn runs the fault workload, failing t on a broken invariant; with a plant, it checks only
// the plant's invariant and returns its first violation instead. With slots it runs on disks with
// chunk slots, the clients writing a whole chunk one write in 8, and returns what the stores did
// with slots; with real, on the real control plane, which marks the disks by its own detector and
// answers the replicas' asks itself, else on the stand-in authority.
func runFaultsOn(t *testing.T, seed uint64, clients, writes int, plant *faultPlant, slots, real bool) (*slotsSeen, error) {
	disks := plainDisks
	if slots {
		disks = slotDisks
	}
	return runFaultsWith(t, seed, clients, writes, plant, disks, real, nil)
}

// faultDisks is how the fault run cuts its disks: as a 1 GiB disk's default, with chunk slots, or
// with chunk slots and one member's disk so small that its log fills and fails queued records.
type faultDisks uint8

const (
	plainDisks faultDisks = iota
	slotDisks
	smallMember
)

// faultConfig is the store config of a fault run on disks: 3-block records, or on a small
// member's disks a log config a node could run, scaled to the small disk.
func faultConfig(disks faultDisks) func(*Config) {
	return func(cfg *Config) {
		cfg.Log.MaxRecordBytes = 3 * core.BlockSize
		if disks == smallMember {
			cfg.Log = smallLog(cfg.Log)
			cfg.CleanFree = smallCleanFree
		}
	}
}

// smallMemberGeos cuts the run's three disks as a 1 GiB disk's default, or with slots when the small
// disk's segments hold a chunk, and disk 1 + seed%2 as the small disk.
func smallMemberGeos(seed uint64, geo disklog.Geometry) []disklog.Geometry {
	geos := []disklog.Geometry{geo, geo, geo}
	if smallSegmentBlocks >= core.BlocksPerChunk {
		geos = []disklog.Geometry{slotSeedGeometry, slotSeedGeometry, slotSeedGeometry}
	}
	geos[1+seed%2] = disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	return geos
}

// smallMemberRun has every other client write a whole chunk and admits every write at once.
func smallMemberRun(f *faultRun, c *rcluster) {
	f.wholeEvery = 2
	c.storePlants.noAdmission = true
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
}

// The small disk: 128 segments of 256 KiB, a reserve of 16 (two 1 MiB replay windows, a 512 KiB
// merge step, a cleaner pass and the 2 lent segments), so 111 outside it, room for the run's two
// chunks and their overwrites in flight. At 16 x 2 MiB the reserve left 4 segments, a disk too
// small for its log: one chunk filled it, and the member, unable to log its PGs' peering
// decisions, kept every PG it holds peering for good. At 64 x 256 KiB the two chunks alone,
// every chunk segment 62 of 64 blocks live, filled it the same way.
var (
	smallDiskSegments  uint32 = 128
	smallSegmentBlocks uint32 = 64
	smallReplayBytes   uint64 = 1 << 20
	smallStepBytes     uint64 = 512 << 10
	smallCleanFree            = 2
)

func smallLog(c disklog.Config) disklog.Config {
	d := disklog.DefaultConfig()
	c.MaxRecordBytes, c.NoReserve, c.Reserve = d.MaxRecordBytes, false, 0
	c.MaxReplayBytes, c.CompactionStepBytes = smallReplayBytes, smallStepBytes
	return c
}

// TestReplicatedWritesSurviveFaults, with one member's disk so small that its log fills: its
// queued records fail while a slot write's freeze is still in a round.
func TestReplicatedWritesSurviveAFullMemberDisk(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 20, func(seed uint64) {
		if _, err := runFaultsWith(t, seed, 2, 24, nil, smallMember, true, nil); err != nil {
			t.Fatal(err)
		}
	})
}
