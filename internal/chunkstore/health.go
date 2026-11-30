package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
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

// Oldest is the age at now of the oldest disk read, write or flush the store or its log issued that has not completed, 0 if none; trims are left out.
func (s *Store) Oldest(now core.Tick) core.Tick {
	var age core.Tick
	if len(s.issued) > 0 {
		age = now - min(s.issued[0].at, now)
	}
	if s.log != nil {
		age = max(age, s.log.Oldest(now))
	}
	return age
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
