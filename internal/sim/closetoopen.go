package sim

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Break is a read that breaks close-to-open and what it was checked against: the close it is held
// to, -1 if none, that close's handle ID, the first offset it covers and the writes a failed fsync
// before it excused, and the end of every close before the read's open.
type Break struct {
	Read, Close   int
	ID, End, From uint64
	Holes         [][2]uint64
}

// session is what one open of a file wrote: the ID of its words, the offset they are whole from, and the
// writes a sync since may still answer for, those a failed one lost being holes.
type session struct {
	ino      uint64
	open     core.Tick
	id, from uint64
	cut      bool
	writes   []int
	holes    [][2]uint64
}

// lose takes from ss the writes that failed, a sync of it, may have reported lost.
func (ss *session) lose(failed Op, ops []Op, excused func(failed, write Op) bool) {
	kept := ss.writes[:0]
	for _, w := range ss.writes {
		if excused != nil && !excused(failed, ops[w]) {
			kept = append(kept, w)
		} else {
			ss.holes = append(ss.holes, [2]uint64{ops[w].Input[1], ops[w].Input[1] + ops[w].Output[1]})
		}
	}
	if ss.writes = kept; len(kept) == 0 {
		ss.id, ss.from, ss.cut, ss.holes = 0, ^uint64(0), true, nil
	}
}

// Syncs reports whether op is a write that syncs (Process.WriteSynced) and returned.
func Syncs(op Op) bool { return op.Input[0]&0xff == FileWrite && op.Done && op.Output[3] == 1 }

// CloseToOpen checks file operations recorded as a Mount's processes record them for close-to-open
// consistency: a read in a handle opened after a close of a handle that wrote the file returns
// the bytes that close covers, none older. A close that failed promises nothing, and an fsync of
// its handle that failed excuses the writes before it that excused says it may have lost, every
// one if excused is nil: a write lost after it was acknowledged is reported once to each handle,
// at whichever comes first, so a clean close after that covers only the writes not excused. When
// it excuses them all, only reads from at or past the first write since are checked; otherwise a
// read overlapping an excused write breaks the rule for zeros only if its first zero lies outside
// the excused writes, and is not checked for older words. It returns the first read that breaks
// the rule, and false if none does. The histories it checks are written so that a read's words
// name what it saw: every 8-byte word a handle writes holds that handle's ID, which rises from one
// writing handle of a file to the next, above its offset/8 (id<<32 | offset/8); one handle writes
// a file at a time, over every byte the file holds, and reads are of whole words. So every word of
// a read below the end of the last close before its open is that close's or a later writer's, at
// its own offset, and a word past that end is a later writer's or still zero. An fsync that
// succeeds promises what a close does of the bytes its handle wrote so far, and is checked against
// the reads that lie within them; a write that synced promises it of its own bytes.
func CloseToOpen(ops []Op, excused func(failed, write Op) bool) (Break, bool) {
	type closed struct {
		at            core.Tick
		op            int
		id, end, from uint64
		holes         [][2]uint64
	}
	var sessions []session
	held := map[uint32]int{}
	closes := map[uint64][]closed{}
	syncs := map[uint64][]closed{}
	reads := map[int]int{}
	covers := func(i int, op Op, ss *session) closed {
		var end uint64
		for _, w := range ss.writes {
			end = max(end, ops[w].Input[1]+ops[w].Output[1])
		}
		return closed{op.Complete, i, ss.id, end, ss.from, slices.Clone(ss.holes)}
	}
	for i, op := range ops {
		s, ok := held[op.Client]
		switch op.Input[0] & 0xff {
		case FileOpen, FileCreate:
			if op.Done && op.Output[0] == 0 {
				held[op.Client] = len(sessions)
				sessions = append(sessions, session{ino: op.Output[1], open: op.Invoke})
			}
		case FileWrite:
			if ok && Syncs(op) && op.Output[0] != 0 {
				sessions[s].lose(op, ops, excused)
			}
			if ok && op.Done && op.Output[0] == 0 {
				sessions[s].id = op.Input[3] >> 32
				if sessions[s].cut {
					sessions[s].from = min(sessions[s].from, op.Input[1])
				}
				sessions[s].writes = append(sessions[s].writes, i)
				if Syncs(op) {
					syncs[sessions[s].ino] = append(syncs[sessions[s].ino], closed{op.Complete, i, sessions[s].id, op.Input[1] + op.Output[1], op.Input[1], nil})
				}
			}
		case FileFsync:
			if !ok || !op.Done {
				break
			}
			ss := &sessions[s]
			if op.Output[0] == 0 {
				if ss.id != 0 {
					syncs[ss.ino] = append(syncs[ss.ino], covers(i, op, ss))
				}
				break
			}
			ss.lose(op, ops, excused)
		case FileClose:
			if ok && op.Done && op.Output[0] == 0 && sessions[s].id != 0 {
				closes[sessions[s].ino] = append(closes[sessions[s].ino], covers(i, op, &sessions[s]))
			}
			delete(held, op.Client)
		case FileRead, FileMapRead:
			if ok {
				reads[i] = s
			}
		}
	}
	for i, op := range ops {
		s, ok := reads[i]
		if !ok || !op.Done || op.Output[0] != 0 {
			continue
		}
		b := Break{Read: i, Close: -1}
		for _, c := range closes[sessions[s].ino] {
			if c.at < sessions[s].open {
				if c.id > b.ID {
					b.Close, b.ID, b.From, b.Holes = c.op, c.id, c.from, c.holes
				}
				b.End = max(b.End, c.end)
			}
		}
		off, n, got, least, zero := op.Input[1], op.Input[2], op.Output[1], op.Output[2], op.Output[3]
		clean, lost := true, false
		for _, h := range b.Holes {
			clean = clean && (h[1] <= off || off+got <= h[0])
			lost = lost || h[0] <= zero && zero < h[1]
		}
		if b.End > off && got < min(n, b.End-off) || off >= b.From && got > 0 && (clean && least < max(b.ID, 1) || !lost && zero < min(off+got, b.End)) {
			return b, true
		}
		for _, c := range syncs[sessions[s].ino] {
			if c.at >= sessions[s].open || off < c.from || off+n > c.end || slices.ContainsFunc(c.holes, func(h [2]uint64) bool { return off < h[1] && h[0] < off+n }) {
				continue
			}
			if got < n || n > 0 && least < c.id {
				return Break{Read: i, Close: c.op, ID: c.id, End: c.end, From: c.from, Holes: c.holes}, true
			}
		}
	}
	return Break{}, false
}
