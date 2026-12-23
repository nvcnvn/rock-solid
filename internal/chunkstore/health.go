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

// Throughput is the bytes a second the store's reads and writes asked for over the last minute.
func (s *Store) Throughput(now core.Tick) (read, written uint64) {
	return s.read.Minute(now), s.wrote.Minute(now)
}

// Phase is what the store does: recovering its log up to its index, replaying the records past it,
// serving, draining its log's rounds in flight before an index rebuild recovers it again, or failed.
func (s *Store) Phase() string {
	switch {
	case s.phase == recovering && s.rec != nil && s.rec.Replaying():
		return "replaying"
	case s.phase == recovering:
		return "recovering"
	case s.phase == draining:
		return "draining"
	case s.phase == failed:
		return "failed"
	}
	return "serving"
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
// A store that kept refusing recovery copies for room is full too, though it logs decisions: a client write
// may wait on such a copy, and goes ahead on the PG's other members once the disk is marked down.
func (s *Store) Full() bool { return s.full || s.copies.full }

// CopyShort reports a Full store that only kept refusing recovery copies for room: its log has room for decisions.
func (s *Store) CopyShort() bool { return s.copies.full && !s.full }

// Erased is how many record headers past the durable end the store's recovery erased: none when
// the last stop cut no write short.
func (s *Store) Erased() int { return s.erased }

// Index is the store's chunk index: nil until recovery loads the manifest, partial until Serving.
func (s *Store) Index() *Index { return s.ix }

// Log is the store's disk log, nil while it recovers.
func (s *Store) Log() *disklog.Log { return s.log }

// watchRuns notes when the index went over the most runs it keeps as a checkpoint added a run, or
// a step of its own merges installed while it stays over: a merge's inputs count until its last
// step installs, so a long merge holds the index over while it works.
func (s *Store) watchRuns(now core.Tick, merged bool) {
	t := s.ix.Tree()
	switch {
	case t.Runs() <= t.MostRuns():
		s.overAt = 0
	case s.overAt == 0 || merged:
		s.overAt = now
	}
}

// IndexOver is the most runs its index keeps and how long it has held more than that with no step
// of its merges installed, 0 while it holds no more; both 0 while the store does not serve.
func (s *Store) IndexOver(now core.Tick) (most int, age core.Tick) {
	if s.unavailable() != nil {
		return 0, 0
	}
	if s.overAt != 0 {
		age = now - min(s.overAt, now)
	}
	return s.ix.Tree().MostRuns(), age
}
