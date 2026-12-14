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

// explain mount lists each request in hand with its step and its handle's marks, the handles a
// successor adopted or marked lost, the mount's answer rate and cache time, and, for a request in
// hand past SlowInHand, the node's links that were held or closed: in sqlitesuite and bug124 only
// the facts' in_hand lines showed these, and a lost handle read the same as one with data in hand.
func TestExplainMountListsRequestsHandlesAndRate(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.Answered, m.AnsweredPerSec, m.CacheUs, m.RateKnown, m.CacheKnown = 9000, 0, 975_000, true, true
	m.Oldest, m.OldestAgeUs = "WRITE at step chunk", 40_000_000
	m.Ops = []MountOp{{Op: "WRITE", Inode: 0x2a, Fh: 3, Step: "chunk", Pending: 2, AgeUs: 40_000_000, Session: 5, Handle: "adopted, unsynced"}}
	m.Handles = []MountHandle{{Fh: 3, Inode: 0x2a, Marks: "adopted, unsynced"}, {Fh: 4, Inode: 0x2b, Marks: "lost"}}
	c.node(1).Links = []Link{{Node: 2, LastClose: "no_buffer", LastCloseAgeUs: 2_000_000}}
	st := c.status()
	ex, err := st.Explain("mount", "3")
	for _, want := range []string{
		"\nanswers  0 a second over a 10 s window ended in the last 20 s, 9000 since it started\n",
		"\ncache    attributes and directory entries for 975ms; a file's own lookup is never cached\n",
		"\nop       WRITE inode 0x2a fh 3, step chunk, 2 answers awaited, in hand for 40s, session 5, handle adopted, unsynced\n",
		"\nhandle   fh 3 inode 0x2a: adopted, unsynced\nhandle   fh 4 inode 0x2b: lost\n",
		"\nlink     to node-2: last closed 2s ago: no_buffer\n",
	} {
		if err != nil || !strings.Contains(ex, want) {
			t.Errorf("explain mount lacks %q: %v\n%s", want, err, ex)
		}
	}
	m.RateKnown, m.CacheKnown = false, false
	ex, _ = c.status().Explain("mount", "3")
	for _, want := range []string{"\nanswers  rate not measured yet, 9000 since it started\n", "\ncache    not reported: its node runs a release before cache times\n"} {
		if !strings.Contains(ex, want) {
			t.Errorf("explain mount of a rate not measured and a cache not reported lacks %q:\n%s", want, ex)
		}
	}
	if text := st.Text(); !strings.Contains(text, " has had a WRITE at step chunk in hand for 40s\n") {
		t.Errorf("status of a stuck write does not name its step:\n%s", text)
	}
}

// A mount stuck starting is not working and says what it waits for in status and explain; one
// still starting is not working either, and raises nothing (#196).
func TestAMountStuckStartingShowsWhyInStatus(t *testing.T) {
	c := newCluster(1)
	scenarios["mount_stuck_starting"](c)
	st := c.status()
	ex, err := st.Explain("mount", "3")
	if err != nil {
		t.Fatal(err)
	}
	text := st.Text() + st.MountsText() + ex
	for _, want := range []string{"has not mounted, waiting for no shard map: no membership answer from the control plane's leader · mount_stuck_starting", "0 working", "why      no shard map: no membership answer from the control plane's leader\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	c = newCluster(1)
	c.node(1).Mounts[0].State = "starting"
	if st := c.status(); st.Mounts[0].State != "starting" || st.State != Healthy {
		t.Fatalf("a mount starting: %v, mount %+v", st.State, st.Mounts[0])
	}
}
