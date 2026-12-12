package sim

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Tape records a run's calls and faults in the system's terms, each with the file and node it
// acts on, so a failing run can be cut down to the steps its failure names.
type Tape struct {
	now func() core.Tick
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
func NewTape(s *Scheduler) *Tape { return &Tape{now: s.Time} }

// NewTapeOn returns a tape recording at the times now gives, for a run with no scheduler.
func NewTapeOn(now func() core.Tick) *Tape { return &Tape{now: now} }

// RecordFaults has s record on t each node it crashes, restarts or pauses, each clock slew and
// rate step it draws, each message it drops at random or sends twice, and each partition and heal,
// every one a step of the node it befalls on no file: a message's, its receiver's.
func (s *Scheduler) RecordFaults(t *Tape) { s.faults = t }

// stopNames are the clock stops as a step names them.
var stopNames = [...]string{clock.Running: "run", clock.Suspend: "suspend", clock.PauseCounted: "pause every clock counts",
	clock.PauseFrozen: "pause with every clock frozen", clock.Restore: "restore", clock.HeldMigration: "held migration"}

// msgName is the trace's name of message type m.
func msgName(m uint64) string {
	r := trace.Record{Name: trace.EvDrop, Fields: [trace.MaxFields]uint64{0, m}}
	b := r.Append(nil)
	return string(b[bytes.LastIndex(b, []byte("msg="))+len("msg="):])
}

// Record adds a step of node's on inode ino, leaving it at size, unless t is nil.
func (t *Tape) Record(ino, size uint64, node int, format string, a ...any) {
	if t != nil {
		t.Steps = append(t.Steps, Step{At: t.now(), Inode: ino, Size: size, Node: node, What: fmt.Sprintf(format, a...)})
	}
}

// Facts are what a failure names: the inode, the sizes it names, the nodes it concerns, the
// groups whose every step it concerns (pseudo-inodes, such as a run's placement group), and the
// time from the step it starts at to the failure.
type Facts struct {
	Inode    uint64
	Sizes    []uint64
	Nodes    []int
	Groups   []uint64
	From, To core.Tick
}

// Slice is the steps from f.From to f.To that leave f.Inode at one of f.Sizes, that one of
// f.Nodes takes on no file, or that act on one of f.Groups; none on a nil tape.
func (t *Tape) Slice(f Facts) []Step {
	if t == nil {
		return nil
	}
	var kept []Step
	for _, st := range t.Steps {
		if st.At < f.From || st.At > f.To {
			continue
		}
		if st.Inode == f.Inode && slices.Contains(f.Sizes, st.Size) || st.Inode == 0 && slices.Contains(f.Nodes, st.Node) || st.Inode != 0 && slices.Contains(f.Groups, st.Inode) {
			kept = append(kept, st)
		}
	}
	return kept
}
