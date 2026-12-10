package chunkstore

import (
	"bytes"
	"cmp"
	"math"
	"slices"
	"strconv"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// StallScratch holds the arrays of Stalls between calls, so a pool within its fill margins, or
// outside them as at the last call, costs no allocation.
type StallScratch struct {
	pl placer
	tb targetBuf
	// buf holds this call's lines, each ending at its ends entry, and why each other disk's
	// refusal of the line's disk, ending at its whyEnds entry; last and lastEnds hold out's lines,
	// the answer last returned.
	buf, why, last          []byte
	ends, whyEnds, lastEnds []int
	notes                   []stallNote
	out                     []string
}

type stallNote struct {
	why string
	n   int
}

// maxStalls bounds the disks Stalls explains, so a leader's facts stay small on a pool far from
// balance.
const maxStalls = 8

// Stalls says why balance leaves disks of the pool in, whose PGs t holds, outside their fill
// margins at now, one line per such disk, up to maxStalls: its members against its target and
// margin, that it drains when its class is not the pool's, and for each other disk why no member
// moves between the two, as balance and move judge it: a destination down, taking no members, at
// its log reserve or at its margin's top, a source at its margin's bottom or with no up member, or
// per PG it holds, pinned, not recovered or moving, already on the destination, or the
// destination's failure domain full; "movable" counts the PGs the next table may move. Nil while
// every disk is within its margin; the last call's lines while they read the same.
func (s *StallScratch) Stalls(t *PoolTable, in *PoolInputs, now core.Tick) []string {
	pl := &s.pl
	*pl = placer{pool: in.Pool, now: now, disks: append(pl.disks[:0], in.Disks...), base: t.PGs, entries: t.PGs, load: zeroed(pl.load, len(in.Disks))}
	slices.SortFunc(pl.disks, func(a, b Disk) int { return cmp.Compare(a.ID, b.ID) })
	pl.target = in.Pool.targetsIn(&s.tb, pl.disks, now)
	for _, e := range t.PGs {
		for _, m := range e.Members {
			if k := pl.find(m.Disk); k >= 0 && !m.Leaving {
				pl.load[k]++
			}
		}
	}
	if pl.converged() {
		return nil
	}
	s.buf, s.ends = s.buf[:0], s.ends[:0]
	if i := slices.IndexFunc(pl.disks, func(d Disk) bool { return d.Blocks == 0 && !d.sheds(now) }); i >= 0 {
		s.buf = strconv.AppendUint(append(s.buf, "disk "...), uint64(pl.disks[i].ID), 10)
		s.buf = append(s.buf, "'s size is unknown, so only disks that shed their members are sources"...)
		s.ends = append(s.ends, len(s.buf))
		return s.answer()
	}
	for k, d := range pl.disks {
		t, n := pl.target[k], float64(pl.load[k])
		above := t == 0 && n > 0 || t > 0 && n > t+margin(t)
		if !above && (t == 0 || n >= t-margin(t)) {
			continue
		}
		if len(s.ends) == maxStalls {
			s.buf = append(s.buf, "more disks are outside their margins"...)
			s.ends = append(s.ends, len(s.buf))
			break
		}
		b := strconv.AppendUint(append(s.buf, "disk "...), uint64(d.ID), 10)
		b = strconv.AppendInt(append(b, " holds "...), int64(pl.load[k]), 10)
		b = strconv.AppendFloat(append(b, " members, target "...), t, 'f', 1, 64)
		b = strconv.AppendFloat(append(b, " ± "...), margin(t), 'f', 1, 64)
		if c := in.Pool.DiskClass; c != "" && d.Class != c {
			b = strconv.AppendQuote(append(b, ", draining as its class "...), d.Class)
			b = strconv.AppendQuote(append(b, " is not the pool's "...), c)
		}
		s.buf = b
		s.refusals(k, above)
		s.ends = append(s.ends, len(s.buf))
	}
	return s.answer()
}

// answer is the lines buf holds, those last returned if they read the same.
func (s *StallScratch) answer() []string {
	if slices.Equal(s.ends, s.lastEnds) && bytes.Equal(s.buf, s.last) {
		return s.out
	}
	s.last, s.lastEnds, s.out = append(s.last[:0], s.buf...), append(s.lastEnds[:0], s.ends...), make([]string, len(s.ends))
	from := 0
	for i, end := range s.ends {
		s.out[i], from = string(s.buf[from:end]), end
	}
	return s.out
}

// refusals appends to the line of disk k why no member moves between it and each other disk,
// to it when above, the disks refused alike listed together where the first of them falls.
func (s *StallScratch) refusals(k int, above bool) {
	pl := &s.pl
	s.why, s.whyEnds = s.why[:0], s.whyEnds[:0]
	for j := range pl.disks {
		switch {
		case j == k:
		case above:
			s.why = s.refusal(s.why, k, j)
		default:
			s.why = s.refusal(s.why, j, k)
		}
		s.whyEnds = append(s.whyEnds, len(s.why))
	}
	way := "; to disk"
	if !above {
		way = "; from disk"
	}
	for j := range pl.disks {
		w := s.whyOf(j)
		if j == k || s.refusedBefore(j) {
			continue
		}
		s.buf = append(s.buf, way...)
		if s.refusedAfter(j) {
			s.buf = append(s.buf, 's')
		}
		sep := " "
		for i := j; i < len(pl.disks); i++ {
			if bytes.Equal(s.whyOf(i), w) {
				s.buf = strconv.AppendUint(append(s.buf, sep...), uint64(pl.disks[i].ID), 10)
				sep = ", "
			}
		}
		s.buf = append(append(s.buf, ": "...), w...)
	}
}

// whyOf is why disk j refuses the line's disk, empty for that disk itself.
func (s *StallScratch) whyOf(j int) []byte {
	from := 0
	if j > 0 {
		from = s.whyEnds[j-1]
	}
	return s.why[from:s.whyEnds[j]]
}

// refusedBefore reports whether a disk before j is refused as j is.
func (s *StallScratch) refusedBefore(j int) bool {
	for i := range j {
		if bytes.Equal(s.whyOf(i), s.whyOf(j)) {
			return true
		}
	}
	return false
}

// refusedAfter reports whether a disk after j is refused as j is.
func (s *StallScratch) refusedAfter(j int) bool {
	for i := j + 1; i < len(s.whyEnds); i++ {
		if bytes.Equal(s.whyOf(i), s.whyOf(j)) {
			return true
		}
	}
	return false
}

// refusal appends to b why balance moves no member from disk src to disk dst, or "movable for N
// PGs".
func (s *StallScratch) refusal(b []byte, src, dst int) []byte {
	pl := &s.pl
	d := &pl.disks[dst]
	ts, ns := pl.target[src], float64(pl.load[src])
	td, nd := pl.target[dst], float64(pl.load[dst])
	srcAfter := math.Inf(1)
	if ts > 0 {
		srcAfter = (ns - 1) / ts
	}
	whole := pl.ratio(src) > 1 && (nd+1)/td < srcAfter-1e-9
	nearer := ns-1 >= ts-margin(ts) && nd+1 <= td+margin(td)
	switch {
	case d.Mark == MarkDown:
		return append(b, "destination down"...)
	case d.Mark != MarkUp:
		return append(b, "destination in maintenance"...)
	case td == 0:
		return append(b, "destination takes no members"...)
	case d.atReserve():
		return append(b, "destination at its log reserve"...)
	case ns == 0:
		return append(b, "source holds no members"...)
	case !whole && !nearer && nd+1 > td+margin(td):
		return append(b, "destination at its margin's top"...)
	case !whole && !nearer:
		return append(b, "source at its margin's bottom"...)
	}
	s.notes = s.notes[:0]
	id := pl.disks[src].ID
	for i := range pl.entries {
		e := &pl.entries[i]
		j := slices.Index(e.Members, Member{Disk: id, Mark: MarkUp})
		why := ""
		switch {
		case j < 0:
			continue
		case e.Pinned:
			why = "pinned"
		case !e.Recovered || e.leaving() >= 0:
			why = "not recovered or moving"
		case slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d.ID }):
			why = "already on the destination"
		case !pl.room(e, dst, j):
			why = "failure domain full"
		default:
			why = "movable"
		}
		if n := slices.IndexFunc(s.notes, func(o stallNote) bool { return o.why == why }); n >= 0 {
			s.notes[n].n++
		} else {
			s.notes = append(s.notes, stallNote{why, 1})
		}
	}
	if len(s.notes) == 0 {
		return append(b, "source holds no up member"...)
	}
	for i, o := range s.notes {
		if i > 0 {
			b = append(b, ", "...)
		}
		b = strconv.AppendInt(append(append(b, o.why...), " for "...), int64(o.n), 10)
		b = append(b, " PG"...)
		if o.n > 1 {
			b = append(b, 's')
		}
	}
	return b
}
