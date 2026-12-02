package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// deleteRun is pool 1 on disks 1 to 5, its leader holding its lease, whose session table lists
// volume 5 of the pool with its round acknowledged.
func deleteRun(t *testing.T) (*ctlRun, *ControlInputs) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4), Leased: true}
	if err := r.ctl.SetPool(1, spec(3, 16), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settleAll(in)
	r.startSessions(1)
	for range 2 {
		r.hearDeleting()
		r.settleAll(in)
	}
	if d := r.ctl.SessionTable().Deleting; len(d) != 1 || !d[0].Acked {
		t.Fatalf("volume 5 listed %+v", d)
	}
	return r, in
}

// settleAll commits what the machine proposes until it proposes nothing.
func (r *ctlRun) settleAll(in *ControlInputs) {
	r.t.Helper()
	for i := 0; ; i++ {
		if i == 30 {
			r.t.Fatalf("still proposing %+v", r.txn.Ops)
		}
		in.Raw = r.raw
		if !r.settle(in) {
			return
		}
	}
}

// hearSwept has each node of heard report its disk and that it holds the table's version, and
// each of swept, all of heard if none, that its disk swept volume 5 of pool 1 in round.
func (r *ctlRun) hearSwept(round uint64, heard []uint32, swept ...uint32) {
	if len(swept) == 0 {
		swept = heard
	}
	for _, n := range heard {
		nr := &NodeReport{Node: n, Meta: true, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Class: r.classOf(n)}}}
		if slices.Contains(swept, n) {
			nr.Swept = []SweptVolume{{Disk: n + 1, Pool: 1, Volume: 5, Round: round}}
		}
		r.heartbeat(nr)
		r.beat(n, 0, false)
	}
}

// swept reports whether the table marks volume 5 swept, or no longer lists it.
func (r *ctlRun) swept() bool {
	d := r.ctl.SessionTable().Deleting
	return len(d) == 0 || d[0].Swept
}

var allNodes = []uint32{0, 1, 2, 3, 4}

// A disk down through the sweep keeps volume 5 unswept until it returns and reports a pass of the
// current round: reports of an older round count for nothing, and a node's report counts only
// while its latest heartbeat names it, as a restarted node's does not until its new pass. Once
// every disk reported, a new version marks the volume swept, which storage nodes and a new leader
// read too.
func TestADiskDownThroughTheSweepKeepsTheVolumeUnswept(t *testing.T) {
	r, in := deleteRun(t)
	round := r.ctl.SessionTable().Deleting[0].Round
	delete(r.reports, 4)
	r.run(chunkstore.NodeDownAfter, 4)
	r.settleAll(in)
	if r.disk(5).Up {
		t.Fatal("disk 5 is still up")
	}
	up := []uint32{0, 1, 2, 3}
	for range 3 {
		r.hearSwept(round, up)
		r.settleAll(in)
	}
	if r.swept() {
		t.Fatal("volume 5 marked swept with disk 5 down and silent")
	}
	r.hearSwept(round-1, []uint32{4})
	r.hearSwept(round, up, 1, 2, 3)
	r.settleAll(in)
	if r.swept() {
		t.Fatal("volume 5 marked swept on disk 5's report of an older round")
	}
	r.hearSwept(round, []uint32{4})
	r.settleAll(in)
	if r.swept() {
		t.Fatal("volume 5 marked swept on node 0's report its latest heartbeat no longer names")
	}
	v := r.ctl.SessionTable().Version
	r.hearSwept(round, allNodes)
	for i := 0; !r.swept(); i++ {
		if in.Raw = r.raw; i == 5 || !r.settle(in) {
			t.Fatalf("every disk reported round %d, the table lists %+v", round, r.ctl.SessionTable().Deleting)
		}
	}
	s := r.ctl.SessionTable()
	if len(s.Deleting) != 1 || s.Version <= v {
		t.Fatalf("every disk reported round %d, the table at %d (was %d) lists %+v", round, s.Version, v, s.Deleting)
	}
	if st := s.Storage(); !st.Deleting[0].Swept || st.Version != s.Version {
		t.Fatalf("storage nodes hold %+v", st)
	}
	if got := r.load(r.l).SessionTable().Deleting; !slices.Equal(got, s.Deleting) {
		t.Fatalf("read back %+v", got)
	}
}

// A new leader keeps no report: it marks volume 5 swept only once it heard every disk's report
// itself.
func TestANewLeaderHearsEveryDisksReportAgain(t *testing.T) {
	r, in := deleteRun(t)
	round := r.ctl.SessionTable().Deleting[0].Round
	r.hearSwept(round, allNodes, 0, 1, 2)
	r.settleAll(in)
	r.failover()
	r.hearSwept(round, allNodes, 3, 4)
	r.settleAll(in)
	if r.swept() {
		t.Fatal("a new leader marked volume 5 swept on reports only its predecessor heard")
	}
	r.hearSwept(round, allNodes)
	r.settleAll(in)
	if !r.swept() {
		t.Fatalf("every disk reported to the new leader, the table lists %+v", r.ctl.SessionTable().Deleting)
	}
}

// lostRun has disk 1 go silent, marked down, every other disk report a pass of volume 5's round
// and disk 1 declared lost, which commits.
func lostRun(t *testing.T, plant sessionPlants) (*ctlRun, *ControlInputs, uint64) {
	r, in := deleteRun(t)
	r.ctl.plant = plant
	round := r.ctl.SessionTable().Deleting[0].Round
	delete(r.reports, 0)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settleAll(in)
	others := []uint32{1, 2, 3, 4}
	r.hearSwept(round, others)
	r.settleAll(in)
	if r.disk(1).Up || r.swept() {
		t.Fatalf("disk 1 %+v; volume 5 swept %v before its loss", r.disk(1), r.swept())
	}
	if err := r.ctl.Lost(r.now, 1); err != nil {
		t.Fatal(err)
	}
	r.hearSwept(round, others)
	r.settleAll(in)
	if !r.disk(1).Gone {
		t.Fatalf("disk 1 %+v after its declaration", r.disk(1))
	}
	return r, in, round
}

// A disk declared lost voids every report, since a disk that reported may have taken a copy from
// it since: the round stays until every PG that named the lost disk activated a later interval,
// and the volume is not marked swept meanwhile. Then a new version starts a new round, not
// acknowledged, and only reports of it count. With the loss planted to start no round, the old
// round's reports mark the volume swept at once.
func TestALostDiskStartsANewRound(t *testing.T) {
	r, in, round := lostRun(t, sessionPlants{})
	if !names(r.ctl.Table(), 1, true) {
		t.Fatal("no PG names lost disk 1")
	}
	others := []uint32{1, 2, 3, 4}
	if d := r.ctl.SessionTable().Deleting[0]; r.swept() || d.Round != round {
		t.Fatalf("while PGs name lost disk 1, volume 5 is listed %+v", d)
	}
	for i := 0; names(r.ctl.Table(), 1, true); i++ {
		if i == 10 {
			t.Fatal("PGs still name lost disk 1")
		}
		r.heal(true)
		r.hearSwept(round, others)
		r.settleAll(in)
	}
	d := r.ctl.SessionTable().Deleting[0]
	if d.Round <= round || d.Acked || d.Swept {
		t.Fatalf("no PG names lost disk 1, volume 5 is listed %+v", d)
	}
	if got := r.load(r.l).SessionTable().Deleting; !slices.Equal(got, r.ctl.SessionTable().Deleting) {
		t.Fatalf("read back %+v", got)
	}
	for range 2 {
		r.hearSwept(round, others)
		r.settleAll(in)
	}
	if d := r.ctl.SessionTable().Deleting[0]; !d.Acked || r.swept() {
		t.Fatalf("on reports of the old round, volume 5 is listed %+v", d)
	}
	r.hearSwept(d.Round, others)
	r.settleAll(in)
	if !r.swept() {
		t.Fatalf("every disk left reported round %d, volume 5 is listed %+v", d.Round, r.ctl.SessionTable().Deleting)
	}

	r, _, _ = lostRun(t, sessionPlants{lostNoReset: true})
	if !r.swept() {
		t.Fatalf("with the loss planted to start no round, volume 5 is listed %+v", r.ctl.SessionTable().Deleting)
	}
}

// A disk that joins after the listing sweeps too: the disks that must report are those the record
// holds when the volume is marked.
func TestADiskAddedAfterTheListingSweepsToo(t *testing.T) {
	r, in := deleteRun(t)
	round := r.ctl.SessionTable().Deleting[0].Round
	r.heartbeat(&NodeReport{Node: 5, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(5), Log: logOf(5)}}})
	r.beat(5, 0, false)
	r.settleAll(in)
	if len(r.ctl.Disks()) != 6 {
		t.Fatalf("disk 6 not recorded: %+v", r.ctl.Disks())
	}
	r.hearSwept(round, allNodes)
	r.settleAll(in)
	if r.swept() {
		t.Fatal("volume 5 marked swept before disk 6 reported")
	}
	r.heartbeat(&NodeReport{Node: 5, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(5), Log: logOf(5)}},
		Swept: []SweptVolume{{Disk: 6, Pool: 1, Volume: 5, Round: round}}})
	r.settleAll(in)
	if !r.swept() {
		t.Fatalf("every disk reported, volume 5 is listed %+v", r.ctl.SessionTable().Deleting)
	}
}

// A swept volume stays listed while a shard leader's latest heartbeat names its record deleting,
// so a drop proposed from a later table version still finds it swept, and leaves once none does.
func TestASweptVolumeStaysListedUntilItsRecordIsDropped(t *testing.T) {
	r, in := deleteRun(t)
	round := r.ctl.SessionTable().Deleting[0].Round
	for i := 0; !r.fenced(1); i++ {
		if i == 30 {
			t.Fatal("session 1 never fenced")
		}
		r.tick(sec)
		r.hearSwept(round, allNodes)
		r.heartbeat(&NodeReport{Node: 0, Meta: true, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(0), Log: logOf(0), Class: r.classOf(0)}},
			Swept: []SweptVolume{{Disk: 1, Pool: 1, Volume: 5, Round: round}}, Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 5}}})
		r.settleAll(in)
	}
	if d := r.ctl.SessionTable().Deleting; len(d) != 1 || !d[0].Swept || d[0].Round != round {
		t.Fatalf("with node 0 naming volume 5's record deleting, the table lists %+v", d)
	}
	r.hearSwept(round, allNodes)
	r.settleAll(in)
	if d := r.ctl.SessionTable().Deleting; len(d) != 0 {
		t.Fatalf("no node names volume 5's record, the table lists %+v", d)
	}
}
