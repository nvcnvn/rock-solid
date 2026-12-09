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
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	for n := range uint32(40) {
		c.writeWhole(pg0, chunkIn(pg0, 4, n), 0, 64, byte(n+1))
	}
	st := c.reps[0].Store()
	start := st.ScrubStats()
	const ran = core.Tick(100_000_000)
	c.runFor(ran)
	end := st.ScrubStats()
	read := end.Blocks - start.Blocks
	if end.Passes != start.Passes {
		t.Fatalf("a pass ended within a quarter period: %+v to %+v", start, end)
	}
	want := st.Log().LiveBlocks() * uint64(ran) / uint64(period)
	if read+64 < want || read > want+2*64 {
		t.Fatalf("read %d blocks in a quarter period, want about %d", read, want)
	}
}
