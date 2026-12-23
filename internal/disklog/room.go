package disklog

import "fmt"

// Space is the log's room as operators read it: the segments free, the reserve included, the
// reserve, and the reserve segments ordinary lanes were lent since a segment was last free outside
// it; the manifest NameNewest or NameNewestIfRoom wants a durable segment header to name, 0 once
// one does, and Strict when NameNewest wants it, so that ordinary rounds stall for room rather than
// append unnamed; and whether items wait for room.
type Space struct {
	Free, Reserve, Lent uint32
	Naming              uint64
	Strict              bool
	Stalled             bool
}

// Space reports the log's room.
func (l *Log) Space() Space {
	stalled := l.Stalled()
	r := Space{Free: l.freeCount(), Reserve: l.reserve, Lent: l.lent, Stalled: stalled}
	if l.naming > l.namedLSN {
		r.Naming, r.Strict = l.naming, l.mustName > l.namedLSN
	}
	return r
}

// CheckpointRetry reports whether a checkpoint begun now may end though nothing became durable since
// one failed: that one failed for room and a segment is free, or for another cause, and items held
// behind it leave no round to wait for. Each such try waits for the disk, so none fails in the call
// that begins it.
func (l *Log) CheckpointRetry() bool {
	if l.cpNoSpace {
		return l.freeCount() > 0
	}
	return l.count == 0 && l.behind() && l.Queued() > 0
}

// LaneView is a lane as operators read it: its name, the segment it has open (0 for none) and
// the blocks left in it, the items queued on it, the kind of the first, and where that item
// stands: "ready" to go, waiting ("wait") on a header, a checkpoint or the replay window, or
// waiting for room ("no room"); "" with nothing queued.
type LaneView struct {
	Name      string
	Segment   uint32
	RoomLeft  uint32
	Queued    int
	Head      string
	Placement string
}

// Lanes appends a view of each lane to dst.
func (l *Log) Lanes(dst []LaneView) []LaneView {
	for i := range l.lanes {
		ln := &l.lanes[i]
		v := LaneView{Name: laneName(i), Segment: ln.asm.segment, Queued: ln.q.len()}
		if ln.asm.segment != 0 {
			v.RoomLeft = l.sb.SegmentBlocks - ln.asm.next
		}
		if v.Queued > 0 {
			v.Head = entryName(ln.q.at(0).entry.Kind)
			_, p := l.place(i)
			v.Placement = [...]string{placeReady: "ready", placeWait: "wait", placeNoRoom: "no room"}[p]
		}
		dst = append(dst, v)
	}
	return dst
}

func laneName(i int) string {
	if i >= laneMeta+1 {
		return fmt.Sprintf("merge %d", i-laneMeta)
	}
	return [...]string{laneHot: "hot", laneSlot: "slot", laneCold: "cold", laneClean: "clean", laneMeta: "checkpoint"}[i]
}

func entryName(k EntryKind) string {
	names := [...]string{EntryWrite: "write", EntryPunch: "punch", EntryFreeze: "freeze", EntryBlob: "blob",
		EntrySlot: "slot", EntryCopy: "copy", EntryMissing: "missing", EntryDecision: "decision",
		EntryRecovered: "recovered", EntryImage: "image", EntryDropped: "dropped", EntryWriter: "writer", EntryResend: "resend", EntryAhead: "ahead"}
	if int(k) < len(names) && names[k] != "" {
		return names[k]
	}
	return fmt.Sprintf("kind %d", k)
}
