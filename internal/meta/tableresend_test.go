package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A node whose table the new leader resends once and the network loses keeps reporting the older
// epoch; with no further failover it still gets the whole table again within three heartbeats,
// rather than holding the older table until the next failover (#262).
func TestANodeStillBehindAfterALostResendGetsTheTableAgain(t *testing.T) {
	r, _ := poolRun(t)
	r.c.cut[r.l] = true
	r.l = r.c.elect()
	r.ctl = r.load(r.l)
	behind := &NodeReport{Node: 2, Meta: true, Epoch: r.ctl.Table().Epoch - 1}
	if out := r.heartbeat(behind); !slices.Equal(out.Tables, []uint32{2}) {
		t.Fatalf("a node behind after the failover was sent tables %v", out.Tables)
	}
	for range 3 {
		if out := r.heartbeat(behind); slices.Contains(out.Tables, 2) {
			return
		}
	}
	t.Fatalf("node 2 reported epoch %d below the table's %d on three heartbeats after its resend was lost and was never sent the table again", behind.Epoch, r.ctl.Table().Epoch)
}

// A node behind at one epoch is sent the whole table every other heartbeat, never more; a run of
// commits whose deltas each crossed one of its heartbeats sends none, and a node still behind
// after the run gets the table on its next heartbeat, its second behind at that epoch.
func TestATableResendCostsOneTableEveryOtherHeartbeatAndNoneForADeltaInFlight(t *testing.T) {
	r, in := poolRun(t)
	e := r.ctl.Table().Epoch
	behind := &NodeReport{Node: 2, Meta: true, Epoch: e - 1}
	r.heartbeat(behind)
	n := 0
	for range 10 {
		if slices.Contains(r.heartbeat(behind).Tables, 2) {
			n++
		}
	}
	if n != 5 {
		t.Errorf("a node behind on 10 heartbeats at one epoch got %d tables, want 5", n)
	}
	if out := r.heartbeat(&NodeReport{Node: 2, Meta: true, Epoch: e}); len(out.Tables) != 0 {
		t.Fatalf("a node up to date was sent tables %v", out.Tables)
	}
	storm := 0
	for p := range 8 {
		if err := r.ctl.SetPool(core.PoolID(2+p), spec(3, 4), in.Disks); err != nil {
			t.Fatal(err)
		}
		if !r.settle(in) {
			t.Fatal("no commit")
		}
		if ne := r.ctl.Table().Epoch; ne == e {
			t.Fatal("the epoch did not move")
		} else {
			e = ne
		}
		if slices.Contains(r.heartbeat(&NodeReport{Node: 2, Meta: true, Epoch: e - 1}).Tables, 2) {
			storm++
		}
	}
	if storm != 0 {
		t.Errorf("a run of commits whose deltas each crossed a heartbeat sent %d whole tables", storm)
	}
	stuck := &NodeReport{Node: 2, Meta: true, Epoch: e - 1}
	got := -1
	for i := range 3 {
		if slices.Contains(r.heartbeat(stuck).Tables, 2) {
			got = i + 1
			break
		}
	}
	if got != 1 {
		t.Errorf("after the run of commits a node behind got the table on heartbeat %d, want 1, its second behind at that epoch", got)
	}
}
