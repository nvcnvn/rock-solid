package meta

import (
	"slices"
	"testing"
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
