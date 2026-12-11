package sim

import (
	"slices"
	"testing"
)

// A slice keeps, from From to To inclusive, the steps that leave the inode at a named size, a
// write's end or a truncate's size alike, and the named nodes' steps on no file; it drops another
// inode's step at a named size, an unnamed node's crash and a step after To. A nil tape slices to
// nothing.
func TestASliceKeepsTheStepsItsFactsName(t *testing.T) {
	tp := NewTape(New(1, DefaultSettings()))
	tp.Steps = []Step{
		{At: 5, Inode: 7, Size: 100, Node: 0, What: "write before From"},
		{At: 10, Inode: 7, Size: 100, Node: 0, What: "write at From"},
		{At: 12, Inode: 7, Size: 60, Node: 1, What: "write to an unnamed size"},
		{At: 14, Inode: 8, Size: 40, Node: 1, What: "truncate of another inode"},
		{At: 15, Inode: 7, Size: 40, Node: 1, What: "truncate to the cut"},
		{At: 16, Node: 0, What: "writer's crash"},
		{At: 17, Node: 1, What: "other daemon's crash"},
		{At: 18, Inode: 7, Size: 100, Node: 1, What: "truncate to the grown size"},
		{At: 20, Node: 0, What: "writer's lapse at To"},
		{At: 21, Node: 0, What: "writer's take after To"},
	}
	var got []string
	for _, st := range tp.Slice(Facts{Inode: 7, Sizes: []uint64{100, 40}, Nodes: []int{0}, From: 10, To: 20}) {
		got = append(got, st.What)
	}
	if want := []string{"write at From", "truncate to the cut", "writer's crash", "truncate to the grown size", "writer's lapse at To"}; !slices.Equal(got, want) {
		t.Fatalf("the slice is %q, want %q", got, want)
	}
	var none *Tape
	if s := none.Slice(Facts{To: 1}); s != nil {
		t.Fatalf("a nil tape slices to %v", s)
	}
}
