package ops

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// explain pg prints its primary's client writes not yet answered, the oldest's age and the disks it
// waits on, status -o json carries them only while there are some, and status names a PG whose oldest is past StuckWrite: in bug107 a write waited 5 s
// and more on a slow member while status read healthy and explain pg said nothing of it.
func TestAStuckWriteNamesItsPGAndWhatItWaitsOn(t *testing.T) {
	c := newCluster(1)
	i := slices.IndexFunc(c.node(1).Members, func(m Member) bool { return m.Pool == 1 && m.PG == 0 && m.Role == "primary" })
	m := &c.node(1).Members[i]
	if b, err := json.Marshal(c.status().PGs); err != nil || strings.Contains(string(b), `"writes"`) {
		t.Fatalf("PGs with no write in flight carry writes: %v\n%s", err, b)
	}
	m.Writes, m.OldestWriteAgeUs, m.OldestWriteWaits = 3, 4_900_000, []uint32{2}
	st := c.status()
	if st.Fires("write_stuck") || st.State != Healthy {
		t.Fatalf("a write under StuckWrite raises %+v", st.Now)
	}
	want := "writes   3 in flight on the primary, the oldest 4.9s old, waiting on disk 2 (node-2)\n"
	if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain pg lacks %q: %v\n%s", want, err, s)
	}
	m.OldestWriteAgeUs = 6_200_000
	st = c.status()
	k := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "write_stuck" })
	if k < 0 || st.Now[k].Text != "1 PG with a client write unanswered past 5s; PG 1.0's 3 in flight on the primary, the oldest 6.2s old, waiting on disk 2 (node-2)" ||
		st.Now[k].Explain != "rock-solid explain pg 1.0" || st.State != Degraded {
		t.Fatalf("state %s, items %+v", StateName(st.State), st.Now)
	}
	for _, held := range []bool{true, false} {
		m.OldestWriteHeld, m.OldestWriteWaits = held, nil
		want := map[bool]string{true: "held by the primary until its PG peers, its chunk recovers or a new interval", false: "not yet ordered by the primary's store"}[held]
		if s, err := c.status().Explain("pg", "1.0"); err != nil || !strings.Contains(s, "the oldest 6.2s old, "+want+"\n") {
			t.Fatalf("explain pg of a write held %v lacks %q: %v\n%s", held, want, err, s)
		}
	}
}
