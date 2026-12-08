package meta

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// reportRun is a grantRun with no sessions whose pool 1, one copy of 8 PGs of disk class pool, is on
// one disk per class given, each joining the record with class classes[i], and is ready and
// recovered; each step makes up to 8 balance moves.
func reportRun(t *testing.T, pool string, classes ...string) *grantRun {
	r := &grantRun{ctlRun: newCtlRun(t, classes...), blocks: gb(1000), reserve: 8 * mib(64)}
	r.in.Moves = 8
	for i := range classes {
		r.live = append(r.live, gb(1))
		r.in.Disks = append(r.in.Disks, chunkstore.Disk{ID: uint32(i + 1), Node: uint32(i), Blocks: r.blocks, Live: gb(1)})
	}
	sp := spec(1, 8)
	sp.MinLive, sp.DiskClass = new(1), pool
	if err := r.ctl.SetPool(1, sp, r.in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(r.inputs())
	r.opened()
	r.tick(FillCover)
	r.fills()
	r.recover()
	return r
}

// recover reports every PG's current interval recovered and steps the leader until it proposes nothing.
func (r *grantRun) recover() {
	r.heal(true)
	for r.settle(r.inputs()) {
	}
}

// leads sends node's heartbeat naming the PGs it leads.
func (r *grantRun) leads(node uint32, ls ...chunkstore.LeadState) {
	r.event(node, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Leads: ls}))
}

// conditions steps the leader and returns pool 1's conditions.
func (r *grantRun) conditions() *chunkstore.Conditions {
	r.t.Helper()
	for r.settle(r.inputs()) {
	}
	_, c, ok := r.ctl.Capacity(1)
	if !ok {
		r.t.Fatal("pool 1 not ready")
	}
	return c
}

// A drained disk's PG with no active report for its interval goes Stuck and Blocked, Stopped, after
// StuckAfter; once its primary reports copies lacking it is no longer Stopped, and it clears when
// the copies lacking fall.
func TestALeavingMemberGoesStuckAndClearsWhenItCopies(t *testing.T) {
	r := reportRun(t, "", "", "", "")
	r.run(2 * chunkstore.StuckAfter)
	if err := r.ctl.Drain(1, true); err != nil {
		t.Fatal(err)
	}
	r.conditions()
	pgs := r.ctl.Table().Pools[0].PGs
	i := slices.IndexFunc(pgs, func(e chunkstore.PGEntry) bool {
		return slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving })
	})
	if i < 0 {
		t.Fatal("the drain left no leaving member")
	}
	pg, iv := uint32(i), pgs[i].Interval
	if c := r.conditions(); slices.Contains(c.Stuck, pg) {
		t.Fatalf("PG %d Stuck at once: %+v", pg, c)
	}
	r.run(chunkstore.StuckAfter)
	c := r.conditions()
	b := slices.IndexFunc(c.Blocked, func(b chunkstore.BlockedPG) bool { return b.PG == pg })
	if !slices.Contains(c.Stuck, pg) || b < 0 || !c.Blocked[b].Stopped {
		t.Fatalf("PG %d not Stuck and Blocked, Stopped, after StuckAfter: %+v", pg, c)
	}
	lead := chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: pg}, PGCount: uint32(len(pgs)), Interval: iv, Active: true, Lacking: 5, Short: 1}
	r.leads(1, lead)
	c = r.conditions()
	b = slices.IndexFunc(c.Blocked, func(b chunkstore.BlockedPG) bool { return b.PG == pg })
	if !slices.Contains(c.Stuck, pg) || b < 0 || c.Blocked[b].Stopped {
		t.Fatalf("PG %d with its primary's report: %+v", pg, c)
	}
	lead.Lacking = 3
	r.leads(1, lead)
	if c := r.conditions(); slices.Contains(c.Stuck, pg) {
		t.Fatalf("PG %d still Stuck after its copies lacking fell: %+v", pg, c)
	}
}

// An active report of unfound chunks Blocks its PG with that count, not Stuck, until a report of
// none; reports naming a PG or pool the table does not have are dropped.
func TestAReportOfUnfoundChunksBlocksItsPG(t *testing.T) {
	r := reportRun(t, "", "", "", "")
	iv := r.ctl.Table().Pools[0].PGs[2].Interval
	n := uint32(len(r.ctl.Table().Pools[0].PGs))
	r.leads(0,
		chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: 2}, PGCount: n, Interval: iv, Active: true, Unfound: 2, Chunks: []core.ChunkID{{Index: 1}, {Index: 2}}},
		chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: 99}, PGCount: 128, Interval: 1, Active: true, Unfound: 1, Chunks: []core.ChunkID{{}}},
		chunkstore.LeadState{PG: core.PGID{Pool: 7}, PGCount: 1, Interval: 1, Active: true, Unfound: 1, Chunks: []core.ChunkID{{}}})
	c := r.conditions()
	if len(c.Stuck) != 0 || len(c.Blocked) != 1 || c.Blocked[0].PG != 2 || c.Blocked[0].Unfound != 2 || c.Blocked[0].Stopped {
		t.Fatalf("conditions %+v, want PG 2 Blocked with 2 unfound", c)
	}
	r.leads(0, chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: 2}, PGCount: n, Interval: iv, Active: true})
	if c := r.conditions(); len(c.Blocked) != 0 {
		t.Fatalf("conditions %+v once the chunks are found", c)
	}
}

// A disk's class is the one it joined the record with, for placement and figures; a restarted node
// opening a disk under another class moves no PG and changes no figure.
func TestADiskClassIsSetWhenItJoins(t *testing.T) {
	r := reportRun(t, "ssd", "ssd", "ssd", "hdd")
	f, _, _ := r.ctl.Capacity(1)
	if members(r.ctl.Table(), 3) != 0 || slices.ContainsFunc(f.Disks, func(d chunkstore.DiskFigures) bool { return d.ID == 3 }) {
		t.Fatalf("disk 3, of class hdd, used by an ssd pool: figures %+v", f.Disks)
	}
	if members(r.ctl.Table(), 1) == 0 || r.disk(1).Class != "ssd" {
		t.Fatalf("disk 1 holds no PG, or its committed entry %+v has no class", r.disk(1))
	}
	table, figures := fmt.Sprint(r.ctl.Table().Pools[0].PGs), fmt.Sprint(*f)
	r.classes = []string{"hdd", "ssd", "ssd"}
	r.opened()
	r.conditions()
	f, _, _ = r.ctl.Capacity(1)
	if got := fmt.Sprint(r.ctl.Table().Pools[0].PGs); got != table {
		t.Fatalf("a class flip moved PGs:\n%s\nwas\n%s", got, table)
	}
	if got := fmt.Sprint(*f); got != figures {
		t.Fatalf("a class flip changed the figures:\n%s\nwas\n%s", got, figures)
	}
}

// A new leader steps before every disk of a classed pool has sent a heartbeat; the classes it
// loaded with the record keep every PG where it was.
func TestAFailoverKeepsAClassedPoolsPGs(t *testing.T) {
	for _, heard := range []int{0, 1} {
		r := reportRun(t, "ssd", "ssd", "ssd", "ssd")
		table := fmt.Sprint(r.ctl.Table().Pools[0].PGs)
		r.failover()
		r.hearAll()
		for n := range heard {
			r.event(uint32(n), chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: logOf(uint32(n)), Fill: r.live[n]}}}))
		}
		r.opened()
		for r.settle(r.inputs()) {
		}
		if got := fmt.Sprint(r.ctl.Table().Pools[0].PGs); got != table {
			t.Fatalf("%d disks heard: a failover moved PGs:\n%s\nwas\n%s", heard, got, table)
		}
	}
}

// A pool's disk_class changes under data, from ssd or from none: each member on a disk not of class
// hdd, up and maybe the PG's only copy, leaves beside its replacement and goes only on a recovered
// report, as a drain moves it, until every member is on a disk of class hdd; an emptied ssd disk is
// then removed with no drain, as no pool takes its class.
func TestADiskClassChangeMovesMembersOffBeforeDroppingThem(t *testing.T) {
	for _, c := range []struct {
		rep   int
		class string
	}{{1, "ssd"}, {3, ""}} {
		t.Run(fmt.Sprint("rep", c.rep), func(t *testing.T) {
			if err := classChange(t, c.rep, c.class, false); err != "" {
				t.Fatal(err)
			}
		})
	}
}

// The epoch model's neg-replace-up: with disks of another class out of the pool's inputs, refill
// deletes an up member in the table that adds its replacement.
func TestPlantedReplaceUpDeletesAnUpMember(t *testing.T) {
	if err := classChange(t, 1, "ssd", true); err == "" {
		t.Fatal("replaceUp planted, and every member left on a recovered report")
	}
}

// classChange runs a rep-copy pool of disk class class on disks ssd, ssd, hdd, hdd, hdd, changes its
// class to hdd, and reports every PG recovered after each table until none follows; it gives the
// first table that drops a member not leaving, else fails t unless every member ends on an hdd disk.
func classChange(t *testing.T, rep int, class string, replaceUp bool) string {
	r := reportRun(t, class, "ssd", "ssd", "hdd", "hdd", "hdd")
	r.ctl.plant.replaceUp = replaceUp
	if rep > 1 {
		if err := r.ctl.SetPool(1, chunkstore.PoolSpec{Replicas: &rep}, r.in.Disks); err != nil {
			t.Fatal(err)
		}
		r.recover()
	}
	if err := r.ctl.SetPool(1, chunkstore.PoolSpec{DiskClass: "hdd"}, r.in.Disks); err != nil {
		t.Fatalf("the class change was refused: %v", err)
	}
	before := slices.Clone(r.ctl.Table().Pools[0].PGs)
	for i := 0; ; i++ {
		if i == 100 {
			t.Fatalf("still moving after %d tables: %v", i, r.ctl.Table().Pools[0].PGs)
		}
		r.heal(true)
		if !r.settle(r.inputs()) {
			break
		}
		after := r.ctl.Table().Pools[0].PGs
		for j, b := range before {
			for _, m := range b.Members {
				if !m.Leaving && !slices.ContainsFunc(after[j].Members, func(x chunkstore.Member) bool { return x.Disk == m.Disk }) {
					return fmt.Sprintf("PG %d: up member on disk %d deleted in one table: %v -> %v", j, m.Disk, b.Members, after[j].Members)
				}
			}
		}
		before = slices.Clone(after)
	}
	for j, e := range before {
		if len(e.Members) != rep || slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk < 3 || m.Leaving }) {
			t.Fatalf("PG %d settled on %v, not %d members of class hdd", j, e.Members, rep)
		}
	}
	if err := r.ctl.Remove(r.now, 1); err != nil {
		t.Fatalf("removing emptied disk 1 of class ssd, which no pool takes, answered %v", err)
	}
	return ""
}

// An empty ssd disk's removal is staged while no pool takes ssd, then a pool change to ssd is
// staged before the Step: the removal is refused and the disk stays, or it commits with no
// refusal, never both.
func TestARemoveAStagedClassChangeRefusesDoesNotCommit(t *testing.T) {
	r := reportRun(t, "hdd", "ssd", "hdd", "hdd")
	if err := r.ctl.Remove(r.now, 1); err != nil {
		t.Fatalf("removing empty disk 1 of class ssd, which no pool takes, answered %v", err)
	}
	if err := r.ctl.SetPool(1, chunkstore.PoolSpec{DiskClass: "ssd"}, r.in.Disks); err != nil {
		t.Fatal(err)
	}
	err := r.stepOnce()
	refused := errors.Is(err, ErrNotDrained)
	for r.settle(r.inputs()) {
	}
	if refused && r.disk(1).Gone {
		t.Fatalf("the Step refused disk 1's removal (%v), and the disk record has it gone", err)
	}
}

// A drained disk's removal is staged while its undrain's table, which places on it again, is
// pending: the next Step refuses the removal, and the disk stays.
func TestARemoveRefusedOnceAPendingTableNamesTheDiskDoesNotCommit(t *testing.T) {
	r := reportRun(t, "", "", "", "")
	if err := r.ctl.Drain(1, true); err != nil {
		t.Fatal(err)
	}
	for r.heal(true); r.settle(r.inputs()); r.heal(true) {
	}
	if err := r.ctl.Drain(1, false); err != nil {
		t.Fatal(err)
	}
	if !r.propose(r.inputs()) {
		t.Fatal("the undrain proposed no table")
	}
	if err := r.ctl.Remove(r.now, 1); err != nil {
		t.Fatalf("removing drained disk 1, no PG of the committed table naming it, answered %v", err)
	}
	r.answer()
	r.c.agree()
	if naming(r.ctl.Table(), 1, true) == 0 {
		t.Fatal("the undrain's table placed nothing on disk 1")
	}
	if err := r.stepOnce(); !errors.Is(err, ErrNotDrained) {
		t.Fatalf("the Step after the undrain's table answered %v, not the removal refused", err)
	}
	for r.heal(true); r.settle(r.inputs()); r.heal(true) {
	}
	if r.disk(1).Gone {
		t.Fatal("disk 1's removal was refused while the undrain's table named it, and the disk record has it gone")
	}
}

// stepOnce steps the leader once, committing what it proposes, and returns the Step's error.
func (r *grantRun) stepOnce() error {
	var out ControlOutput
	r.token++
	err := r.ctl.Step(r.inputs(), r.token, &out)
	if out.Propose {
		r.txn = out.Txn
		r.c.txn(r.l, r.txn, r.token)
		r.answer()
		r.c.agree()
	}
	return err
}
