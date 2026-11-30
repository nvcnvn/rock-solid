package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func TestRateMeter(t *testing.T) {
	var m RateMeter
	if m.Minute(0) != 0 || m.Last() != 0 {
		t.Fatal("a new meter measures a rate")
	}
	for s := core.Tick(1); s <= 30; s++ {
		m.Add(core1s*s, 6_000)
	}
	if got := m.Minute(30 * core1s); got != 3_000 {
		t.Fatalf("30 s at 6000 B/s over a minute: %d", got)
	}
	if got := m.Last(); got != 6_206 {
		t.Fatalf("the run's rate: %d", got)
	}
	if got := m.Minute(200 * core1s); got != 0 || m.Last() != 6_206 {
		t.Fatalf("a minute after: %d, last %d", got, m.Last())
	}
	m.Add(300*core1s, 1)
	if m.Last() != 6_206 {
		t.Fatalf("a new run shorter than a bucket changed the last rate: %d", m.Last())
	}
}

const core1s = core.Tick(1_000_000)
