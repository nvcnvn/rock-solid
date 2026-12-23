package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A placement group that stalled for 2 s now and then, and answers at once again, is waited for a second again when it
// goes silent. Planted, it is waited for longer for the rest of the leader's term.
func TestAGroupThatServesAgainIsWaitedForASecondAgain(t *testing.T) {
	t.Parallel()
	if w := patienceAfterStalls(t, purgePlants{}); w > PurgePatience {
		t.Errorf("after 12 files purged with every punch answered at once a group is still waited for %d s", w/1_000_000)
	}
	if w := patienceAfterStalls(t, purgePlants{keepPatience: true}); w <= PurgePatience {
		t.Errorf("planted, every group is waited for %d s", w/1_000_000)
	}
}

func patienceAfterStalls(t *testing.T, p purgePlants) (worst core.Tick) {
	r := newPurgeRunOf(t, 0, p, runDisk{replicas: 1})
	r.files = 24
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i += 2 {
		l := r.answersLate(2 * PurgePatience)
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
		r.until(3*PurgePatience, func() bool { l.deliver(); return false })
		r.hold = nil
		for _, h := range l.held {
			r.s.Node(h.node).Call(h.from, func(_ *core.Context, acts []core.Action) []core.Action { return append(acts, h.a) })
		}
		if !r.until(200*PurgePatience, r.purged) {
			t.Fatalf("file %d is not purged", i)
		}
		r.until(100*PurgePatience, func() bool { return false })
	}
	for i := 1; i < 24; i += 2 {
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
		if !r.until(60*PurgePatience, r.purged) {
			t.Fatalf("file %d is not purged", i)
		}
	}
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				continue
			}
			for _, pc := range dm.dl.D.ph.clients {
				for _, s := range pc.silent {
					worst = max(worst, s.patience)
				}
			}
		}
	}
	return worst
}

// Placement groups that answer reads and no punch cost the other files a fifth of the purger's time at most, however
// many: here every one of the other nodes, beside a first wait each.
func TestGroupsThatAnswerReadsAndNoPunchLeaveThePurgerTime(t *testing.T) {
	t.Parallel()
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
	r.files = 60
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	r.hold = func(dm *devMachine, a *core.Action) bool {
		k, err := chunkstore.Peek(a.Msg.Inline())
		return err == nil && k == chunkstore.KindReply && a.Peer.Node >= firstStore && a.Peer.Node < firstStore+uint32(len(r.ns))
	}
	for i := 0; i < r.files; i += 2 {
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
	}
	busy, total := core.Tick(0), core.Tick(0)
	last := r.s.Time()
	r.until(400*PurgePatience, func() bool {
		now := r.s.Time()
		if dm, _ := r.leader(); dm != nil {
			for _, pc := range dm.dl.D.ph.clients {
				if len(pc.sent) > 0 {
					busy += now - last
				}
			}
			total += now - last
		}
		last = now
		return false
	})
	groups := 0
	if dm, _ := r.leader(); dm != nil {
		for _, pc := range dm.dl.D.ph.clients {
			groups = max(groups, len(pc.silent))
		}
	}
	t.Logf("%d groups answer no punch: the purger waited for one %d%% of %d s", groups, 100*busy/total, total/1_000_000)
	if groups < 2 {
		t.Fatalf("%d groups answer no punch", groups)
	}
	if busy > total/4 {
		t.Errorf("%d groups that answer no punch take %d%% of the purger's time", groups, 100*busy/total)
	}
}

// awayFrom splits the run's files into those with a chunk on node and those with none.
func (r *purgeRun) awayFrom(node uint32) (on, off []int) {
	for i := range r.files {
		if r.onDisk(i, node) {
			on = append(on, i)
		} else {
			off = append(off, i)
		}
	}
	return on, off
}

func (r *purgeRun) notLeader() (node uint32) {
	lead, _ := r.leader()
	for _, sr := range r.ns {
		if sr.id != lead.sr.id {
			node = sr.id
		}
	}
	return node
}

func (r *purgeRun) stillPurging(files []int) (n int) {
	for _, i := range files {
		if r.purging(i) {
			n++
		}
	}
	return n
}

// afterGrace purges file i and so waits out its owner's grace period, in which no truncated file is.
func (r *purgeRun) afterGrace(i int) {
	if err := r.change(i); err != nil {
		r.t.Fatal(err)
	}
	if !r.until(200*PurgePatience, func() bool { return !r.purging(i) }) {
		r.t.Fatalf("file %d is not purged", i)
	}
	r.until(PurgePatience, func() bool { return false })
}

// Many files on a few placement groups that answer nothing cost the files behind them one wait a group, not one a file.
func TestASilentGroupCostsOneWaitHoweverManyFiles(t *testing.T) {
	t.Parallel()
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
	r.files = 60
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	r.files--
	r.afterGrace(r.files)
	node := r.notLeader()
	on, off := r.awayFrom(node)
	if len(on) < 25 || len(off) == 0 {
		t.Fatalf("%d files on node %d, %d not", len(on), node, len(off))
	}
	r.hold = func(dm *devMachine, a *core.Action) bool {
		k, err := chunkstore.Peek(a.Msg.Inline())
		return err == nil && (k == chunkstore.KindReply || k == chunkstore.KindReadReply) && dm.sr.id == node && a.Peer.Node != node && a.Peer.Node >= firstStore
	}
	waited, last := core.Tick(0), r.s.Time()
	spend := func() bool {
		now := r.s.Time()
		if dm, _ := r.leader(); dm != nil {
			for _, pc := range dm.dl.D.ph.clients {
				if len(pc.sent) > 0 {
					waited += now - last
				}
			}
		}
		last = now
		return false
	}
	for _, i := range append(on, off...) {
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
		r.until(PurgePatience/2, spend)
	}
	r.until(5*PurgePatience, spend)
	if n := r.stillPurging(off); n != 0 {
		t.Errorf("%d of the %d files on groups that serve are left", n, len(off))
	}
	t.Logf("%d files on silent groups: the purger waited for punches %d ms in all", len(on), waited/1000)
	if groups := core.Tick(r.pgs); waited > (groups+2)*PurgePatience {
		t.Errorf("%d files on at most %d silent groups had the purger wait %d ms", len(on), groups, waited/1000)
	}
}

// A file left as its placement group is below min_live is tried again on the table that has the group serve, not only
// after PurgeRetry.
func TestAFileLeftIsTriedAgainOnTheTableThatServesIt(t *testing.T) {
	t.Parallel()
	worst := core.Tick(0)
	for k := range core.Tick(4) {
		r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
		if err := r.prepare(); err != nil {
			t.Fatal(err)
		}
		r.files--
		r.afterGrace(r.files)
		node := r.notLeader()
		on, _ := r.awayFrom(node)
		down := 40*Interval + k*2_500_000
		back := r.s.Time() + down
		r.s.CrashFor(node, down)
		for _, i := range on {
			if err := r.change(i); err != nil {
				t.Fatal(err)
			}
		}
		served := core.Tick(0)
		serves := func() bool {
			dm, _ := r.leader()
			if dm == nil || r.s.Time() < back {
				return false
			}
			for _, i := range on {
				for x := range uint32(fileChunks) {
					if _, ok := dm.dl.D.rep.Table().PGOf(1, core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: x}); !ok {
						return false
					}
				}
			}
			return true
		}
		if !r.until(down+settleWithin, serves) {
			t.Fatalf("no table serves the files again")
		}
		served = r.s.Time()
		if !r.until(3*10*PurgePatience, r.purged) {
			t.Fatalf("the files are not purged")
		}
		worst = max(worst, r.s.Time()-served)
	}
	t.Logf("purged at most %d ms after the table that serves the files", worst/1000)
	if worst > 5*PurgePatience {
		t.Errorf("a file left waited %d ms after the table that serves it", worst/1000)
	}
}
