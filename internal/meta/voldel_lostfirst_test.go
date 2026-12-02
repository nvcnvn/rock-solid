package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// A disk declared lost before a volume's deletion is listed, its PGs not yet in a later
// interval, may still be a copy's source: the volume is not marked swept on reports of a round
// that started while a PG names it, as voldel's Lost assumes no copy is taken from a lost disk.
func TestADiskLostBeforeTheListingKeepsTheVolumeUnsweptWhileItsPGsNameIt(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4), Leased: true}
	if err := r.ctl.SetPool(1, spec(3, 16), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settleAll(in)
	r.startSessions(1)
	delete(r.reports, 0)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settleAll(in)
	if err := r.ctl.Lost(r.now, 1); err != nil {
		t.Fatal(err)
	}
	others := []uint32{1, 2, 3, 4}
	r.hearSwept(0, others, 5)
	r.settleAll(in)
	if !r.disk(1).Gone || !names(r.ctl.Table(), 1, true) {
		t.Fatalf("disk 1 %+v, named %v", r.disk(1), names(r.ctl.Table(), 1, true))
	}
	for range 2 {
		for _, n := range others {
			r.heartbeat(&NodeReport{Node: n, Meta: true, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Class: r.classOf(n)}},
				Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 5}}})
			r.beat(n, 0, false)
		}
		r.settleAll(in)
	}
	d := r.ctl.SessionTable().Deleting
	if len(d) != 1 || !d[0].Acked {
		t.Fatalf("volume 5 listed %+v", d)
	}
	r.hearSwept(d[0].Round, others)
	r.settleAll(in)
	if names(r.ctl.Table(), 1, true) && r.swept() {
		t.Fatalf("volume 5 marked swept while a PG names lost disk 1: %+v", r.ctl.SessionTable().Deleting)
	}
	first := d[0].Round
	for i := 0; names(r.ctl.Table(), 1, true); i++ {
		if i == 10 {
			t.Fatal("PGs still name lost disk 1")
		}
		r.heal(true)
		r.hearSwept(first, others)
		r.settleAll(in)
	}
	for range 2 {
		r.hearSwept(first, others)
		r.settleAll(in)
	}
	if d := r.ctl.SessionTable().Deleting[0]; d.Round <= first || !d.Acked || r.swept() {
		t.Fatalf("no PG names lost disk 1, volume 5 is listed %+v", d)
	}
	r.hearSwept(r.ctl.SessionTable().Deleting[0].Round, others)
	r.settleAll(in)
	if !r.swept() {
		t.Fatalf("every disk left reported the new round, volume 5 is listed %+v", r.ctl.SessionTable().Deleting)
	}
}
