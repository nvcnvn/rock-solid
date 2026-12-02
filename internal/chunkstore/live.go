package chunkstore

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// mapGated maps a gated item, counting its blocks live again, as mapHeld does.
func (s *Store) mapGated(it *item) {
	s.unmappedLive(it, 1)
	s.mapHeld(it)
}

// mapHeld maps an item replay may hold again, gated or a member's of an interval at or past its
// PG's newest decision, and notes it against each segment whose records it took blocks from and
// each slot segment it emptied a chunk slot of.
func (s *Store) mapHeld(it *item) {
	n := len(s.ix.freed)
	s.mapItem(it)
	for _, c := range s.changes {
		if seg := uint64(c.Header) / uint64(s.sb.SegmentBlocks); c.Delta < 0 {
			s.overwrote[seg] = max(s.overwrote[seg], it.lsn)
		}
	}
	for _, slot := range s.ix.freed[n:] {
		seg := uint64(slot) / uint64(s.sb.SegmentBlocks)
		s.overwrote[seg] = max(s.overwrote[seg], it.lsn)
	}
}

// replayRemaps reports whether replay would map blocks in segment seg again: a write it holds,
// past the replay floor, took them out, or emptied a chunk slot there.
func (s *Store) replayRemaps(seg uint32) bool { return s.overwrote[seg] > s.log.ReplayFloor() }

// unmappedLive takes a gated item's blocks out of its segment's live count while the index does not map it (sign -1), or puts them back as it does (+1): the log counts a record's blocks live once durable.
func (s *Store) unmappedLive(it *item, sign int) {
	if it.entry.Kind != disklog.EntryWrite && it.entry.Kind != disklog.EntrySlot || it.entry.Count == 0 {
		return
	}
	if err := s.log.AddLive(uint32(uint64(it.lba)/uint64(s.sb.SegmentBlocks)), sign*int(it.entry.Count)); err != nil {
		panic("chunkstore: the usage table refused a gated item's count: " + err.Error())
	}
}

// reportLive hands the log's usage table the changes to record counts the index made.
func (s *Store) reportLive() {
	s.changes = s.ix.TakeChanges(s.changes[:0])
	for _, c := range s.changes {
		if err := s.log.AddLive(uint32(uint64(c.Header)/uint64(s.sb.SegmentBlocks)), int(c.Delta)); err != nil {
			panic("chunkstore: the usage table refused a record count change: " + err.Error())
		}
	}
}

// CheckUsage verifies that the log's usage table counts every block the index's records refer to.
func (s *Store) CheckUsage() error {
	if !s.Serving() {
		return nil
	}
	want := make([]uint32, s.sb.SegmentCount)
	s.ix.SegmentLive(s.sb.SegmentBlocks, want)
	for seg := uint32(1); seg < s.sb.SegmentCount; seg++ {
		switch u, stream := s.log.Usage(seg); {
		case want[seg] == 0 || u.State == disklog.SegmentSlot:
		case u.State == disklog.SegmentFree || stream == disklog.Meta:
			return fmt.Errorf("chunkstore: segment %d is free or metadata, and the index's records in it refer to %d blocks", seg, want[seg])
		// A chunk segment also counts its Raft blobs and the durable blocks of writes not mapped yet.
		case u.State == disklog.SegmentUsed && u.Live < want[seg]:
			return fmt.Errorf("chunkstore: segment %d counts %d live blocks, the index's records in it %d", seg, u.Live, want[seg])
		}
	}
	return nil
}
