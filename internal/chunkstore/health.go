package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

type issuedIO struct {
	io core.IOID
	at core.Tick
}

// ErrorCount counts errors since the store opened, and when the last was.
type ErrorCount struct {
	N    uint32
	Last core.Tick
}

func (e *ErrorCount) add(now core.Tick) { e.N, e.Last = e.N+1, now }

// Errors are the store's read errors and checksum failures.
func (s *Store) Errors() (io, checksum ErrorCount) { return s.ioErrs, s.sumErrs }

// Oldest is the age at now of the oldest disk read, write or flush the store or its log issued that
// has not completed, 0 if none; trims are left out. It counts from the issue or from stood, the end
// of the loop's latest stop (core.Context.Stood), whichever is later: while the loop stood still it
// could not see a completion, so the stop is no disk's to answer for.
func (s *Store) Oldest(now, stood core.Tick) core.Tick {
	var age core.Tick
	if len(s.issued) > 0 {
		age = now - min(s.issued[0].at, now)
	}
	if s.log != nil {
		age = max(age, s.log.Oldest(now))
	}
	return min(age, now-min(stood, now))
}

func (s *Store) completed(io core.IOID) {
	if i := slices.IndexFunc(s.issued, func(x issuedIO) bool { return x.io == io }); i >= 0 {
		s.issued = slices.Delete(s.issued, i, i+1)
	}
}

// Recovered is the store's recovery rate in bytes a second over the last minute, and the rate of
// its last rebuild, 0 before one ran.
func (s *Store) Recovered(now core.Tick) (minute, last uint64) {
	return s.recovered.Minute(now), s.recovered.Last()
}

// Serving reports whether the store takes operations.
func (s *Store) Serving() bool { return s.phase == serving }

// Err is why the store stopped serving for good, or nil.
func (s *Store) Err() error { return s.err }

// stopFor is why a Failed or InDoubt event of the log stops the store, or nil: a write in doubt,
// or a failed write of the owner loop's Raft host (a hosted shard's round, or a removed shard's
// naming round), which the host cannot write again.
func (s *Store) stopFor(ev *disklog.Event) error {
	switch {
	case ev.Kind == disklog.InDoubt:
		return ErrInDoubt
	case s.raft != nil && slices.ContainsFunc(ev.Tickets, s.raft.Flying):
		return ev.Err
	}
	return nil
}

// Full reports a log with no room for a PG's decision, even in the reserve segment lent to
// decisions: a decision's persist failed for room, and the log has had no segment to open for one
// since. While it is full the store fails with NoSpace each write and persist that does not fit its open segment.
func (s *Store) Full() bool { return s.full }
