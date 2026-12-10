package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// SegmentView is a segment that is not free as the cleaner judges it: its state, stream, live
// blocks, counting those of the durable gated writes not mapped yet (after a restart, every write
// of a decided PG past the last checkpoint, which the store counted live before it stopped), and
// its newest record's LSN, what copying or rewriting it would cost once that is known, and
// Why, "candidate" for a segment the next pass may take, else what keeps it, one of the why*
// constants or "open" (a lane's), "slot", "quarantined", "no manifest named yet" (no durable
// segment header names one, so nothing is cleanable) and "past the replay floor" (Newest above
// Log.ReplayFloor).
type SegmentView struct {
	Segment uint32
	State   string
	Stream  string
	Live    uint32
	Newest  uint64
	Cost    uint64
	Why     string
}

// CleanerView appends each segment that is not free to dst, as the cleaner's next pass would judge it.
func (s *Store) CleanerView(dst []SegmentView) []SegmentView {
	if s.log == nil {
		return dst
	}
	var open []uint32
	for _, l := range s.log.Lanes(nil) {
		open = append(open, l.Segment)
	}
	room, floor := s.log.CleanerRoom(), s.log.ReplayFloor()
	gated := s.unmappedBlocks()
	for seg := uint32(1); seg < s.sb.Geometry.SegmentCount; seg++ {
		u, stream := s.log.Usage(seg)
		if u.State == disklog.SegmentFree {
			continue
		}
		v := SegmentView{Segment: seg, State: [...]string{disklog.SegmentUsed: "used", disklog.SegmentQuarantined: "quarantined",
			disklog.SegmentSlot: "slot"}[u.State], Stream: [...]string{disklog.Hot: "hot", disklog.Cold: "cold", disklog.Meta: "meta"}[stream],
			Live: u.Live + gated[seg], Newest: u.Newest}
		v.Why, v.Cost, _ = s.judge(seg, room)
		if v.Why == whyNotCleanable {
			switch {
			case slices.Contains(open, seg):
				v.Why = "open"
			case s.log.Held(seg):
				v.Why = whyHeld
			case u.State != disklog.SegmentUsed:
				v.Why = v.State
			case s.log.NamedLSN() == 0:
				v.Why = "no manifest named yet"
			case u.Newest > floor:
				v.Why = "past the replay floor"
			}
		}
		dst = append(dst, v)
	}
	return dst
}

// unmappedBlocks is each segment's blocks of durable gated writes not mapped yet, which
// unmappedLive keeps out of the log's live counts.
func (s *Store) unmappedBlocks() []uint32 {
	n := make([]uint32, s.sb.SegmentCount)
	for i := range s.ops {
		if o := &s.ops[i]; o.kind != 0 && o.req.Gated && !o.mapped && !o.dropped && o.err == nil {
			for j := range o.items {
				if it := &o.items[j]; it.state == itemDurable && (it.entry.Kind == disklog.EntryWrite || it.entry.Kind == disklog.EntrySlot) {
					n[uint64(it.lba)/uint64(s.sb.SegmentBlocks)] += uint32(it.entry.Count)
				}
			}
		}
	}
	return n
}

// SlotsReleasing is how many chunk slots the index emptied that the store has not given back to
// the log yet: they wait for the replay floor, a read or a gated write holding them.
func (s *Store) SlotsReleasing() int { return len(s.freed) }

// Persisting is how many missing lists the store is persisting, whose records are not yet durable.
func (s *Store) Persisting() int { return len(s.persists) }
