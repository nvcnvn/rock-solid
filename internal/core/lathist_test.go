package core

import "testing"

// The primary reports each member's 99th-percentile acknowledgment latency from buckets of half an octave, at the bucket's lower bound.
func TestLatencyBuckets(t *testing.T) {
	prev := -1
	for v := Tick(0); v < 1<<20; v += 1 + v/64 {
		b := LatBucket(v)
		if b < prev || b >= LatBuckets || LatFloor(b) > v || v-LatFloor(b) > LatFloor(b)/2 {
			t.Fatalf("latency %d: bucket %d, floor %d, after %d", v, b, LatFloor(b), prev)
		}
		prev = b
	}
	if LatBucket(1<<40) != LatBuckets-1 {
		t.Fatal("a latency past the last bucket")
	}
	var m LatHist
	for i := range 1000 {
		took := Tick(100)
		if i%100 == 0 {
			took = 50_000
		}
		m.Add(took)
	}
	if got := m.P99(); got != LatFloor(LatBucket(100)) {
		t.Fatalf("p99 of 1000 with 10 slow: %d", got)
	}
	m.Add(50_000)
	if got := m.P99(); got != LatFloor(LatBucket(50_000)) {
		t.Fatalf("p99 of 1001 with 11 slow: %d", got)
	}
}
