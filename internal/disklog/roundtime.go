package disklog

import "github.com/nvcnvn/rock-solid/internal/core"

// RoundWindow is how long a durable round's time counts toward SlowestRound: at least this, less than twice it.
const RoundWindow core.Tick = 60e6

// roundTimes is the longest a round took to become durable in the window starting at from, and in the one before it.
type roundTimes struct{ from, cur, prev core.Tick }

func (t *roundTimes) roll(now core.Tick) {
	switch d := now - min(t.from, now); {
	case d >= 2*RoundWindow:
		*t = roundTimes{from: now}
	case d >= RoundWindow:
		*t = roundTimes{from: t.from + RoundWindow, prev: t.cur}
	}
}

func (t *roundTimes) note(now, took core.Tick) {
	t.roll(now)
	t.cur = max(t.cur, took)
}

// SlowestRound is the longest a round took to become durable, from its write or, sent after the
// write was done, its flush, over at least the last RoundWindow; or Oldest(now) if longer. Each
// counts from stood, the end of the loop's latest stop (core.Context.Stood), if later: while the
// loop stood still it could not see a completion, so the stop is no disk's to answer for.
func (l *Log) SlowestRound(now, stood core.Tick) core.Tick {
	l.slow.roll(now)
	return max(l.slow.cur, l.slow.prev, min(l.Oldest(now), now-min(stood, now)))
}

// Oldest is the age at now of the oldest write, flush or second look the log issued that has not completed, 0
// if none; trims and the header writes that stand for a slot's trim are left out.
func (l *Log) Oldest(now core.Tick) core.Tick {
	at, ok := l.formatAt, l.phase != formatDone && l.phase != formatTrim
	for i := range l.count {
		if r := l.round(i); !ok || r.at < at {
			at, ok = r.at, true
		}
	}
	for _, f := range l.stale {
		if !ok || f.at < at {
			at, ok = f.at, true
		}
	}
	for i := range l.look.reads {
		if r := &l.look.reads[i]; r.seg != 0 && (!ok || r.at < at) {
			at, ok = r.at, true
		}
	}
	if !ok {
		return 0
	}
	return now - min(at, now)
}

// FormatIdle is how long at now a format under way has waited since the last of its writes, trims and flushes completed, 0
// once it is done. It counts from stood, the end of the loop's latest stop, if that is later.
func (l *Log) FormatIdle(now, stood core.Tick) core.Tick {
	if l.phase == formatDone {
		return 0
	}
	return now - min(max(l.formatAt, stood), now)
}
