package ops

import (
	"slices"
	"strings"
	"testing"
)

// A leader that was cut off itself keeps silent disks up: status says that it doubts itself, for how long and which disks, and
// explain disk says it of the disk.
func TestStatusSaysTheLeaderWasCutOffItself(t *testing.T) {
	c := newCluster(1)
	l := c.node(10).Leader
	l.CutOff = &CutOff{AgeUs: 3_000_000, LeftUs: 5_500_000}
	if i := slices.IndexFunc(c.status().Now, func(it Item) bool { return it.Rule == "leader_cut_off" }); i >= 0 {
		t.Errorf("with every disk heard, status says %q", c.status().Now[i].Text)
	}
	for _, i := range []int{1, 2} {
		l.Disks[i].HeardAgeUs, l.Disks[i].Doubted = 6_000_000, true
	}
	const want = "the control plane's leader, node-10, was cut off from the other nodes itself, or stood still, until 3s ago, so it marks no disk down for its silence for another 5.5s; silent now: disks 2 and 3 (node-2 and node-3)"
	st := c.status()
	if i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "leader_cut_off" }); i < 0 || st.Now[i].Text != want {
		t.Errorf("status lacks %q: %+v", want, st.Now)
	}
	if s, err := st.Explain("disk", "3"); err != nil || !strings.Contains(s, "\nsilent   kept up though silent for node_down_after") {
		t.Errorf("explain disk does not say why the silent disk is up: %v\n%s", err, s)
	}
}
