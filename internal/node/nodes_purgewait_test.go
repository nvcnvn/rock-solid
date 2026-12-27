package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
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

// notLeader is a node of one disk that does not lead the group, so that files enough have a chunk there and none, once the group has
// three voters and goes on without it.
func (r *purgeRun) notLeader() (node uint32) {
	r.t.Helper()
	if !r.until(settleWithin, func() bool { return r.voters() == 3 }) {
		r.t.Fatal("the filesystem group never had three voters")
	}
	lead := r.leads()
	for _, sr := range r.ns {
		if sr.id != lead.sr.id && len(sr.dms) == 1 {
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
		// unserved is how many of the files have a chunk that the leader's table has no placement group serve, all with no leader.
		unserved := func() (n int) {
			dm, _ := r.leader()
			if dm == nil {
				return len(on)
			}
			for _, i := range on {
				for x := range uint32(fileChunks) {
					if _, ok := dm.dl.D.rep.Table().PGOf(1, core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: x}); !ok {
						n++
						break
					}
				}
			}
			return n
		}
		if !r.until(down/2, func() bool { return unserved() == len(on) }) {
			t.Fatalf("%d of %d files are unserved with node %d down", unserved(), len(on), node)
		}
		for _, i := range on {
			if err := r.change(i); err != nil {
				t.Fatal(err)
			}
		}
		if !r.until(down+settleWithin, func() bool { return r.s.Time() >= back && unserved() == 0 }) {
			t.Fatalf("no table serves the files again")
		}
		served := r.s.Time()
		if !r.until(3*10*PurgePatience, r.purged) {
			t.Fatalf("the files are not purged")
		}
		worst = max(worst, r.s.Time()-served)
	}
	t.Logf("purged at most %d ms after the table that serves the files", worst/1000)
	if worst > 7*PurgePatience {
		t.Errorf("a file left waited %d ms after the table that serves it", worst/1000)
	}
}

// A new table may give a silent group another primary, so a punch to it is waited for again at once, but not while a read of it is unanswered.
func TestANewTableEndsTheSilenceOfTheGroupsThatServeReads(t *testing.T) {
	serves, probed := core.PGID{Pool: 1, Index: 1}, core.PGID{Pool: 1, Index: 2}
	w := punchWaits{next: 100 * PurgePatience, silent: []silentPG{
		{pg: serves, patience: 2 * PurgePatience, silent: true},
		{pg: probed, patience: 2 * PurgePatience, silent: true, probing: true},
	}}
	now := 3 * PurgePatience
	w.newTable(now)
	if w.isSilent(serves) || !w.isSilent(probed) || w.next > now {
		t.Errorf("at %d after a new table: the group that serves silent %v, the one that answers no read silent %v, the next try at %d", now, w.isSilent(serves), w.isSilent(probed), w.next)
	}
}

// A device that takes a newer table ends the silence of its purgers' groups at once, long before their next try.
func TestADevicesNewTableEndsThePurgersSilence(t *testing.T) {
	t.Parallel()
	seeds.Find(t, 0, 10, "a purger that keeps its term until a newer table", func(seed uint64) bool {
		r := newPurgeRunOf(t, seed, purgePlants{}, runDisk{replicas: 1})
		if err := r.prepare(); err != nil {
			t.Fatal(err)
		}
		r.afterGrace(r.files)
		node := r.notLeader()
		_, off := r.awayFrom(node)
		if err := r.change(off[0]); err != nil {
			t.Fatal(err)
		}
		if !r.until(settleWithin, func() bool { return !r.purging(off[0]) }) {
			t.Fatal("a file of the nodes that are up is not purged")
		}
		d := r.leads().dl.D
		if len(d.ph.clients) == 0 {
			return false
		}
		silent, epoch, term := core.PGID{Pool: 1, Index: 1 << 20}, d.rep.Table().Epoch, d.ph.clients[0].term
		pc := &d.ph.clients[0]
		pc.silent = append(pc.silent, silentPG{pg: silent, patience: purgePatienceMax, since: r.s.Time(), silent: true})
		pc.next = r.s.Time() + 1000*PurgePatience
		r.s.CrashFor(node, 40*Interval)
		if !r.until(40*Interval+settleWithin, func() bool { return d.rep.Table().Epoch > epoch }) {
			t.Fatal("no newer table reached the leader's device")
		}
		if len(d.ph.clients) == 0 || d.ph.clients[0].term != term {
			return false
		}
		if d.ph.clients[0].isSilent(silent) {
			t.Errorf("a group is still silent on table %d, newer than %d", d.rep.Table().Epoch, epoch)
		}
		return true
	})
}

// groupOf is the placement group of file i's chunk x, in the control plane's table, and the node of its one member.
func (r *purgeRun) groupOf(i int, x uint32) (pg uint32, node uint32) {
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs := c.Table().Pools[0].PGs
	id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: x}
	pg = core.PGIndexOf(id.Hash(), uint32(len(pgs)))
	return pg, c.Disks()[pgs[pg].Members[0].Disk-1].Node
}

// A placement group that answers one chunk's punch after 3 s and every other at once, as others of it are freed all the
// while, is waited for long enough for that chunk in the end: what it answers at once does not cut the wait short before
// the slow chunk is tried again, though they come first on the list.
func TestASlowChunkOfAPlacementGroupThatServesIsFreed(t *testing.T) {
	t.Parallel()
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
	r.files = 180
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	r.afterGrace(r.files - 1)
	lead := r.leads()
	slow, at, pg := r.files, uint32(fileChunks), uint32(0)
	for at == fileChunks {
		if slow -= 2; slow < 0 {
			t.Fatal("every file is on the leader's node, whose answers the run can't change")
		}
		for x := range uint32(fileChunks) {
			if g, node := r.groupOf(slow, x); node != lead.sr.id {
				at, pg = x, g
			}
		}
	}
	var beside []int
	for i := 0; i < slow; i += 2 {
		for x := range uint32(fileChunks) {
			if g, _ := r.groupOf(i, x); g == pg {
				beside = append(beside, i)
				break
			}
		}
	}
	ids := map[core.RequestID]bool{}
	punch := r.sent
	r.sent = func(dm *devMachine, a *core.Action) {
		punch(dm, a)
		var u chunkstore.Update
		if k, err := chunkstore.Peek(a.Msg.Inline()); err == nil && k == chunkstore.KindPunch && chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) == nil &&
			u.Chunk == (core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(slow)), Index: at}) {
			ids[u.ID] = true
		}
	}
	l := r.answersLate(3 * PurgePatience)
	late := r.hold
	r.hold = func(dm *devMachine, a *core.Action) bool {
		var rp chunkstore.Response
		k, err := chunkstore.Peek(a.Msg.Inline())
		return err == nil && k == chunkstore.KindReply && chunkstore.DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && ids[rp.ID] && late(dm, a)
	}
	if err := r.change(slow); err != nil {
		t.Fatal(err)
	}
	if !r.until(PurgePatience, func() bool { return r.purging(slow) }) {
		t.Fatal("the slow file never came on the list")
	}
	for _, i := range beside {
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
		if r.until(2*PurgePatience, func() bool { l.deliver(); return !r.purging(slow) }) {
			return
		}
	}
	t.Fatalf("file %d is on the list after %d others of its chunk's placement group were freed", slow, len(beside))
}

// While a file waits for a chunk of a dead node, its chunks behind that one are not freed again at each try.
func TestATryOfAFileOnADeadNodeSendsNoPunchBehindItsChunk(t *testing.T) {
	t.Parallel()
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
	r.files = 120
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	dead, lead := r.notLeader(), uint32(0)
	if dm, _ := r.leader(); dm != nil {
		lead = dm.sr.id
	}
	file := -1
	for i := 0; i < r.files; i += 2 {
		_, first := r.groupOf(i, 0)
		_, last := r.groupOf(i, fileChunks-1)
		if first == dead && last != dead && last != lead {
			file = i
		}
	}
	if file < 0 {
		t.Fatal("no file has its first chunk on the dead node and its last on a live one")
	}
	const down = 200 * Interval
	r.s.CrashFor(dead, down)
	if err := r.change(file); err != nil {
		t.Fatal(err)
	}
	r.until(40*PurgePatience, func() bool { return false })
	before := r.punches
	r.until(50*PurgePatience, func() bool { return false })
	if n := r.punches - before; n != 0 || !r.purging(file) {
		t.Errorf("%d punches in 50 s for a file whose first chunk is on a dead node, on the list %v", n, r.purging(file))
	}
}
