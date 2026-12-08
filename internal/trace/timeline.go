package trace

import (
	"cmp"
	"fmt"
	"slices"
)

// Placed is a node's recorder record at Wall, µs since the epoch, by the clock line before it.
type Placed struct {
	Wall   int64
	Node   uint32
	Record Record
}

// Recording is one node's recorder lines, oldest first.
type Recording struct {
	Node uint32
	Text []byte
}

// Merge places every record of each recording on the wall clock, as Scenario.Add does, and returns
// them oldest first, ties in the recordings' order. Clock lines are not events and are left out; a
// record before any clock line, or a line that does not parse, fails the merge.
func Merge(recs []Recording) ([]Placed, error) {
	var out []Placed
	for _, rec := range recs {
		var clock *Record
		text := rec.Text
		for line := 1; len(text) > 0; line++ {
			l, rest, ok := cut(text, '\n')
			if !ok {
				return nil, fmt.Errorf("node %d line %d: no newline", rec.Node, line)
			}
			text = rest
			r, err := Parse(l)
			switch {
			case err != nil:
				return nil, fmt.Errorf("node %d line %d: %w", rec.Node, line, err)
			case r.Name == OutClock:
				clock = &r
			case clock == nil:
				return nil, fmt.Errorf("node %d line %d: %w", rec.Node, line, errNoClock)
			default:
				out = append(out, Placed{Wall: wallOf(clock, &r), Node: rec.Node, Record: r})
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
