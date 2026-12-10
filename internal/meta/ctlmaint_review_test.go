package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// Review leadxfer: a control-plane leader whose node the record holds in maintenance hands the
// group's leadership to a voter on another node (CtlHost.after's SetMaintenance), and the group stays led off it.
func TestReviewAControlPlaneLeaderInMaintenanceHandsItsLeadershipOn(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.leading()
	if l < 0 {
		t.Fatal("no leader")
	}
	for i := 0; r.hs[l].Control() == nil; i++ {
		if i == 1000 {
			t.Fatalf("the leader runs no Control: leader %d, err %v, now %d", r.hs[l].Shard().Raft().Leader(), r.hs[l].Err(), r.now)
		}
		r.run(raftshard.TickInterval)
	}
	ctl := r.hs[l].Control()
	ctl.disks = append(ctl.disks, DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1 << 30, Node: voterNode(uint64(l) + 1).Node}, Maint: true})
	for range 200 {
		r.run(raftshard.TickInterval)
	}
	if got := r.hs[l].Shard().Raft().Leader(); got == uint64(l)+1 || got == 0 {
		t.Fatalf("voter %d, its node in maintenance, sees leader %d", l+1, got)
	}
}
