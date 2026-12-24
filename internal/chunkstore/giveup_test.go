package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Peering of a PG given up still reaches the intervals since: Z, acknowledged on member B alone while A was in maintenance,
// is kept when A leads with B in maintenance. With skipPastGiveUp, A's peering skips B's interval and Z reads back lost.
func TestPeeringPastAGiveUpKeepsLaterWrites(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		r, ch := twoLost(t)
		giveUpAndWrite(t, r, ch, false)
		plantAll(r.c, func(p *replicaPlants) { p.skipPastGiveUp = plant })
		r.c.planted = plant
		ms := r.members()
		a, b := ms[0].Disk, ms[1].Disk
		r.lose(a)
		r.a.maint = map[uint32]bool{a: true}
		r.tick(2_000_000)
		z := bytes.Repeat([]byte{0x44}, core.BlockSize)
		if rp, ok := r.answered(r.c.write(pg0, ch, 0, z), 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("Z with %d in maintenance answered %+v, %v", a, rp, ok)
		}
		r.back(a)
		r.lose(b)
		r.a.maint = map[uint32]bool{b: true}
		r.tick(2_000_000)
		rp, got := r.read(ch)
		if lost := rp.Status == StatusOK && got[0] != 0x44; lost != plant {
			t.Fatalf("skipPastGiveUp %v: with %d in maintenance, Z reads %+v %#x", plant, b, rp, got)
		}
		if plant {
			continue
		}
		r.back(b)
		r.a.maint = nil
		r.tick(2_000_000)
		if rp, got := r.read(ch); rp.Status != StatusOK || got[0] != 0x44 {
			t.Fatalf("with %d back, Z reads %+v %#x", b, rp, got)
		}
	}
}

// A give-up commits only where something is lost: with nothing unfound (found), with a member down whose disk may return
// (candidate), or on an interval that has not activated while its peering reaches every interval it needs (not stopped),
// it is refused. Planted, each commits and gives up X, which a disk left holds.
func TestPlantedGiveUpBugsLoseWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		plant   func(*placementPlants)
		refused error
		run     func(t *testing.T, plant func(*authority)) (*soleRun, error)
	}{
		{"found", func(p *placementPlants) { p.giveUpFound = true }, ErrNothingLost, giveUpFound},
		{"candidate", func(p *placementPlants) { p.giveUpWithCandidate = true }, ErrGiveUpCandidate, giveUpWithCandidate},
		{"not stopped", func(p *placementPlants) { p.giveUpNotStopped = true }, ErrNothingLost, giveUpNotStopped},
	} {
		if _, err := tc.run(t, nil); !errors.Is(err, tc.refused) {
			t.Fatalf("%s: give-up returned %v, want %v", tc.name, err, tc.refused)
		}
		r, err := tc.run(t, func(a *authority) { tc.plant(&a.plant) })
		if err != nil {
			t.Fatalf("%s planted: give-up returned %v", tc.name, err)
		}
		r.tick(1_000_000)
		if r.c.found == nil || !strings.Contains(r.c.found.Error(), invOnlyLost) {
			t.Fatalf("%s planted: found %v", tc.name, r.c.found)
		}
	}
}

// giveUpFound gives up PG 0 with X on both members and nothing unfound.
func giveUpFound(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.tick(2_000_000)
	return r, r.giveUp()
}

// giveUpWithCandidate gives up PG 0 with X unfound on its refilled members, while both old disks holding X are down, not declared lost.
func giveUpWithCandidate(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.recovery(false)
	ms := r.members()
	r.lose(ms[1].Disk)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(ms[0].Disk)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 2_000_000)
	return r, r.giveUp()
}

// giveUpNotStopped gives up PG 0 as an operator's edit replaces a member holding X, before the new interval activates.
func giveUpNotStopped(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.tick(2_000_000)
	ms := r.members()
	d := uint32(1)
	for slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d }) {
		d++
	}
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{ms[0].Disk, d}}}
	r.publish()
	return r, r.giveUp()
}

// giveUpAndWrite gives up PG 0 through the authority, which the PG then peers past, and writes ch's second block, which
// reads back, after its first as zeros if dropped.
func giveUpAndWrite(t *testing.T, r *soleRun, ch core.ChunkID, dropped bool) {
	t.Helper()
	k := r.c.table.Entry(pg0).Interval
	if err := r.giveUp(); err != nil {
		t.Fatal(err)
	}
	if e := r.c.table.Entry(pg0); e.Interval != k+1 || e.givenUp() != k {
		t.Fatalf("after the give-up of %d: %+v", k, e)
	}
	data := bytes.Repeat([]byte{0x33}, core.BlockSize)
	if rp, ok := r.answered(r.c.write(pg0, ch, core.BlockSize, data), 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("a write after the give-up answered %+v, %v", rp, ok)
	}
	rp, got := r.readLen(ch, 2*core.BlockSize)
	if rp.Status != StatusOK || !bytes.Equal(got[core.BlockSize:], data) || dropped && !bytes.Equal(got[:core.BlockSize], make([]byte, core.BlockSize)) {
		t.Fatalf("read after the give-up %+v", rp)
	}
}

// A member that holds nothing of a given-up chunk but lists Z, written after the give-up, keeps that listing across a
// restart, whose first table names the give-up again: with every disk that held Z declared lost, Z reads unfound.
func TestARestartKeepsTheListingOfAWriteAfterAGiveUp(t *testing.T) {
	t.Parallel()
	r, ch, _ := refillRun(t, 2, 2, 5, nil, "")
	r.watch()
	r.recovery(false)
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, d1)
	r.declare(t, d2)
	r.tick(10_000_000)
	if err := r.giveUp(); err != nil {
		t.Fatal(err)
	}
	r.tick(3_000_000)
	ms = r.members()
	a, b := ms[0].Disk, ms[1].Disk
	r.lose(a)
	r.a.maint = map[uint32]bool{a: true}
	r.tick(2_000_000)
	z := bytes.Repeat([]byte{0x44}, core.BlockSize)
	if rp, ok := r.answered(r.c.write(pg0, ch, 0, z), 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("Z answered %+v, %v", rp, ok)
	}
	r.recovery(false)
	r.back(a)
	r.a.maint = nil
	r.tick(3_000_000)
	na := r.c.node(a)
	if x, _ := r.c.reps[na].Store().Index().Chunk(testPool, ch); x.ListedIn == 0 || x.Version != 0 {
		t.Fatalf("disk %d holds %+v, not only a listing of Z", a, x)
	}
	r.lose(b)
	r.tick(2_000_000)
	r.c.s.CrashRandom(uint32(na))
	r.c.s.Restart(uint32(na))
	r.tick(5_000_000)
	if x, _ := r.c.reps[na].Store().Index().Chunk(testPool, ch); x.ListedIn == 0 {
		t.Fatalf("disk %d lost its listing of Z across a restart: %+v", a, x)
	}
	r.declare(t, b)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 10_000_000)
	if rp, _ := r.read(ch); rp.Status == StatusOK {
		t.Fatalf("Z, acknowledged after the give-up and held by no disk left, reads OK, not unfound")
	}
}

// A give-up staged with an edit that replaces every member is left out of that table, so its peering reaches the interval
// that holds Y, a chunk the give-up does not record, and Y reads as written. The record is forced, standing for one
// CheckGiveUp passed the step before.
func TestAGiveUpWithAnEditKeepsTheChunksItDoesNotRecord(t *testing.T) {
	t.Parallel()
	r, x, _ := refillRun(t, 2, 2, 5, nil, "")
	r.tick(2_000_000)
	y := chunkIn(pg0, 1, 1)
	if rp, ok := r.answered(r.c.write(pg0, y, 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("Y answered %+v, %v", rp, ok)
	}
	r.tick(2_000_000)
	ms := r.members()
	var spare []uint32
	for d := uint32(1); d <= 5 && len(spare) < 2; d++ {
		if d != ms[0].Disk && d != ms[1].Disk {
			spare = append(spare, d)
		}
	}
	clear(r.acked)
	clear(r.c.updated)
	r.a.edits = []Edit{{PG: pg0, Disks: spare}}
	k := r.c.table.Entry(pg0).Interval
	r.a.giveUps = []PGGiveUp{{PG: pg0, GiveUp: GiveUp{Interval: k, Drop: true, Chunks: []core.ChunkID{x}}}}
	r.recovery(false)
	r.publish()
	if e := r.c.table.Entry(pg0); len(e.GiveUps) != 0 {
		t.Fatalf("the edit's table records %+v", e.GiveUps)
	}
	r.tick(5_000_000)
	if rp, got := r.read(y); rp.Status == StatusOK && got[0] != 0x22 {
		t.Fatalf("Y reads %#x", got[0])
	}
}

// A rep2 pool of 5 disks takes writes to three chunks while disks, its members more often, are cut off and come back,
// are declared lost, and restart, and recovery stops and starts, and an operator gives up PG 0 at random through the leader's check, which commits only for a stopped or an
// unfound interval: no give-up loses what a disk left holds, and a chunk written since every give-up covering its
// newest acknowledged version never reads as zeros. A run of its own seeds fails if none gives up.
func TestGiveUpsUnderFaultsLoseOnlyWhatIsLost(t *testing.T) {
	t.Parallel()
	var runs, gave int
	seeds.Run(t, 0, 20, func(seed uint64) {
		runs++
		n, err := giveUpRun(t, seed)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		gave += n
	})
	t.Logf("%d seeds, %d give-ups committed", runs, gave)
	if seeds.Default() && gave == 0 {
		t.Fatalf("none of %d seeds gave up", runs)
	}
}

// Seed 1136 of TestGiveUpsUnderFaultsLoseOnlyWhatIsLost: disks 4 and 5 hold the chunk's newest acknowledged version
// when they are declared lost, and members 1 and 2 list it, so it is unfound; disk 3, out of the PG, still holds a
// version written before it, which serves no acknowledged write the newest superseded.
func TestGiveUpRunSeed1136AStaleCopyIsNotStranded(t *testing.T) {
	t.Parallel()
	if _, err := giveUpRun(t, 1136); err != nil {
		t.Fatal(err)
	}
}

// Seed 6031 of TestGiveUpsUnderFaultsLoseOnlyWhatIsLost: disk 3, removed from the PG at interval 7, keeps version
// 0x100000001 of chunk 0 when interval 16 is given up for chunk 2, unfound; up members 1 and 2 hold that version too,
// so the give-up loses nothing of it.
func TestGiveUpRunSeed6031ARemovedDisksCopyIsNotLost(t *testing.T) {
	t.Parallel()
	if _, err := giveUpRun(t, 6031); err != nil {
		t.Fatal(err)
	}
}

// Issue #182: X, acknowledged on members A and B, stays whole on A, cut off, after a refill C takes its place. W, a
// write to X that the primary B logs while C is cut off, is never acknowledged, but the peering of the interval that
// refills D keeps it, so D and C, back, list X for it. B is declared lost: X is unfound, its acknowledged version still
// whole on A outside the PG and on C under W, a version peering kept above it. A's copy strands nothing, and a give-up
// reverts X to its acknowledged version, which C holds whole.
func TestACopyBelowAKeptVersionIsNotStranded(t *testing.T) {
	t.Parallel()
	r, x, v := refillRunOn(t, 2, 2, 5, nil, "", true)
	ms := r.members()
	a := ms[0].Disk
	r.lose(a)
	r.tick(DegradedRefillAfter + 10_000_000)
	ms = r.members()
	if len(ms) != 2 || slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == a }) || len(r.holders(x, v)) != 2 {
		t.Fatalf("after %d was cut off: members %v, holders of X %v", a, ms, r.holders(x, v))
	}
	b, c := ms[0].Disk, ms[1].Disk
	r.lose(c)
	w := r.c.write(pg0, x, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	r.c.runFor(5_000)
	r.recovery(false)
	r.tick(DegradedRefillAfter + 10_000_000)
	if rp, ok := r.c.cl.replies[w]; ok && rp.Status == StatusOK {
		t.Fatalf("W, with %d cut off, answered %+v", c, rp)
	}
	r.back(c)
	r.tick(5_000_000)
	r.lose(b)
	r.tick(10_000_000)
	if err := r.lost(b); err != nil {
		t.Fatal(err)
	}
	r.c.declared = map[uint32]bool{b: true}
	r.tick(10_000_000)
	for _, m := range r.members() {
		if got, _ := r.c.reps[r.c.node(m.Disk)].Store().Index().Chunk(testPool, x); got.ListedIn == 0 {
			t.Fatalf("member %d of %v lists nothing of X: %+v", m.Disk, r.members(), got)
		}
	}
	if got, _ := r.c.reps[r.c.node(a)].Store().Index().Chunk(testPool, x); got.Whole != v || got.ListedIn != 0 {
		t.Fatalf("disk %d holds %+v of X, not %#x whole", a, got, v)
	}
	if rp, _ := r.read(x); rp.Status == StatusOK {
		t.Fatalf("X, kept at W and held by no disk left, reads OK")
	}
	if err := r.giveUp(); err != nil {
		t.Fatal(err)
	}
	r.recovery(true)
	r.tick(5_000_000)
	if rp, got := r.read(x); rp.Status != StatusOK || len(got) == 0 || got[0] != 0x11 {
		t.Fatalf("X, given up, reads %+v, %d bytes, not its acknowledged 0x11", rp, len(got))
	}
}

// Each give-up bug planted in the control plane's check breaks invOnlyLost in the seeded give-up run, at the first of
// seeds 0-39 to break it: giveUpFound at seed 0 (all 40), giveUpWithCandidate at 10 (1 of 40), giveUpNotStopped at 13
// (1 of 40).
func TestPlantedGiveUpBugsBreakTheGiveUpRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	defer func() { plantGiveUp = placementPlants{} }()
	for _, tc := range []struct {
		name string
		seed uint64
		n    int
		bug  placementPlants
	}{
		{"found", 0, seeds.For(99, 99), placementPlants{giveUpFound: true}},
		{"candidate", 10, seeds.For(1, 100), placementPlants{giveUpWithCandidate: true}},
		{"not stopped", 13, seeds.For(1, 99), placementPlants{giveUpNotStopped: true}},
	} {
		plantGiveUp = tc.bug
		if !seeds.Catch(t, &budget, tc.seed, tc.n, func(seed uint64) (bool, error) {
			_, err := giveUpRun(t, seed)
			return breaks(err, invOnlyLost)
		}) {
			t.Errorf("%s: no seed of %d from %d broke %q", tc.name, tc.n, tc.seed, invOnlyLost)
		}
	}
}

// giveUpStopped has an operator give up PG 0 if every disk its peering could learn the newest writes from is declared lost,
// as only they can have it serve again, and reports how many give-ups that took. Any other PG has to serve without one.
func (r *soleRun) giveUpStopped() (int, error) {
	e := r.c.table.Entry(pg0)
	declared := func(d uint32) bool { return r.c.declared[d] }
	if e.Activated == e.Interval || !e.stopped(declared, declared) {
		return 0, nil
	}
	if err := r.giveUp(); err != nil {
		return 0, fmt.Errorf("PG 0, stopped with %v declared lost, is not given up: %w", r.c.declared, err)
	}
	return 1, nil
}

// serves is the cluster's serves with the control plane's tables going on.
func (r *soleRun) serves() error {
	published := r.c.s.Time()
	return r.c.serves(func() {
		if r.c.s.Time() >= published+sec {
			published = r.c.s.Time()
			r.publish()
		}
	}, nil)
}

// Both members of PG 0's last activated interval are declared lost, and refills take their places: nothing left can say
// what they acknowledged, so the PG serves no request until an operator gives it up, and then serves.
func TestAPGWhoseMembersAreAllLostServesOnceGivenUp(t *testing.T) {
	t.Parallel()
	for _, operator := range []bool{false, true} {
		r, _, _ := refillRunOn(t, 2, 2, 5, nil, "", true)
		r.c.declared = map[uint32]bool{}
		ms := r.members()
		for _, m := range ms {
			r.lose(m.Disk)
		}
		r.tick(DegradedRefillAfter)
		for _, m := range ms {
			if err := r.lost(m.Disk); err != nil {
				t.Fatal(err)
			}
			r.c.declared[m.Disk] = true
		}
		r.tick(2 * DegradedRefillAfter)
		if operator {
			if n, err := r.giveUpStopped(); n != 1 || err != nil {
				t.Fatalf("%d give-ups, %v", n, err)
			}
		}
		if err := r.serves(); operator && err != nil || !operator && (err == nil || !strings.Contains(err.Error(), "still unanswered")) {
			t.Fatalf("given up %v: the PG's requests ended with %v", operator, err)
		}
	}
}

func giveUpRun(t *testing.T, seed uint64) (int, error) {
	rng := core.NewRand(seed)
	r, _, _ := refillRunOn(t, 2, 2, 5, nil, "", true)
	r.c.planted = true
	chunks := []core.ChunkID{chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1), chunkIn(pg0, 1, 2)}
	pick := func(ok func(d uint32) bool) uint32 {
		var ds []uint32
		for d := uint32(1); d <= 5; d++ {
			if ok(d) {
				ds = append(ds, d)
			}
		}
		if len(ds) == 0 {
			return 0
		}
		return ds[rng.Below(uint64(len(ds)))]
	}
	gave := 0
	for range 60 {
		switch [...]int{0, 0, 2, 2, 3, 4, 4, 5, 6, 6, 7}[rng.Below(11)] {
		case 0:
			ch := chunks[rng.Below(uint64(len(chunks)))]
			r.answered(r.c.write(pg0, ch, 0, bytes.Repeat([]byte{byte(rng.Range(1, 255))}, core.BlockSize)), 5_000_000)
		case 2:
			member := func(d uint32) bool {
				return slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == d })
			}
			if len(r.isolated) < 2 {
				if d := pick(func(d uint32) bool { return !r.isolated[d] && (member(d) || rng.Chance(1, 3)) }); d != 0 {
					r.lose(d)
				}
			}
		case 3:
			if d := pick(func(d uint32) bool { return r.isolated[d] && !r.c.declared[d] }); d != 0 {
				r.back(d)
			}
		case 4:
			if d := pick(func(d uint32) bool { return r.isolated[d] && !r.c.declared[d] }); d != 0 && len(r.c.declared) < 2 && r.lost(d) == nil {
				if r.c.declared == nil {
					r.c.declared = map[uint32]bool{}
				}
				r.c.declared[d] = true
			}
		case 5:
			if d := pick(func(d uint32) bool { return !r.isolated[d] }); d != 0 {
				n := uint32(r.c.node(d))
				r.c.s.CrashRandom(n)
				r.c.s.Restart(n)
			}
		case 6:
			had := len(r.c.table.Entry(pg0).GiveUps)
			if r.giveUp() == nil && len(r.c.table.Entry(pg0).GiveUps) > had {
				gave++
			}
		case 7:
			r.recovery(rng.Chance(1, 2))
		}
		r.tick(core.Tick(rng.Range(1, 70)) * 1_000_000)
	}
	for d := range r.isolated {
		if !r.c.declared[d] {
			r.back(d)
		}
	}
	r.recovery(true)
	r.tick(2 * DegradedRefillAfter)
	if r.c.found != nil {
		return gave, r.c.found
	}
	if _, err := r.giveUpStopped(); err != nil {
		return gave, err
	}
	if err := r.serves(); err != nil {
		return gave, err
	}
	if err := r.c.inv.Check(); err != nil {
		return gave, err
	}
	e := r.c.table.Entry(pg0)
	newest := map[core.ChunkID]uint64{}
	for id, rp := range r.c.cl.replies {
		if ch, ok := r.c.updated[id]; ok && rp.Status == StatusOK {
			newest[ch] = max(newest[ch], rp.Version)
		}
	}
	for ch, v := range newest {
		if slices.ContainsFunc(e.GiveUps, func(g GiveUp) bool { return g.Interval >= intervalOf(v) && (g.All || slices.Contains(g.Chunks, ch)) }) {
			continue
		}
		if rp, got := r.read(ch); rp.Status == StatusOK && got[0] == 0 {
			return gave, fmt.Errorf("%v, acknowledged at %#x past every give-up of it, reads as zeros", ch, v)
		}
	}
	return gave, nil
}

// Regression (#187, seed 222 of TestMountsWriteBackUnderTheLeadersGrants): a rep2 PG acknowledges X on both members; its
// primary a crashes holding part of Y, which member b holds whole. The next peering keeps Y and lists a, and b is lost
// before recovery, so the refilled interval leaves Y unfound. The give-up keeps X, which a holds whole, on every block.
func TestAGiveUpRevertsToTheNewestWholeCopy(t *testing.T) {
	t.Parallel()
	shaped := 0
	for seed := uint64(1); seed <= revertSeeds; seed++ {
		r, ch := tornListerGivenUp(t, seed, func(*rcluster) {}, 0)
		if r == nil {
			continue
		}
		shaped++
		rp, got := r.readLen(ch, 128*core.BlockSize)
		if rp.Status != StatusOK || !bytes.Equal(got, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)) {
			t.Fatalf("seed %d: after the give-up the chunk reads %+v, not X", seed, rp)
		}
	}
	if shaped == 0 {
		t.Fatal("no seed tore Y on the primary alone")
	}
}

// With revertNonWhole the lister maps the part of Y it holds, which the give-up keeps, and on every seed the chunk reads no X.
func TestRevertNonWholeKeepsATornVersion(t *testing.T) {
	t.Parallel()
	shaped := 0
	for seed := uint64(1); seed <= revertSeeds; seed++ {
		r, ch := tornListerGivenUp(t, seed, func(c *rcluster) { c.storePlants.revertNonWhole = true }, 0)
		if r == nil {
			continue
		}
		shaped++
		if rp, got := r.readLen(ch, 128*core.BlockSize); rp.Status == StatusOK && bytes.Equal(got, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)) {
			t.Fatalf("seed %d: the chunk reads X whole", seed)
		}
	}
	if shaped == 0 {
		t.Fatal("no seed tore Y on the primary alone")
	}
}

// loggedWhole reports whether s logged a version of ch above v whole: its last record is durable.
func loggedWhole(s *Store, ch core.ChunkID, v uint64) bool {
	ci, ok := s.chunkOf[PoolChunk{testPool, ch}]
	return ok && slices.ContainsFunc(s.chunks[ci].pending, func(oi int32) bool {
		o := &s.ops[oi]
		return o.version > v && slices.ContainsFunc(o.items, func(it item) bool { return it.state == itemDurable && it.entry.Last })
	})
}

// revertSeeds is the seeds the give-up revert tests run, each a minute of simulated time to refill a lost disk.
const revertSeeds = 8

// tornListerGivenUp builds #187's shape on a rep2 PG of 3 disks and gives the PG up: see
// TestAGiveUpRevertsToTheNewestWholeCopy. The primary's disk runs slow so that the member logs Y whole first; a seed on
// which the primary logs it whole anyway returns a nil run.
func tornListerGivenUp(t *testing.T, seed uint64, plant func(*rcluster), restarts int) (*soleRun, core.ChunkID) {
	t.Helper()
	r := seededSoleRun(t, seed, 2, 3)
	r.watch()
	c := r.c
	plant(c)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize))
	c.until(id)
	x := c.reply(id).Version
	c.settle()
	ms := r.members()
	a, b := ms[0].Disk, ms[1].Disk
	pa, pb := c.node(a), c.node(b)
	r.recovery(false)
	c.s.Node(uint32(pa)).Disk(0).SetSlow(1000)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	for c.listed(pb, ch).Whole <= x || !holdsInPart(c.reps[pa].Store(), ch, x) {
		if loggedWhole(c.reps[pa].Store(), ch, x) || !c.step() {
			return nil, ch
		}
	}
	c.s.Crash(uint32(pa), func(int, int, core.LBA) bool { return false })
	c.s.Node(uint32(pa)).Disk(0).SetSlow(1)
	for !c.s.Node(uint32(pa)).Up() && c.step() {
	}
	r.recovery(false)
	r.tick(5_000_000)
	for i := 0; ; i++ {
		if got := c.listed(pa, ch); got.ListedIn == 0 || got.Whole != x || restarts > 0 && got.Version != x {
			t.Fatalf("seed %d, restart %d: the torn primary holds %+v, not X listed for Y", seed, i, got)
		}
		if i == restarts {
			break
		}
		c.s.Crash(uint32(pa), func(int, int, core.LBA) bool { return false })
		for !c.s.Node(uint32(pa)).Up() && c.step() {
		}
		r.recovery(false)
		r.tick(5_000_000)
	}
	r.lose(b)
	r.declare(t, b)
	r.tick(DegradedRefillAfter + 5_000_000)
	if rp, _ := r.read(ch); rp.Status == StatusOK {
		t.Fatalf("seed %d: Y, held by lost disk %d alone, reads OK", seed, b)
	}
	r.recovery(true)
	if err := r.giveUp(); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	r.tick(10_000_000)
	return r, ch
}

// A lister restarted past the decision that lists it replays that decision over the part of Y it holds, which it never
// maps: the give-up keeps X.
func TestAListerRestartedPastItsDecisionRevertsToTheNewestWholeCopy(t *testing.T) {
	t.Parallel()
	shaped := 0
	for seed := uint64(1); seed <= revertSeeds; seed++ {
		r, ch := tornListerGivenUp(t, seed, func(*rcluster) {}, 1)
		if r == nil {
			continue
		}
		shaped++
		rp, got := r.readLen(ch, 128*core.BlockSize)
		if rp.Status != StatusOK || !bytes.Equal(got, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)) {
			t.Fatalf("seed %d: after the give-up the chunk reads %+v, not X", seed, rp)
		}
	}
	if shaped == 0 {
		t.Fatal("no seed tore Y on the primary alone")
	}
}
