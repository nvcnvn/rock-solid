package chunkstore

import "github.com/nvcnvn/rock-solid/internal/core"

const (
	rateBucket = core.Tick(10_000_000)
	rateWindow = 6 * rateBucket
)

// RateMeter counts bytes over the last minute in 10 s buckets, and over its current run: the
// bytes since a gap of a minute with none. A run's rate is its bytes over its span, once that is a
// bucket long.
type RateMeter struct {
	bytes    [6]uint64
	at       [6]core.Tick
	runStart core.Tick
	runLast  core.Tick
	runBytes uint64
	last     uint64
}

// Add counts n bytes at now.
func (m *RateMeter) Add(now core.Tick, n uint64) {
	b := now / rateBucket
	i := b % 6
	if m.at[i] != b {
		m.at[i], m.bytes[i] = b, 0
	}
	m.bytes[i] += n
	if m.runBytes == 0 || now-m.runLast > rateWindow {
		m.runStart, m.runBytes = now, 0
	}
	m.runLast, m.runBytes = now, m.runBytes+n
	if span := now - m.runStart; span >= rateBucket {
		m.last = m.runBytes * 1_000_000 / uint64(span)
	}
}

// Minute is the bytes a second counted over the minute before now.
func (m *RateMeter) Minute(now core.Tick) uint64 {
	var sum uint64
	for i, b := range m.at {
		if now/rateBucket-b < 6 {
			sum += m.bytes[i]
		}
	}
	return sum / uint64(rateWindow/1_000_000)
}

// Last is the rate of the newest run a bucket long or more, 0 before one.
func (m *RateMeter) Last() uint64 { return m.last }
