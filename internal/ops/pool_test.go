package ops

import (
	"slices"
	"strings"
	"testing"
)

// A loop's full pool names the loop, its use and the largest buffer it can still hand out, in the
// status item and in explain node: #22's stall took four soak runs and an instrumented build to
// find a member's pool full.
func TestAFullPoolNamesItsLoop(t *testing.T) {
	c := newCluster(1)
	scenarios["buffer_pool_full"](c)
	st := c.status()
	const use = "buffer pool 63.0 of 64.0 MiB used in 10512 buffers, largest free run 8 KiB, 312 allocations refused since it started"
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "buffer_pool_full" })
	if i < 0 || st.Now[i].Text != "loop 2 on node-1: "+use || st.Now[i].Explain != "rock-solid explain node node-1" {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err := st.Explain("node", "node-1"); err != nil || !strings.Contains(s, "\nloop 2    "+use+"\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// A loop names the oldest batch another loop handed its disk that waits for room in its pool, in
// explain node and in buffer_pool_full: #19's oversized batch and #32's stalled writes showed only
// as a PoolWait record in the trace.
func TestALoopNamesTheBatchWaitingForItsPool(t *testing.T) {
	c := newCluster(1)
	scenarios["buffer_pool_full"](c)
	l := &c.node(1).Loops[0]
	l.WaitFrom, l.WaitBytes, l.WaitUs = 0, 2<<20, 4_200_000
	st := c.status()
	const wait = "; loop 0's batch of 2048 KiB has waited 4.2s for room"
	if s, err := st.Explain("node", "node-1"); err != nil || !strings.Contains(s, wait+"\n") || !strings.Contains(st.Text(), wait) {
		t.Fatalf("explain node: %v\n%s\nstatus:\n%s", err, s, st.Text())
	}
}

// A loop that failed a batch another loop handed its disk after it waited a minute for room raises
// buffer_pool_full though its pool is no longer full: after #32's fix such a batch's shards start
// again and nothing else would say the pool held their writes back.
func TestALoopThatStarvedABatchRaisesItsPool(t *testing.T) {
	c := newCluster(1)
	c.node(1).Loops = []Loop{{Loop: 1, PoolBytes: 64 << 20, Used: 20 << 20, Live: 30, LargestFree: 8 << 20, StarvedBatches: 2, RecoveryBytes: 10780 << 10}}
	st := c.status()
	const want = "loop 1 on node-1: buffer pool 20.0 of 64.0 MiB used in 30 buffers, largest free run 8192 KiB, 0 allocations refused since it started, " +
		"its disk's recovery taking up to 10.5 MiB of it; " +
		"2 batches from other loops failed after waiting a minute for room"
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "buffer_pool_full" })
	if i < 0 || st.Now[i].Text != want {
		t.Fatalf("items %+v", st.Now)
	}
}

// A device loop's pool counts as full by its room outside the chunk recovery reserve, and names
// the reserve's use and whether the last allocation refused was a recovery's: #194's recovery
// read failed every second for want of a buffer, which only a pool dump showed.
func TestAPoolNamesItsRecoveryReserve(t *testing.T) {
	c := newCluster(1)
	c.node(1).Loops = []Loop{{Loop: 1, PoolBytes: 88 << 20, Used: 62 << 20, Live: 30, LargestFree: 8 << 20, Refused: 5, ReserveBytes: 24 << 20, ReserveUsed: 2 << 20, RefusedReserve: true}}
	st := c.status()
	const want = "loop 1 on node-1: buffer pool 60.0 of 64.0 MiB used in 30 buffers, largest free run 8192 KiB, 5 allocations refused since it started, " +
		"the last a recovery's, which may take the reserve; reserves 2.0 of 24.0 MiB used"
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "buffer_pool_full" })
	if i < 0 || st.Now[i].Text != want {
		t.Fatalf("items %+v", st.Now)
	}
}

// A loop whose driver closed a link for want of a buffer again and again, for a frame its largest
// free run still cannot take, raises buffer_pool_full naming that loop alone and the frame: #124's
// leak left a pool far from full but too broken up for a 4 MiB frame, its client resending the
// frame for hours, and status said only that a WRITE was in hand.
func TestALoopStarvedOfAFrameRaisesItsPool(t *testing.T) {
	c := newCluster(1)
	n := c.node(1)
	n.Loops = []Loop{{Loop: 0, PoolBytes: 64 << 20, Used: 20 << 20, Live: 30, LargestFree: 512 << 10},
		{Loop: 1, PoolBytes: 64 << 20, Used: 20 << 20, Live: 3000, LargestFree: 512 << 10, Refused: 900, NoBuffer: 37, NoBufferUs: 2_000_000, NoBufferRun: 4 << 20}}
	n.Links = []Link{{Node: 2, NoBuffer: 37, NoBufferAgeUs: 2_000_000}}
	st := c.status()
	const want = "loop 1 on node-1: buffer pool 20.0 of 64.0 MiB used in 3000 buffers, largest free run 512 KiB, 900 allocations refused since it started; " +
		"its links closed 37 times for want of a buffer, the last 2s ago, for a frame of 4096 KiB"
	var got []string
	for _, it := range st.Now {
		if it.Rule == "buffer_pool_full" {
			got = append(got, it.Text)
		}
	}
	if !slices.Equal(got, []string{want}) {
		t.Fatalf("items %q", got)
	}
	if s, err := st.Explain("node", "node-1"); err != nil || !strings.Contains(s, "link     to node-2: closed 37 times for want of a buffer, the last 2s ago\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// A message its sender could not send for its size is named with its loop or its link: 32 PGs stayed
// stopped for hours because their members' answers were over a link's limit, and no view said so.
func TestSendsOverALimitNameTheirLoopAndLink(t *testing.T) {
	c := newCluster(2)
	scenarios["over_message_limit"](c)
	st := c.status()
	const link = "closed 40 times with more to send than a link holds, the last 3s ago"
	const loop = "7 messages not sent since it started, over the 16 MiB one may carry, the longest 18.0 MiB"
	var texts []string
	for _, it := range st.Now {
		if it.Rule == "over_message_limit" {
			texts = append(texts, it.Text)
		}
	}
	if !slices.Equal(texts, []string{"node-1's link to node-2 " + link, "loop 2 on node-1: " + loop}) {
		t.Fatalf("items %q", texts)
	}
	if s, err := st.Explain("node", "node-1"); err != nil || !strings.Contains(s, link) || !strings.Contains(s, loop) {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
	c.node(1).Links[0].OverLimitAgeUs = 60e6
	c.node(1).Loops = nil
	if st := c.status(); slices.ContainsFunc(st.Now, func(it Item) bool { return it.Rule == "over_message_limit" }) {
		t.Fatalf("a close of a minute ago still shows: %+v", st.Now)
	}
}
