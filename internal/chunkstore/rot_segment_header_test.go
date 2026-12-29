package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// invDurableKept is that a disk forgets no write it made durable: after a restart it holds it or a later one, or answers lost, or has left the PG and dropped
// what no decision had kept (DropLeft).
const invDurableKept = "a restarted disk holds each write it had made durable, or answers lost, or left the PG"

// headerRot is loseHeader's view of a run: the decision each node was seen at, each node's marked decision, the write each node whose segment header is
// gone has to hold as it serves again, and the first that did not.
type headerRot struct {
	decided map[int]uint32
	marked  map[int]markedDecision
	durable map[int]durableWrite
	forgot  error
	log     disklog.Plants
}

// logPlants returns the planted bugs of the run's disk logs.
func (rr *rotRun) logPlants() disklog.Plants {
	if rr == nil || rr.header == nil {
		return disklog.Plants{}
	}
	return rr.header.log
}

// markedDecision is a decision's record: its segment, LSN and interval, and the chunks it names.
type markedDecision struct {
	segment  core.LBA
	lsn      uint64
	interval uint32
	named    []core.ChunkID
}

type durableWrite struct {
	disk    uint32
	chunk   core.ChunkID
	version uint64
}

// headerSegments cuts a disk into segments so short that a run ends many of them with a decision's record.
var headerSegments = disklog.Geometry{SegmentBlocks: 8, SegmentCount: 8192}

// loseHeader rots a sector of a disk's newest record while it is a decision that names a chunk and has no room behind it in its segment, and restarts the
// disk, which takes the decision and marks it. Once the disk logged a write of that interval or a later one to that chunk, which goes to another segment, and
// a checkpoint holds all else in the mark's, that segment's header block becomes zeros and the disk restarts again.
func (rr *rotRun) loseHeader() {
	x, c := rr.header, rr.r.c
	for n := range c.reps {
		if !c.s.Node(uint32(n)).Up() || c.reps[n] == nil || !c.reps[n].Store().Serving() {
			continue
		}
		st, disk := c.reps[n].Store(), c.s.Node(uint32(n)).Disk(0)
		seg := core.LBA(headerSegments.SegmentBlocks)
		none := func(int, int, core.LBA) bool { return false }
		pg, pgs := rr.r.pg().Index, uint32(len(c.table.Pools[0].PGs))
		if w, ok := x.durable[n]; ok {
			delete(x.durable, n)
			left := slices.Contains(st.leftDrops, PoolChunk{testPool, w.chunk})
			if top := st.newestWhole(testPool, w.chunk); top < w.version && c.ids[n] == w.disk && !left && !st.LostPG(testPool, pg, pgs) && x.forgot == nil {
				x.forgot = fmt.Errorf("disk %d made write %#x of %v durable and holds %#x after a restart, not lost", w.disk, w.version, w.chunk, top)
			}
		}
		if m, ok := x.marked[n]; ok {
			if floor := st.Log().ReplayFloor(); floor >= m.lsn {
				delete(x.marked, n)
			} else if i := slices.IndexFunc(m.named, func(ch core.ChunkID) bool { return intervalOf(gatedWhole(st, PoolChunk{testPool, ch})) >= m.interval }); i >= 0 && !rr.holdsPast(disk, m, floor) {
				x.durable[n] = durableWrite{c.ids[n], m.named[i], gatedWhole(st, PoolChunk{testPool, m.named[i]})}
				disk.Put(m.segment, make([]byte, core.BlockSize))
				c.tape.Record(0, 0, n, "disk %d's segment header at LBA %d, of its marked decision at LSN %d, reads as zeros", c.ids[n], m.segment, m.lsn)
				delete(x.marked, n)
				c.s.Crash(uint32(n), none)
			}
			continue
		}
		if st.Log().Lanes(nil)[0].RoomLeft != 0 {
			continue
		}
		d := st.Decided(testPool, pg, pgs)
		if x.decided[n] == d {
			continue
		}
		x.decided[n] = d
		at, h := newestRecord(disk, uint64(seg))
		if at == 0 || h.Layout.DataBlocks != 0 || uint64(at%seg)+h.Layout.Blocks() != uint64(seg) || !slices.ContainsFunc(h.Entries, func(e disklog.Entry) bool { return e.Kind == disklog.EntryDecision }) {
			continue
		}
		m := markedDecision{segment: at / seg * seg, lsn: h.Record.LSN, interval: d}
		eachRecord(disk, m.segment, seg, uint64(seg), func(_ core.LBA, h disklog.RecordHeader) {
			for _, e := range h.Entries {
				if e.Interval == d && (e.Kind == disklog.EntryMissing || e.Kind == disklog.EntryAhead || e.Kind == disklog.EntryImage) {
					m.named = append(m.named, e.Chunk)
				}
			}
		})
		if len(m.named) == 0 {
			continue
		}
		tear(disk, at, h, 1)
		c.tape.Record(0, 0, n, "disk %d's record of a decision, its newest, at LBA %d loses a sector of its header", c.ids[n], at)
		x.marked[n] = m
		c.s.Crash(uint32(n), none)
	}
}

// holdsPast reports a record in marked decision m's segment, but for the mark, that no checkpoint up to LSN floor holds.
func (rr *rotRun) holdsPast(disk *sim.Disk, m markedDecision, floor uint64) bool {
	past := false
	seg := core.LBA(headerSegments.SegmentBlocks)
	eachRecord(disk, m.segment, seg, uint64(seg), func(_ core.LBA, h disklog.RecordHeader) {
		past = past || h.Record.LSN > floor && !(h.Doubt && h.Record.LSN == m.lsn)
	})
	return past
}

func runHeaderRot(t *testing.T, seed uint64, plant *peerPlant) error {
	x := &headerRot{decided: map[int]uint32{}, marked: map[int]markedDecision{}, durable: map[int]durableWrite{},
		// The first record of a start's own puts the replay point past the mark, so lateTaken shows only on a disk whose starts wrote none.
		log: disklog.Plants{LSNsGivenAgain: plant != nil}}
	_, err := runPrimaryRunOn(t, seed, plant, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707), header: x})
	return err
}

// The segment header in front of a decision that a start took from a damaged record goes too, after the disk logged more. No write is lost.
func TestADecisionWhoseSegmentHeaderGoesDropsNoWrite(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runHeaderRot(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// With lateTaken the run finds a disk that takes such a decision over what it logged since, and forgets a write.
func TestTheRotRunLosesTheSegmentHeaderOfADecision(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 26, seeds.For(25, 600), func(seed uint64) (bool, error) {
		return breaks(runHeaderRot(t, seed, &peerPlant{inv: invDurableKept, set: func(r *primaryRun) { r.c.storePlants.lateTaken = true }}), invDurableKept)
	}) {
		t.Errorf("no seed broke %q", invDurableKept)
	}
}
