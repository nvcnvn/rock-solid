package trace

import (
	"errors"
	"slices"
	"testing"
)

// Events from three nodes merge in wall-clock order by each node's clock lines, though their
// boot times differ, and a node that restarted is placed by its new clock line.
func TestTimelineMerge(t *testing.T) {
	const wall = 1764410000000000
	recs := []Recording{
		{1, []byte("1000 65535 output pass=0 Clock boot=1000 raw=1000 wall=1764410000000000 run=7 stalled=0\n" +
			"1500 2 event pass=1 Resumed\n" +
			"9000 2 event pass=2 Resumed\n")},
		{2, []byte("50000 65535 output pass=0 Clock boot=50000 raw=50000 wall=1764410000000100 run=3 stalled=0\n" +
			"50700 2 event pass=1 Resumed\n" +
			"20 65535 output pass=0 Clock boot=20 raw=20 wall=1764410000004000 run=4 stalled=0\n" +
			"30 2 event pass=1 Resumed\n")},
		{3, []byte("7 65535 output pass=0 Clock boot=7 raw=7 wall=1764410000000600 run=1 stalled=0\n" +
			"107 2 event pass=1 Resumed\n")},
	}
	got, err := Merge(recs)
	if err != nil {
		t.Fatal(err)
	}
	var order []int64
	var nodes []uint32
	for _, p := range got {
		order, nodes = append(order, p.Wall-wall), append(nodes, p.Node)
	}
	if !slices.Equal(order, []int64{500, 700, 800, 4010, 8000}) || !slices.Equal(nodes, []uint32{1, 3, 2, 2, 1}) {
		t.Fatalf("merged at %v from nodes %v", order, nodes)
	}
	if _, err := Merge([]Recording{{1, []byte("1500 2 event pass=1 Resumed\n")}}); !errors.Is(err, errNoClock) {
		t.Fatalf("a record before any clock line merged: %v", err)
	}
}
