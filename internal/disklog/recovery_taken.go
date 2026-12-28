package disklog

import (
	"cmp"
	"slices"
)

// TakenDecision is the peering decisions of a record that recovery drops past the end of the log though its header reads, or
// that an earlier recovery dropped so: the record's missing-list entries and decision markers, and the newest LSN durable when
// it went out. The disk may have told a primary of them before the record rotted, so the owner takes them as persisted. That is
// safe where the record never landed whole too: the disk told nobody, as one that goes down before its answer leaves.
type TakenDecision struct {
	Durable uint64
	Entries []Entry
}

type takenRecord struct {
	TakenDecision
	lsn  uint64
	mark bool
}

// takes reports whether record h holds a decision the owner takes. A log starts a marker's round with no other in flight
// (decisionNext), so every list entry of it lies in this record or in a durable one.
func (r *Recovery) takes(h *RecordHeader) bool {
	return !r.cfg.Plants.DecisionDropped && (h.Record.LSN == h.Record.Durable+1 || r.cfg.Plants.DecisionUnlisted) &&
		slices.ContainsFunc(h.Entries, func(e Entry) bool { return e.Kind == EntryDecision })
}

func (r *Recovery) noteTaken(h *RecordHeader, mark bool) {
	if !r.takes(h) {
		return
	}
	t := takenRecord{TakenDecision{Durable: h.Record.Durable}, h.Record.LSN, mark}
	for _, e := range h.Entries {
		if isDecisionKind(&e) && e.Kind != EntryDropped {
			t.Entries = append(t.Entries, e)
		}
	}
	r.taken = append(r.taken, t)
}

// Taken hands over, once each and oldest first, the decisions of dropped records that went out with an LSN before lsn durable. The owner takes
// them as persisted before it applies the record replayed at lsn, as an earlier start did, and once replay ended all that are left. One of a
// record that a later header vouched for is not among them: that record is lost, and those after it may rest on it.
func (r *Recovery) Taken(lsn uint64) []TakenDecision {
	var ts []TakenDecision
	r.taken = slices.DeleteFunc(r.taken, func(t takenRecord) bool {
		if t.Durable >= lsn {
			return false
		}
		if !r.isLost(t.lsn) && (t.mark || t.lsn > r.durable) {
			ts = append(ts, t.TakenDecision)
		}
		return true
	})
	slices.SortStableFunc(ts, func(a, b TakenDecision) int { return cmp.Compare(a.Durable, b.Durable) }) // Two of one LSN keep their lane's order.
	return ts
}

// decisionNext reports a PG's decision marker as the next item of the hot lane. It waits for every round in flight: a restart
// that finds its record damaged then knows that the decision's list, which may lie in earlier records, is whole.
func (l *Log) decisionNext() bool {
	q := &l.lanes[laneHot].q
	return !l.cfg.Plants.DecisionUnlisted && q.len() > 0 && q.at(0).entry.Kind == EntryDecision
}
