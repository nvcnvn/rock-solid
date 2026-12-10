package trace

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// Placed is a node's recorder record at Wall, µs since the epoch, by the clock line before it. A
// clock line is placed only for what it records: Restart marks one whose run differs from the
// clock line's before it, placed at its wall; one with stalled set is placed at the stand-still's
// start, its wall less stalled. Unknown is the name of a record this release does not know, whose
// Record holds its tick, loop and pass alone.
type Placed struct {
	Wall    int64
	Node    uint32
	Record  Record
	Restart bool
	Unknown string
}

// Recording is one node's recorder lines, oldest first.
type Recording struct {
	Node uint32
	Text []byte
}

// Merge places every record of each recording on the wall clock, as Scenario.Add does, and returns
// them oldest first, ties in the recordings' order. A record before any clock line, or a line that
// does not parse but for an unknown name or extra fields, fails the merge; a known name's extra
// fields are left out.
func Merge(recs []Recording) ([]Placed, error) {
	var out []Placed
	for _, rec := range recs {
		var clock *Record
		for line, text := 1, rec.Text; len(text) > 0; line++ {
			l, rest, ok := cut(text, '\n')
			if !ok {
				return nil, fmt.Errorf("node %d line %d: no newline", rec.Node, line)
			}
			text = rest
			r, err := Parse(l)
			var unknown *UnknownNameError
			switch {
			case err != nil && !errors.As(err, &unknown) && !errors.Is(err, ErrExtraFields):
				return nil, fmt.Errorf("node %d line %d: %w", rec.Node, line, err)
			case r.Name == OutClock:
				wall := int64(r.Fields[2])
				if clock != nil && clock.Fields[3] != r.Fields[3] {
					out = append(out, Placed{Wall: wall, Node: rec.Node, Record: r, Restart: true})
				}
				if r.Fields[4] > 0 {
					out = append(out, Placed{Wall: wall - int64(r.Fields[4]), Node: rec.Node, Record: r})
				}
				clock = &r
			case clock == nil:
				return nil, fmt.Errorf("node %d line %d: %w", rec.Node, line, errNoClock)
			default:
				p := Placed{Wall: wallOf(clock, &r), Node: rec.Node, Record: r}
				if unknown != nil {
					p.Unknown = unknown.Name
				}
				out = append(out, p)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Placed) int { return cmp.Compare(a.Wall, b.Wall) })
	return out, nil
}

// wallOf is r's wall-clock time in µs by clock, the clock line before it.
func wallOf(clock, r *Record) int64 {
	return int64(clock.Fields[2]) + int64(r.Tick) - int64(clock.Fields[0])
}
