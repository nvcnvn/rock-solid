package ops

import (
	"strings"
	"testing"
)

// An operator's mark on a control-plane voter with no disk shows in status and keeps it from Healthy, which the upgrade walk
// starts from, and safe-to-stop counts the voter as away, as the leader does: with it away no other voter may stop.
func TestStatusShowsTheMarkOfAVoterWithNoDisk(t *testing.T) {
	c := newCluster(3)
	c.node(10).Leader.VoterMarks = []VoterMark{{Node: 12, LeftUs: 90_000_000}}
	st := c.status()
	if want := "node-12 is in maintenance: its control-plane voter leads nothing; the mark ends in 1m30s at the latest"; st.State != Degraded || !st.Fires("maintenance") || !strings.Contains(st.Text(), want) {
		t.Fatalf("%s, not %q:\n%s", st.Name, want, st.Text())
	}
	safe(t, st, 11, false, "no majority")
	safe(t, st, 12, true)
}
