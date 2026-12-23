package chunkstore

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// passMeter times each pass of each disk's loop by the machine's clock: what the replica did in the events the simulator gave
// it at one time, as the loop's step does.
type passMeter struct {
	c    *rcluster
	at   []core.Tick
	took []time.Duration
	did  []map[string]int
	from time.Time
	// top is the longest pass by what it did, and steps the number of passes.
	top map[string]time.Duration
}

func meter(c *rcluster) *passMeter {
	m := &passMeter{c: c, at: make([]core.Tick, len(c.reps)), took: make([]time.Duration, len(c.reps)), did: make([]map[string]int, len(c.reps)), top: map[string]time.Duration{}}
	for i := range m.did {
		m.did[i] = map[string]int{}
	}
	c.onEvent = func(d int, _ *core.Event, done bool) {
		if !done {
			m.from = time.Now()
			return
		}
		m.add(d, time.Since(m.from))
	}
	return m
}

func (m *passMeter) add(d int, took time.Duration) {
	if m.at[d] != m.c.s.Time() {
		m.end(d)
	}
	m.at[d] = m.c.s.Time()
	m.took[d] += took
	for _, x := range m.c.notes[d] {
		switch x.Name {
		case trace.OutDecide:
			m.did[d]["decide"]++
		case trace.OutActivate:
			m.did[d]["activate"]++
		case trace.OutPersisted:
			m.did[d]["listdurable"]++
		case trace.OutReply:
			m.did[d]["answerwhole"]++
		}
	}
}

func (m *passMeter) end(d int) {
	var ks []string
	for k := range m.did[d] {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	k := strings.Join(ks, "+")
	if k == "" {
		k = "other"
	}
	m.top[k] = max(m.top[k], m.took[d])
	m.took[d], m.did[d] = 0, map[string]int{}
}

func (m *passMeter) String() string {
	for d := range m.at {
		m.end(d)
	}
	var ks []string
	for k := range m.top {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	var b strings.Builder
	for _, k := range ks {
		fmt.Fprintf(&b, "  %-32s %v\n", k, m.top[k].Round(10*time.Microsecond))
	}
	return b.String()
}

// reviewReturn has one PG of n chunks whose primary, or with member its last member, was away while every every-th was written,
// and peers in the interval of its return.
func reviewReturn(t *testing.T, n, every int, away uint32) *passMeter {
	geo, err := disklog.GeometryFor(8 << 30)
	if err != nil {
		t.Fatal(err)
	}
	c := newRClusterOnDisks(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Check, cfg.Log.Check = false, false }, geo)
	c.inv = sim.Invariants{}
	c.sizes = defaultPeerSizes
	for _, r := range c.reps {
		r.pager.peerSizes = c.sizes
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, away, MarkDown) }), true)
	c.settle()
	for d, r := range c.reps {
		for i := range n {
			v := uint64(1<<32 | 1)
			if every > 0 && i%every == 0 && uint32(d+1) != away {
				v = 2<<32 | 2
			}
			r.st.ix.putChunk(testPool, core.ChunkID{Volume: 1, Inode: core.InodeID(i/4 + 1), Index: uint32(i % 4)}, Chunk{Version: v, Whole: v})
		}
	}
	m := meter(c)
	c.publish(c.next(func(t *Table) { mark(t, pg0, away, MarkUp) }), false)
	stop := time.Now().Add(20 * time.Minute)
	for !c.active() && time.Now().Before(stop) {
		c.step()
	}
	if !c.active() {
		t.Fatal("not active")
	}
	return m
}

func reviewInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

// TestReviewLongestPass prints the longest pass by kind; REVIEW_N chunks, each REVIEW_EVERY-th of them written while disk
// REVIEW_AWAY was down (0: none).
func TestReviewLongestPass(t *testing.T) {
	n, every, away := reviewInt("REVIEW_N", 4000), reviewInt("REVIEW_EVERY", 1), reviewInt("REVIEW_AWAY", 3)
	fmt.Printf("n %d, every %d, away %d\n%s", n, every, away, reviewReturn(t, n, every, uint32(away)))
}

// A decision's cost grows with the PG's chunks, not with their square: eight times the chunks take about eight times as long, where a scan
// of the member's images for each chunk it missed a write to takes 64 times.
func TestReviewADecisionGrowsWithItsChunks(t *testing.T) {
	e := &PGEntry{Interval: 3, Activated: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}},
		Past: []PastInterval{{Interval: 2, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: MarkDown}}}}}
	decide := func(n int) time.Duration {
		replies := []peerReply{{disk: 1, decided: 2}, {disk: 2, decided: 2}, {disk: 3, decided: 1}}
		for d := range replies {
			v := uint64(2<<32 | 2)
			if d == 2 {
				v = 1<<32 | 1
			}
			for i := range n {
				c := core.ChunkID{Volume: 1, Inode: core.InodeID(i + 1)}
				replies[d].chunks = append(replies[d].chunks, ChunkPeer{Chunk: c, Whole: v, Logged: v})
				replies[d].images = append(replies[d].images, ChunkVersion{Chunk: c, Version: v})
			}
		}
		best := time.Hour
		for range 3 {
			from := time.Now()
			_, kept := keep(e, replies, nil, nil, replicaPlants{})
			best = min(best, time.Since(from))
			if len(kept) != n || len(replies[2].list) != n {
				t.Fatalf("kept %d of %d chunks, disk 3 listed for %d", len(kept), n, len(replies[2].list))
			}
			for d := range replies {
				replies[d].list = nil
			}
		}
		return best
	}
	small, large := decide(4000), decide(32000)
	if large > 20*small {
		t.Fatalf("deciding 4,000 chunks takes %v and 32,000 takes %v, %d times as long", small, large, large/small)
	}
}
