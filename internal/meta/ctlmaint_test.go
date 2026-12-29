package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A control-plane leader whose node the record holds in maintenance hands the group's leadership
// to a voter on another node (CtlHost.after's SetMaintenance), and the group stays led off it.
func TestAControlPlaneLeaderInMaintenanceHandsItsLeadershipOn(t *testing.T) {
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

// handingOn is a group of three voters whose leader l has begun to hand its leadership to voter to, which
// is down with an entry missing, so that Raft drops what l proposes; l holds the operator's command, as request 1.
func handingOn(t *testing.T) (r *hostRun, l, to int, cmd Admin) {
	r = newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l = r.controlled()
	r.run(5_000_000)
	to = (l + 1) % 3
	r.down[to] = true
	if a := r.txnAt(l, 9, "x"); a == nil || a.Err != nil {
		t.Fatalf("the Txn answered %+v", a)
	}
	ctl := r.hs[l].Control()
	ctl.disks = append(ctl.disks, DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1 << 30, Node: voterNode(uint64(l) + 1).Node}, Maint: true})
	for i := 0; i < 20 && r.hs[l].Shard().Raft().Status().LeadTransferee == 0; i++ {
		r.run(raftshard.TickInterval)
	}
	if got := r.hs[l].Shard().Raft().Status().LeadTransferee; got != uint64(to)+1 {
		t.Fatalf("the leader hands on to voter %d, want the one behind, %d", got, to+1)
	}
	cmd = Admin{Op: AdminExported, Export: ExportRecord{At: 5, Every: 60, Verified: true}}
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 1, &cmd, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	r.run(StepInterval)
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("answered %+v while Raft takes no proposal", got)
	}
	return r, l, to, cmd
}

// Raft drops a leader's proposals while it hands its leadership on, which lasts until the voter it
// chose holds its whole log. A leader with something to commit meanwhile ends each event, and what
// it had to commit commits: by itself once the hand-off times out, and by the next leader once it
// succeeds, the operator's command line sending an unanswered command to it.
func TestALeaderHandingItsLeadershipOnEndsEachEvent(t *testing.T) {
	t.Run("TimesOut", func(t *testing.T) {
		r, l, _, _ := handingOn(t)
		var got []AdminAnswer
		for i := 0; i < 100 && len(got) == 0; i++ {
			r.run(StepInterval)
			got = r.answers()[1]
		}
		if len(got) != 1 || got[0].Refused != "" || r.hs[l].Control() == nil || r.hs[l].Control().Export().At != 5 {
			t.Fatalf("the leader answered %+v", got)
		}
	})
	t.Run("Succeeds", func(t *testing.T) {
		r, l, to, cmd := handingOn(t)
		r.down[to] = false
		for i := 0; i < 100 && r.hs[to].Control() == nil; i++ {
			r.run(StepInterval)
		}
		if r.hs[to].Control() == nil || r.hs[l].Control() != nil {
			t.Fatal("the hand-off did not succeed")
		}
		if an, ok := r.command(to, 1, cmd); !ok || an.Refused != "" || r.hs[to].Control().Export().At != 5 {
			t.Fatalf("the next leader answered %v, %+v", ok, an)
		}
	})
}
