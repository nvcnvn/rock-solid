package meta

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A leader cut off from the other voters sends a storage node that fetches and reports no table older than the newest a
// new leader committed, whichever way time daemons slew the two sides' CLOCK_BOOTTIME: a restarted node takes its first
// table as no older than the one it ran on. Each table goes Established, so none waits for a connection the node's next
// start may take.
func TestALeaderLeftBehindSendsNoOlderTable(t *testing.T) {
	for _, slew := range [][2]float64{{1, 1}, {1.226, 0.774}, {0.774, 1.226}} {
		t.Run(fmt.Sprintf("old=%v,others=%v", slew[0], slew[1]), func(t *testing.T) { leftBehind(t, slew[0], slew[1]) })
	}
}

func leftBehind(t *testing.T, oldRate, othersRate float64) {
	r := newHostGroup(t, 3)
	r.renewing = true
	control := func(not int) int {
		for i, h := range r.hs {
			if i != not && h.Control() != nil {
				return i
			}
		}
		return -1
	}
	// commit has the leader that is not host not commit a table holding pool id.
	commit := func(id core.PoolID, not int) int {
		t.Helper()
		set := -1
		for range 3_000 {
			r.run(raftshard.TickInterval)
			r.sent = r.sent[:0]
			i := control(not)
			if i < 0 {
				continue
			}
			c := r.hs[i].Control()
			if len(c.Table().Pools) == int(id) {
				return i
			}
			if set != i {
				r.recvAt(i, hostNode, reportOf(r, 0))
				if c.SetPool(id, spec(1, 4), []chunkstore.Disk{{ID: 1, Node: hostNode.Node, Blocks: 1 << 20}}) == nil {
					set = i
				}
			}
		}
		t.Fatalf("no leader but host %d placed pool %d", not, id)
		return -1
	}
	old := commit(1, -1)
	before, from := r.hs[old].Control().Table().Epoch, r.now
	r.bootOf = func(i int) core.Tick {
		rate := othersRate
		if i == old {
			rate = oldRate
		}
		return from + core.Tick(float64(r.now-from)*rate)
	}
	r.pass = func(w *hostWork) bool { return w.from != old && w.at != old }

	newest, sent, set := before, 0, false
	for end := r.now + 30_000_000; r.now < end; {
		r.run(raftshard.TickInterval)
		if i := control(old); i >= 0 {
			c := r.hs[i].Control()
			if !set {
				r.recvAt(i, hostNode, reportOf(r, 0))
				set = c.SetPool(2, spec(1, 4), []chunkstore.Disk{{ID: 1, Node: hostNode.Node, Blocks: 1 << 20}}) == nil
			}
			newest = max(newest, c.Table().Epoch)
		}
		r.sent = r.sent[:0]
		var m core.Msg
		if err := EncodeTableFetch(r.pool, hostGroup, &m); err != nil {
			t.Fatal(err)
		}
		r.recvAt(old, hostNode, m)
		r.recvAt(old, hostNode, reportOf(r, 0))
		for _, a := range r.sent {
			tb, err := DecodeTable(r.pool, &a.Msg)
			if err != nil {
				continue
			}
			sent++
			if tb.Epoch < newest {
				t.Fatalf("%d us after the cut the old leader sends table %d, %d committed", r.now-from, tb.Epoch, newest)
			}
			if !a.Established {
				t.Fatal("a table is sent on a connection that may reach the node's next start")
			}
		}
	}
	if newest == before || sent == 0 {
		t.Fatalf("the new leader committed table %d after %d, the old one sent %d under its lease", newest, before, sent)
	}
}

// reportOf is hostNode's report of its one disk, holding the table at epoch.
func reportOf(r *hostRun, epoch uint64) core.Msg {
	r.t.Helper()
	var m core.Msg
	if err := EncodeNodeReport(r.pool, hostGroup, &NodeReport{Node: hostNode.Node, Epoch: epoch, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20}}}, &m); err != nil {
		r.t.Fatal(err)
	}
	return m
}
