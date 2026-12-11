package sim

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Tape records a run's calls and faults in the system's terms, each with the file and node it
// acts on, so a failing run can be cut down to the steps its failure names.
type Tape struct {
	s *Scheduler
	// Steps is the steps recorded, in order.
	Steps []Step
}

// Step is a step a tape recorded: when, the inode it acts on (0 for a step on no file) and the
// size it reaches: a write's end, a truncate's size; the node or daemon that takes it, and what it
// did.
type Step struct {
	At          core.Tick
	Inode, Size uint64
	Node        int
	What        string
}

// NewTape returns a tape recording on s's time.
func NewTape(s *Scheduler) *Tape { return &Tape{s: s} }

// Record adds a step of node's on inode ino, leaving it at size, unless t is nil.
func (t *Tape) Record(ino, size uint64, node int, format string, a ...any) {
	if t != nil {
		t.Steps = append(t.Steps, Step{At: t.s.Time(), Inode: ino, Size: size, Node: node, What: fmt.Sprintf(format, a...)})
	}
}

// Facts are what a failure names: the inode, the sizes it names, the nodes it concerns, and the
// time from the step it starts at to the failure.
type Facts struct {
	Inode    uint64
	Sizes    []uint64
	Nodes    []int
	From, To core.Tick
}

// Slice is the steps from f.From to f.To that leave f.Inode at one of f.Sizes, or that one of
// f.Nodes takes on no file; none on a nil tape.
func (t *Tape) Slice(f Facts) []Step {
	if t == nil {
		return nil
	}
	var kept []Step
	for _, st := range t.Steps {
		if st.At < f.From || st.At > f.To {
			continue
		}
		if st.Inode == f.Inode && slices.Contains(f.Sizes, st.Size) || st.Inode == 0 && slices.Contains(f.Nodes, st.Node) {
			kept = append(kept, st)
		}
	}
	return kept
}
