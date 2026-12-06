package ops

import (
	"strings"
	"testing"
)

// Explain pg says of each member whether recovery can read from it and why: only an up member of
// the interval holding a chunk's kept version clean is a source, so a down disk, whatever its
// cause, and one in maintenance are not, and one lacking copies is only for what it holds.
func TestExplainPGSaysWhyEachMemberIsOrIsNotARecoverySource(t *testing.T) {
	c := newCluster(1)
	c.down(3, 30_000_000)
	c.node(10).Leader.Disks[2].Cause = "failed"
	c.short(0, 1)
	s, err := c.status().Explain("pg", "1.0")
	for _, want := range []string{
		"copy                   mark         data          recovery source\n",
		"disk 1 (node-1)        up, primary  clean         yes: up, holds every kept version clean\n",
		"disk 2 (node-2)        up, copy     lacks copies  for what it holds: not of the copies it lacks, which recovery writes to it\n",
		"disk 3 (node-3)        down, copy   -             no: down, failed; recovery reads only up members\n",
	} {
		if err != nil || !strings.Contains(s, want) {
			t.Fatalf("explain pg lacks %q: %v\n%s", want, err, s)
		}
	}
	c.node(10).Ctl.Table.Pools[0].PGs[0].Members[2].Mark = "maintenance"
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "no: in maintenance, it counts toward min_live but recovery does not read it\n") {
		t.Fatalf("explain pg of a member in maintenance:\n%s", s)
	}
}
