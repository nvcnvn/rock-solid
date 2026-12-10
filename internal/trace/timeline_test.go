package trace

import (
	"errors"
	"slices"
	"testing"
)

// Events from three nodes merge in wall-clock order by each node's clock lines, though their
// boot times differ; a node that restarted is placed by its new clock line, and its restart is an
// event there; a stand-still is an event at its start, and a record of a name this release does
// not know keeps its place.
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
			"107 2 event pass=1 Resumed\n" +
			"300 65535 output pass=0 Clock boot=300 raw=300 wall=1764410000000900 run=1 stalled=50\n" +
			"310 2 event pass=2 Future x=1\n")},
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
	if !slices.Equal(order, []int64{500, 700, 800, 850, 910, 4000, 4010, 8000}) || !slices.Equal(nodes, []uint32{1, 3, 2, 3, 3, 2, 2, 1}) {
		t.Fatalf("merged at %v from nodes %v", order, nodes)
	}
	if stall, unknown, restart := got[3], got[4], got[5]; stall.Record.Name != OutClock || stall.Restart || unknown.Unknown != "Future" || !restart.Restart {
		t.Fatalf("the stall, the unknown name and the restart merged as %+v", got[3:6])
	}
	if _, err := Merge([]Recording{{1, []byte("1500 2 event pass=1 Resumed\n")}}); !errors.Is(err, errNoClock) {
		t.Fatalf("a record before any clock line merged: %v", err)
	}
}

// A newer release's record of a known name with a field this release does not know places with
// the fields this release knows, a clock line too; a line whose extra token is no new key=value
// still fails the merge.
func TestTimelineMergeKeepsANewerRecordsFields(t *testing.T) {
	got, err := Merge([]Recording{{1, []byte("1000 65535 output pass=0 Clock boot=1000 raw=1000 wall=1764410000000000 run=7 stalled=0 zone=3\n" +
		"1500 2 event pass=1 Resumed why=2\n")}})
	if err != nil || len(got) != 1 || got[0].Record.Name != EvResumed || got[0].Unknown != "" || got[0].Wall != 1764410000000500 {
		t.Fatalf("merged %+v, %v", got, err)
	}
	for _, bad := range []string{"1500 2 event pass=1 Resumed \n", "1500 2 event pass=1 Resumed why\n"} {
		if _, err := Merge([]Recording{{1, []byte("1000 65535 output pass=0 Clock boot=1000 raw=1000 wall=1764410000000000 run=7 stalled=0\n" + bad)}}); err == nil {
			t.Fatalf("%q merged", bad)
		}
	}
}
