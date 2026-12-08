package core

import "math/bits"

// LatBuckets is a latency histogram's buckets: 2 per octave of microseconds, up to 2^34.
const LatBuckets = 68

// LatHist is N latencies by bucket.
type LatHist struct {
	N    uint32
	Hist [LatBuckets]uint32
}

// Add counts a latency of t.
func (m *LatHist) Add(t Tick) {
	m.N++
	m.Hist[LatBucket(t)]++
}

// LatBucket is the bucket a latency of t falls in.
func LatBucket(t Tick) int {
	v := uint64(min(t, 1<<34-1))
	if v < 4 {
		return int(v)
	}
	e := bits.Len64(v) - 2
	return e*2 + int(v>>e)
}

// LatFloor is bucket i's lower bound.
func LatFloor(i int) Tick {
	if i < 4 {
		return Tick(i)
	}
	return Tick(uint64(i%2+2) << (i/2 - 1))
}

// P99 is the lower bound of the bucket holding the 99th percentile.
func (m *LatHist) P99() Tick {
	rank := (99*uint64(m.N) + 99) / 100
	var sum uint64
	for i, c := range m.Hist {
		if sum += uint64(c); sum >= rank {
			return LatFloor(i)
		}
	}
	return LatFloor(LatBuckets - 1)
}
