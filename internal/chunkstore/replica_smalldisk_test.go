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
func runFaultsOn(t *testing.T, seed uint64, clients, writes int, plant *faultPlant, slots, real, slew bool) (*slotsSeen, error) {
	disks := plainDisks
	if slots {
		disks = slotDisks
	}
	return runFaultsWith(t, seed, clients, writes, plant, disks, real, nil, slew)
}

// faultDisks is how the fault run cuts its disks: as a 1 GiB disk's default, with chunk slots,
// with one member on a small disk whose log runs the config a node scales to it, or as the default with a second pool.
type faultDisks uint8

const (
	plainDisks faultDisks = iota
	slotDisks
	smallMember
	sharedDisks
)

// faultConfig is the store config of a fault run on disks: 3-block records, or on a small
// member's disks the default log config scaled to the small disk, at a formula reserve.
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

// The small disk: 128 segments of 256 KiB, its log at 2 MiB replay windows and merge step, a
// reserve of 30, so 97 segments lie outside it against the run's two chunks: the member never
// fills. At 16 x 2 MiB or 64 x 256 KiB the two chunks filled it, and the member, unable to log
// its PGs' peering decisions, kept every PG it holds peering for good.
const (
	smallDiskSegments  = 128
	smallSegmentBlocks = 64
	smallCleanFree     = 2
)

func smallLog(c disklog.Config) disklog.Config {
	d := disklog.DefaultConfig().ScaledTo(smallDiskSegments * smallSegmentBlocks * core.BlockSize)
	c.MaxRecordBytes, c.NoReserve, c.Reserve = d.MaxRecordBytes, false, 0
	c.MaxReplayBytes, c.CompactionStepBytes = d.MaxReplayBytes, d.CompactionStepBytes
	return c
}

// TestReplicatedWritesSurviveFaults with one member on a small disk, its log at the config a node
// scales to it, every other write a whole chunk and admission off: the reserve's lending and the
// stall cures under crashes and faults. The member never fills (an unticked phase-1 item owes a
// size that does).
func TestReplicatedWritesSurviveFaultsOnASmallMemberDisk(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 20, func(seed uint64) {
		if _, err := runFaultsWith(t, seed, 2, 24, nil, smallMember, true, nil, true); err != nil {
			t.Fatal(err)
		}
	})
}
