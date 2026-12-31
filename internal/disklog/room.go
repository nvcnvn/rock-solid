package disklog

import (
	"fmt"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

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

// ordinaryBytes is the share of a record laid out as lay that the hold behind a checkpoint
// counts: none for a record of checkpoint items and rewrites alone, else its header blocks and every
// data block another entry's payload touches, so a block shared with a piece counts whole. Entry i is
// a rewrite (Item.Rewrite) if rewrites[i]; nil says that none is.
func ordinaryBytes(entries []Entry, rewrites []bool, lay Layout) uint64 {
	var blocks, blobOff, counted uint64
	ordinary := false
	for i := range entries {
		e := &entries[i]
		own := isCheckpointKind(e) || e.Kind == EntryCopy || rewrites != nil && rewrites[i]
		ordinary = ordinary || !own
		switch e.Kind {
		case EntryWrite:
			blocks += uint64(e.Count)
		case EntryBlob:
			lo, hi := blobOff/core.BlockSize, (blobOff+e.Length+core.BlockSize-1)/core.BlockSize
			blobOff += e.Length
			if !own && e.Length > 0 {
				blocks += hi - max(lo, counted)
				counted = hi
			}
		}
	}
	if !ordinary {
		return 0
	}
	return (uint64(lay.HeaderBlocks) + blocks) * core.BlockSize
}

// behind reports twice MaxReplayBytes of ordinary records, in flight or durable, after the
// newest manifest: ordinary items wait for a checkpoint, which bounds the memtables and Raft
// entries that replay must rebuild. The checkpoint's own records are left out, or one larger
// than the bound would hold ordinary items past every manifest, and so are rewrites, as
// CheckpointDue leaves them out: held for bytes that make none due, items would wait for ever.
func (l *Log) behind() bool {
	n := l.heldBytes
	for i := range l.count {
		n += l.round(i).ordinary
	}
	return n >= 2*l.cfg.MaxReplayBytes
}

// CheckpointDue reports whether no checkpoint is running and MaxReplayBytes follow the newest
// manifest, rewrites left out, or a doubt mark names durable an LSN past it (markState). A checkpoint
// has the replicas it lets compact write again what they keep, at most once each: were that to make
// the next one due, two replicas that keep a window's worth would write by turns without end.
func (l *Log) CheckpointDue() bool {
	return l.cp == nil && l.err == nil && (l.replayBytes >= l.cfg.MaxReplayBytes || l.manifest.LSN < l.marks.durable)
}

// CheckpointRetry reports whether a checkpoint begun now may end though nothing became durable since
// one failed: that one failed for room and a segment is free. Such a try waits for the disk, so it
// does not fail in the call that begins it.
func (l *Log) CheckpointRetry() bool { return l.cpNoSpace && l.freeCount() > 0 }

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
		EntryRecovered: "recovered", EntryImage: "image", EntryDropped: "dropped", EntryWriter: "writer", EntryResend: "resend", EntryAhead: "ahead", EntryStood: "stood"}
	if int(k) < len(names) && names[k] != "" {
		return names[k]
	}
	return fmt.Sprintf("kind %d", k)
}

func (l *Log) freeCount() uint32 {
	n := 0
	for _, w := range l.freeMap() {
		n += bits.OnesCount64(w)
	}
	return uint32(n)
}

// firstFree is the lowest free segment no TRIM is discarding, as a segment allocated again waits for
// one issued, so a late discard cannot erase its new records, and that needs no second look, nor,
// before the log is open, holds the mark of a round this start tells its owner of (Recovery.Headerless).
func (l *Log) firstFree() (uint32, bool) {
	for w, set := range l.freeMap() {
		if l.look.left != nil {
			set &^= l.look.left[w]
		}
		for ; set != 0; set &= set - 1 {
			if s := uint32(w*64 + bits.TrailingZeros64(set)); (len(l.trims.issued) == 0 || !l.trimmed(s)) && (l.opened || !slices.Contains(l.look.told, s)) {
				return s, true
			}
		}
	}
	return 0, false
}

// nextFree is firstFree for a caller that may open the segment: with none, the looks that are left begin, also before the log is open.
func (l *Log) nextFree() (uint32, bool) {
	s, ok := l.firstFree()
	l.look.want = l.look.want || !ok
	return s, ok
}

// place places a round of lane i, or says why it waits. A round appends to the lane's segment
// only once the round that opened it is durable, so a segment whose header never landed holds
// at most the one record written with it, the record recovery checks at block 1. Ordinary
// items wait while twice MaxReplayBytes follow the newest manifest, and never open a segment of
// the reserve but the lent ones: when none is free outside it, a lane rolling to name the newest
// manifest, once per manifest while the other lanes wait for that header, as does an item with no
// room, since the cleaner may free segments past it, or a PG's decision as the first lent, never more
// than the lentSegments the reserve counts for them until a segment is free outside it again. The
// checkpoint's and the merges' items may, and an ordinary lane never shares their segments.
func (l *Log) place(i int) (target, placement) {
	ln := &l.lanes[i]
	ordinary := ordinaryLane(i)
	if ordinary && l.behind() {
		if l.cpNoSpace {
			return target{}, placeNoRoom
		}
		return target{}, placeWait
	}
	var acc layoutAcc
	if err := acc.add(&ln.q.at(0).entry); err != nil {
		panic(fmt.Sprintf("disklog: queued entry no longer validates: %v", err))
	}
	lay, _ := acc.layout()
	c := ln.asm
	outside := l.freeCount() > l.reserve
	if outside {
		l.lent = 0
	}
	mayRoll := outside || l.lent < lentSegments && l.freeCount() > 0
	naming := ordinary && ln.names < l.naming && l.namedLSN < l.naming && (mayRoll || ln.names < l.mustName && l.namedLSN < l.mustName)
	if naming && !outside && l.namingRolled() {
		return target{}, placeWait
	}
	fromReserve := naming && mayRoll || ordinary && isDecisionKind(&ln.q.at(0).entry) && l.lent < lentDecisions
	if c.segment != 0 && uint64(l.sb.SegmentBlocks-c.next) >= lay.Blocks() && !naming {
		if ln.opened > l.durableLSN && !l.appendAnywhere {
			return target{}, placeWait
		}
		return target{lane: i, segment: c.segment, seq: c.seq, offset: c.next}, placeReady
	}
	next, may := l.firstFree, !ordinary || fromReserve || outside
	if may {
		next = l.nextFree
	}
	seg, ok := next()
	if !ok || !may {
		if !ok && (len(l.trims.issued) > 0 || may && l.look.left != nil) || ordinary && l.namingOnItsWay() {
			return target{}, placeWait
		}
		return target{}, placeNoRoom
	}
	return target{lane: i, segment: seg, seq: l.nextSeq, offset: 1, roll: true}, placeReady
}
