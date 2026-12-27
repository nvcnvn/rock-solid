package sim

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// A slice keeps, from From to To inclusive, the steps that leave the inode at a named size, a
// write's end or a truncate's size alike, the named nodes' steps on no file and every step of a
// named group; it drops another inode's step at a named size, an unnamed node's crash and a step
// after To. A nil tape slices to
// nothing.
func TestASliceKeepsTheStepsItsFactsName(t *testing.T) {
	tp := NewTape(New(1, DefaultSettings()))
	tp.Steps = []Step{
		{At: 5, Inode: 7, Size: 100, Node: 0, What: "write before From"},
		{At: 10, Inode: 7, Size: 100, Node: 0, What: "write at From"},
		{At: 12, Inode: 7, Size: 60, Node: 1, What: "write to an unnamed size"},
		{At: 13, Inode: 9, Size: 3, Node: 2, What: "group's step"},
		{At: 14, Inode: 8, Size: 40, Node: 1, What: "truncate of another inode"},
		{At: 15, Inode: 7, Size: 40, Node: 1, What: "truncate to the cut"},
		{At: 16, Node: 0, What: "writer's crash"},
		{At: 17, Node: 1, What: "other daemon's crash"},
		{At: 18, Inode: 7, Size: 100, Node: 1, What: "truncate to the grown size"},
		{At: 20, Node: 0, What: "writer's lapse at To"},
		{At: 21, Node: 0, What: "writer's take after To"},
	}
	var got []string
	for _, st := range tp.Slice(Facts{Inode: 7, Sizes: []uint64{100, 40}, Nodes: []int{0}, Groups: []uint64{9}, From: 10, To: 20}) {
		got = append(got, st.What)
	}
	if want := []string{"write at From", "group's step", "truncate to the cut", "writer's crash", "truncate to the grown size", "writer's lapse at To"}; !slices.Equal(got, want) {
		t.Fatalf("the slice is %q, want %q", got, want)
	}
	var none *Tape
	if s := none.Slice(Facts{To: 1}); s != nil {
		t.Fatalf("a nil tape slices to %v", s)
	}
}

// A scheduler recording its faults on a tape notes a partition, a crash, a pause and a clock slew
// as steps of the nodes they befall.
func TestATapeRecordsTheSchedulersFaults(t *testing.T) {
	s := New(1, DefaultSettings())
	tp := NewTape(s)
	s.RecordFaults(tp)
	idle := func(n *Node) {
		n.Start(MachineFunc(func(_ *core.Context, _ *core.Event, out []core.Action) []core.Action { return out }), nil)
	}
	a, b := s.AddNode(DefaultClock, nil, idle), s.AddNode(DefaultClock, nil, idle)
	s.Partition(a.ID(), b.ID(), true)
	s.CrashRandom(a.ID())
	var got []string
	for _, st := range tp.Slice(Facts{Nodes: []int{int(a.ID())}, To: s.Time()}) {
		got = append(got, st.What)
	}
	if want := []string{"node 0 is cut off from node 1 (one way true)", "node 0 crashes"}; !slices.Equal(got, want) {
		t.Fatalf("the tape holds %q, want %q", got, want)
	}
	s.Pause(b.ID(), clock.PauseFrozen, 7, false)
	for i := 0; i < 40 && b.clock.Slew() == 0; i++ { // a third of the draws leave the daemon as it is
		s.clockFault(s.nodes[b.ID()])
	}
	got = got[:0]
	for _, st := range tp.Slice(Facts{Nodes: []int{int(b.ID())}, To: s.Time()}) {
		got = append(got, st.What)
	}
	if len(got) != 3 || got[1] != "node 1 stands still for 7 ticks, a pause with every clock frozen (messages to it lost false)" || !strings.HasPrefix(got[2], "node 1's time daemon slews CLOCK_BOOTTIME by ") {
		t.Fatalf("the tape holds %q, want the cut, the pause and the slew", got)
	}
}
