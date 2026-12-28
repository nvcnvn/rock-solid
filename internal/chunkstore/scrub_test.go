package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func scrubbing(period core.Tick) func(*Config) {
	return func(cfg *Config) { cfg.ScrubPeriod = period }
}

// Rot in a block no client reads, on a member, is found and repaired within a period.
func TestTheScrubRepairsRotNobodyReads(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(20_000_000))
	var chs []core.ChunkID
	for n := range uint32(6) {
		ch := chunkIn(pg0, 4, n)
		c.writeWhole(pg0, ch, 0, 8, byte(n+1))
		chs = append(chs, ch)
	}
	m := (c.primary(pg0) + 1) % 3
	bad := c.rotAt(m, chs[3], 5, 0)
	c.runFor(25_000_000)
	st := c.reps[m].Store()
	if at := c.storedAt(m, chs[3], 5); at == bad || at == 0 {
		t.Fatalf("the rotten block is still stored at %d; scrub %+v, repair %+v", at, st.ScrubStats(), st.RepairStats())
	}
	if got := c.diskBlock(m, chs[3], 5); !bytes.Equal(got, bytes.Repeat([]byte{4}, core.BlockSize)) {
		t.Fatalf("the repaired block holds % x...", got[:8])
	}
	if sc := st.ScrubStats(); sc.Passes == 0 || st.RepairStats().Repaired != 1 {
		t.Fatalf("scrub %+v, repair %+v", sc, st.RepairStats())
	}
}

// The scrub reads its live blocks over the period, a chunk at a time, never far ahead.
func TestTheScrubKeepsItsRate(t *testing.T) {
	t.Parallel()
	const period = core.Tick(400_000_000)
	set := sim.DefaultSettings()
	set.StaleDen = 0 // a stale ScrubTimer earns the scrub one tick more
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, set), scrubbing(period))
	for n := range uint32(40) {
		c.writeWhole(pg0, chunkIn(pg0, 4, n), 0, 64, byte(n+1))
	}
	st := c.reps[0].Store()
	start := st.ScrubStats()
	const ran = core.Tick(280_000_000) // long enough for a tenth of its reads to be more than the chunk it may be ahead
	c.runFor(ran)
	end := st.ScrubStats()
	read := end.Blocks - start.Blocks
	if end.Passes != start.Passes {
		t.Fatalf("a pass ended within seven tenths of the period: %+v to %+v", start, end)
	}
	want := st.Log().LiveBlocks() * uint64(ran) / uint64(period)
	if read+64 < want || read > want+64 {
		t.Fatalf("read %d blocks in seven tenths of the period, want about %d", read, want)
	}
}

// Rot in a block only a snapshot's frozen map still holds, overwritten since, is found and
// repaired within a period from the members' frozen maps.
func TestTheScrubRepairsABlockOnlyASnapshotHolds(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(20_000_000))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 8, 4)
	w := c.update(c.pgFields(pg0), ch, 5*core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize), 0, func(u *Update) { u.Snapshot = 1 })
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write after the snapshot answered %+v", rp)
	}
	m := (c.primary(pg0) + 1) % 3
	st := c.reps[m].Store()
	frozen, ok := st.Index().FrozenAt(testPool, ch, 1)
	if !ok || frozen == 0 {
		t.Fatalf("no frozen map for the snapshot: %d %v", frozen, ok)
	}
	old, _ := st.Index().lookup(testPool, ch, frozen, 5)
	if live, _ := st.Index().Lookup(testPool, ch, 5); old.LBA == 0 || live.BlockLBA(5) == old.BlockLBA(5) {
		t.Fatalf("block 5 is not overwritten since the snapshot: frozen %+v, live %+v", old, live)
	}
	bad := old.BlockLBA(5)
	c.s.Node(uint32(m)).Disk(0).FlipBit(bad, 100, 1)
	c.runFor(25_000_000)
	e, _ := st.Index().lookup(testPool, ch, frozen, 5)
	if at := e.BlockLBA(5); at == bad || e.LBA == 0 {
		t.Fatalf("the snapshot's rotten block is still stored at %d; scrub %+v, repair %+v", at, st.ScrubStats(), st.RepairStats())
	}
	if got := c.s.Node(uint32(m)).Disk(0).Read(e.BlockLBA(5), 1); !bytes.Equal(got, bytes.Repeat([]byte{4}, core.BlockSize)) {
		t.Fatalf("the repaired block holds % x...", got[:8])
	}
	if sc := st.ScrubStats(); sc.Passes == 0 || st.RepairStats().Repaired != 1 || len(st.Unrepaired()) != 0 {
		t.Fatalf("scrub %+v, repair %+v, unrepaired %+v", sc, st.RepairStats(), st.Unrepaired())
	}
	if err := st.Index().Check(); err != nil {
		t.Fatal(err)
	}
}

// A disk whose data shrinks to a few blocks after its scrub read a whole chunk still scrubs what is left once a period.
func TestTheScrubGoesOnOnceMostOfItsDataIsGone(t *testing.T) {
	t.Parallel()
	const period = core.Tick(2_000_000)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, core.BlocksPerChunk, 1)
	m := (c.primary(pg0) + 1) % 3
	st := c.reps[m].Store()
	for read := st.ScrubStats().Passes; st.ScrubStats().Passes < read+2 || st.scrub.credit > -core.BlocksPerChunk/2*int64(period); {
		c.runFor(period / 100)
	}
	w := c.update(c.pgFields(pg0), ch, core.BlockSize, nil, (core.BlocksPerChunk-1)*core.BlockSize, nil)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the punch answered %+v", rp)
	}
	bad := c.rotAt(m, ch, 0, 0)
	c.runFor(3 * period)
	if at := c.storedAt(m, ch, 0); at == bad || at == 0 {
		t.Fatalf("the rotten block is still stored at %d after three periods; scrub %+v, credit %d, live %d", at, st.ScrubStats(), st.scrub.credit, st.log.LiveBlocks())
	}
}

// Live blocks times scrub_period passes 2^63 from 58 GiB of live data on at the default week. The run holds four chunks and a period as much
// longer, so the product is that of a disk of some 80 GiB: in 200 seconds, far below a period, the scrub reads one chunk, not one a second.
func TestTheScrubKeepsItsPaceOnADiskOfMoreThan58GiB(t *testing.T) {
	t.Parallel()
	const live = 80 << 30 / core.BlockSize
	period := DefaultScrubPeriod * live / (4 * core.BlocksPerChunk)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	for i := range uint32(4) {
		c.writeWhole(pg0, chunkIn(pg0, 4, i), 0, core.BlocksPerChunk, 1)
	}
	st := c.reps[c.primary(pg0)].Store()
	c.runFor(200_000_000)
	if s := st.ScrubStats(); s.Passes > 0 {
		t.Fatalf("%d live blocks, a period of %d s: the scrub went over the whole disk %d times in 200 s", st.log.LiveBlocks(), period/1_000_000, s.Passes)
	}
}
