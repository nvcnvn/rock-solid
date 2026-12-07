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

// explain mount says who asked to evict the session a mount lost and why, newest ask first among
// the nodes read: in eio35 a mount's session was fenced and nothing said which owner asked or why.
func TestExplainMountSaysWhoEvictedItsSessionAndWhy(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.SessionAgeUs, m.Previous, m.PreviousFencedAgeUs = 90_000_000, 6, 95_000_000
	c.node(2).Evicted = []EvictAsk{{Session: 6, Group: 3, Reason: "not re-registered with a new owner within a lease", AgeUs: 99_000_000}}
	c.node(3).Evicted = []EvictAsk{{Session: 6, Group: 4, Reason: "did not answer a purge's drain within recall_timeout", Volume: 3, Inode: 0x2a, AgeUs: 97_000_000},
		{Session: 7, Group: 4, AgeUs: 1}}
	st := c.status()
	want := "session 6, asked by node-3 for group 4 1m37s ago: did not answer a purge's drain within recall_timeout (inode 0x2a of volume 3)"
	if st.Mounts[0].Evicted != want {
		t.Fatalf("evicted %q, want %q", st.Mounts[0].Evicted, want)
	}
	if ex, err := st.Explain("mount", "3"); err != nil || !strings.Contains(ex, "\nevicted  "+want+"\n") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
}
