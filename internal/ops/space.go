package ops

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// SpaceOf is the log room of st, zero before its log opens.
func SpaceOf(st *chunkstore.Store) LogSpace {
	l := st.Log()
	if l == nil {
		return LogSpace{}
	}
	r := l.Space()
	s := LogSpace{FreeSegments: r.Free, ReserveSegments: r.Reserve, LentSegments: r.Lent, Stalled: r.Stalled,
		Persisting: uint32(st.Persisting()), DurableLSN: l.DurableLSN(), NamedLSN: l.NamedLSN(),
		FloorLSN: l.ReplayFloor(), NewestReplayLSN: l.NewestReplay(), Full: st.Full(), DecisionRoom: l.DecisionRoom()}
	for _, ln := range l.Lanes(nil) {
		s.Queued += uint32(ln.Queued)
	}
	switch {
	case r.Strict:
		s.Naming = "strict"
	case r.Naming != 0:
		s.Naming = "if room"
	}
	return s
}

// CleanerOf is st's log as its cleaner would judge it.
func CleanerOf(st *chunkstore.Store) InspectCleaner {
	c := InspectCleaner{Space: SpaceOf(st), Lanes: []CleanerLane{}, Why: []CleanerCount{}, Segments: []CleanerSegment{}}
	if st.Log() == nil {
		return c
	}
	for _, l := range st.Log().Lanes(nil) {
		c.Lanes = append(c.Lanes, CleanerLane{Lane: l.Name, Segment: l.Segment, RoomBlocks: l.RoomLeft})
	}
	for _, v := range st.CleanerView(nil) {
		c.Segments = append(c.Segments, CleanerSegment{Segment: v.Segment, State: v.State, Stream: v.Stream, Live: v.Live, Newest: v.Newest, Cost: v.Cost, Why: v.Why})
		if i := slices.IndexFunc(c.Why, func(w CleanerCount) bool { return w.Why == v.Why }); i >= 0 {
			c.Why[i].Segments++
		} else {
			c.Why = append(c.Why, CleanerCount{Why: v.Why, Segments: 1})
		}
	}
	return c
}
