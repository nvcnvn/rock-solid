package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Sticky bad regions over live data on two of a PG's three members, under writes (partial ones
// merging on bad bases) and reads, are all moved out by read repair and the scrub, and every
// acknowledged write reads back whole from every member.
func TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := runStickyBad(t, seed, false); err != nil {
			t.Fatal(err)
		}
	})
}

// The same on disks with chunk slots: each chunk written whole, into a slot, and one write in 8 a
// whole chunk again, so the bad regions land on slot extents as well as on the small writes' log
// records.
func TestStickyBadRegionsOnSlotDisksAreRepaired(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 2, func(seed uint64) {
		if err := runStickyBad(t, seed, true); err != nil {
			t.Fatal(err)
		}
	})
}

// Regression (seed 1343 of the slot run): under the repairs and whole-chunk traffic of the run's
// first seconds a member's lease grant reaches the primary late, and the lease margin its short
// window gives passes max_margin: the primary refuses reads until later grants narrow it, as it
// must, and the run took that refusal for a lost write instead of reading again, as a client does.
func TestAReadRefusedWhileTheReadLeaseLapsesIsReadAgain(t *testing.T) {
	t.Parallel()
	if err := runStickyBad(t, 1343, true); err != nil {
		t.Fatal(err)
	}
}

const stickyBlocks = 16

type stickyRun struct {
	c      *rcluster
	r      *core.Rand
	chs    []core.ChunkID
	pgs    []core.PGID
	oracle [][]byte
	// blocks is each chunk's blocks the run writes whole and checks: a whole chunk on slot disks.
	blocks uint16
}

func runStickyBad(t *testing.T, seed uint64, slots bool) error {
	const period = core.Tick(4_000_000)
	run := &stickyRun{r: core.NewRand(seed), blocks: stickyBlocks}
	if set := sim.DefaultSettings(); slots {
		set.PoolBytes, run.blocks = 64<<20, core.BlocksPerChunk
		run.c = newRClusterOnDisks(t, rtable(4, 2), sim.New(seed, set), scrubbing(period), slotSeedGeometry)
	} else {
		run.c = newRClusterWith(t, rtable(4, 2), sim.New(seed, set), scrubbing(period))
	}
	c := run.c
	for i := range uint32(8) {
		pg := core.PGID{Pool: testPool, Index: i % 4}
		run.chs, run.pgs = append(run.chs, chunkIn(pg, 4, i/4)), append(run.pgs, pg)
		run.oracle = append(run.oracle, bytes.Repeat([]byte{byte(i + 1)}, int(run.blocks)*core.BlockSize))
		c.writeWhole(pg, run.chs[i], 0, int(run.blocks), byte(i+1))
	}
	for range 24 {
		if err := run.write(); err != nil {
			return err
		}
	}
	disks := []int{0, 1, 2}
	run.r.Shuffle(3, func(i, j int) { disks[i], disks[j] = disks[j], disks[i] })
	type region struct {
		d           int
		first, last core.LBA
	}
	var regions []region
	for _, d := range disks[:2] {
		for range 1 + run.r.Below(3) {
			k := int(run.r.Below(uint64(len(run.chs))))
			b := run.r.Below(stickyBlocks)
			if run.blocks > stickyBlocks && run.r.Chance(1, 2) {
				b = run.r.Below(uint64(run.blocks))
			}
			e, ok := c.reps[d].Store().Index().Lookup(testPool, run.chs[k], uint16(b))
			if !ok || e.LBA == 0 {
				continue
			}
			effect := []sim.FaultEffect{sim.FailIO, sim.DamageRead}[run.r.Below(2)]
			first, last := badRegion(run.r, e)
			c.s.Node(uint32(d)).Disk(0).StickyBad(first, last, effect)
			regions = append(regions, region{d, first, last})
		}
	}
	for range 24 {
		var err error
		if run.r.Chance(1, 2) {
			err = run.write()
		} else {
			err = run.read()
		}
		if err != nil {
			return err
		}
	}
	c.runFor(3 * period)
	c.settle()
	for _, g := range regions {
		disk := c.s.Node(uint32(g.d)).Disk(0)
		for k, ch := range run.chs {
			for b := range run.blocks {
				if at := c.storedAt(g.d, ch, b); at >= g.first && at <= g.last && disk.StickyBadLeft(at, at) > 0 {
					return fmt.Errorf("disk %d still stores block %d of chunk %d in bad block %d", g.d+1, b, k, at)
				}
			}
		}
	}
	for k, ch := range run.chs {
		for d := range 3 {
			for b := range run.blocks {
				if got := c.diskBlock(d, ch, b); !bytes.Equal(got, run.oracle[k][int(b)*core.BlockSize:][:core.BlockSize]) {
					return fmt.Errorf("disk %d holds block %d of chunk %d other than acknowledged", d+1, b, k)
				}
			}
		}
		if err := run.read(k); err != nil {
			return err
		}
	}
	return c.usage()
}

// write writes a random range of the first stickyBlocks of a random chunk, whole blocks or in
// part, or on slot disks one write in 8 the whole chunk, and keeps it once acknowledged.
func (run *stickyRun) write() error {
	r := run.r
	k := int(r.Below(uint64(len(run.chs))))
	if run.blocks > stickyBlocks && r.Chance(1, 8) {
		return run.put(k, 0, pattern(r.Uint64(), core.ChunkSize))
	}
	off := uint32(r.Below(stickyBlocks * core.BlockSize))
	n := uint32(r.Range(1, uint64(min(stickyBlocks*core.BlockSize-off, 3*core.BlockSize))))
	if r.Chance(1, 2) {
		off -= off % core.BlockSize
		n = (n + core.BlockSize - 1) / core.BlockSize * core.BlockSize
		n = min(n, stickyBlocks*core.BlockSize-off)
	}
	return run.put(k, off, bytes.Repeat([]byte{byte(r.Range(1, 255))}, int(n)))
}

// put writes data at off of chunk k and keeps it once acknowledged.
func (run *stickyRun) put(k int, off uint32, data []byte) error {
	c := run.c
	w := c.write(run.pgs[k], run.chs[k], off, data)
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		return fmt.Errorf("a write of %d bytes at %d of chunk %d answered %+v", len(data), off, k, rp)
	}
	copy(run.oracle[k][off:], data)
	return nil
}

// read reads chunk ks[0], or a random one, whole and checks it holds what was acknowledged; a
// refused read it sends again every 200 ms, up to 20 times, as a client does.
func (run *stickyRun) read(ks ...int) error {
	c := run.c
	k := int(run.r.Below(uint64(len(run.chs))))
	if len(ks) > 0 {
		k = ks[0]
	}
	id := c.read(run.pgs[k], run.chs[k], 0, uint32(run.blocks)*core.BlockSize, c.primary(run.pgs[k]))
	c.until(id)
	for try := 0; c.reply(id).Status == StatusRefused && try < 20; try++ {
		c.runFor(200_000)
		id = c.read(run.pgs[k], run.chs[k], 0, uint32(run.blocks)*core.BlockSize, c.primary(run.pgs[k]))
		c.until(id)
	}
	if rp := c.reply(id); rp.Status != StatusOK {
		return fmt.Errorf("a read of chunk %d answered %+v", k, rp)
	}
	if got := c.cl.data[id]; len(got) < len(run.oracle[k]) || !bytes.Equal(got[:len(run.oracle[k])], run.oracle[k]) {
		return fmt.Errorf("a read of chunk %d answered other bytes than acknowledged", k)
	}
	return nil
}
