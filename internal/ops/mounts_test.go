package ops

import (
	"strings"
	"testing"
)

// explain mount names the request a mount has held the longest and for how long, and status names
// it past SlowInHand: in #106 a mount read "working" with requests in hand and nothing said whether
// they were stuck.
func TestExplainMountAndStatusNameTheOldestRequestInHand(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.Oldest, m.OldestAgeUs = "LOOKUP", 2_500_000
	st := c.status()
	if ex, err := st.Explain("mount", "3"); err != nil || !strings.Contains(ex, "\noldest   LOOKUP, in hand for 2.5s\n") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
	if text := st.Text(); strings.Contains(text, "in hand for") {
		t.Fatalf("status names a request in hand under SlowInHand:\n%s", text)
	}
	m.OldestAgeUs = 255_000_000
	if text := c.status().Text(); !strings.Contains(text, " on node-1 has had a LOOKUP in hand for 4m15s\n") {
		t.Fatalf("status of a mount with a request in hand 4m15s:\n%s", text)
	}
}
