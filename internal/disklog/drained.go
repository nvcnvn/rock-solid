package disklog

// drainedTickets is what FailStalled failed for want of room since TakeDrained last took it, kept
// once KeepDrained asked.
type drainedTickets struct {
	keep bool
	t    []Ticket
}

// KeepDrained has the log keep, or stop keeping and forget, the tickets FailStalled fails with
// ErrNoSpace for TakeDrained: a round driver submits records the store's stall fails in the
// store's own output, which the driver never reads.
func (l *Log) KeepDrained(keep bool) {
	l.drained.keep = keep
	if !keep {
		l.drained.t = l.drained.t[:0]
	}
}

// TakeDrained appends to dst the tickets FailStalled failed with ErrNoSpace since the last call,
// kept once KeepDrained asked, and forgets them.
func (l *Log) TakeDrained(dst []Ticket) []Ticket {
	dst = append(dst, l.drained.t...)
	l.drained.t = l.drained.t[:0]
	return dst
}

// failDrained reports the tickets out holds from ts on failed with ErrNoSpace, and keeps them
// when asked.
func (l *Log) failDrained(out *Output, ts int) {
	if l.drained.keep {
		l.drained.t = append(l.drained.t, out.tickets[ts:]...)
	}
	out.emitTickets(Failed, ErrNoSpace, ts)
}
