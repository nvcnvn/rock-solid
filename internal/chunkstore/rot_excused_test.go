package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// everyCopyRestart is a rep2 PG under the rot run's check of acknowledged writes: X then Y acknowledged on both members,
// the block of Y bad on the first copies of them, made so by the rot run if recorded and behind its back if not, and
// both members restarted. It returns the run and X's and Y's writes and versions.
func everyCopyRestart(t *testing.T, recorded bool, copies int) (s *soleRun, r *primaryRun, idX, idY core.RequestID, x, y uint64) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	s = seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := s.c
	ch := chunkIn(pg0, 1, 0)
	r = &primaryRun{c: c, chunks: [2]core.ChunkID{ch, ch}, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	r.rot = &rotRun{r: r}
	c.onPass = r.pass
	c.record()
	ms := s.members()
	p, q := c.node(ms[0].Disk), c.node(ms[1].Disk)
	write := func(fill byte) (core.RequestID, uint64) {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, ch, 0, data)
		r.ops[id] = faultOp{c: ch, n: core.BlockSize, data: data}
		if rp, ok := s.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write of %#x answered %+v %v", fill, rp, ok)
		}
		c.settle()
		return id, c.newest(p, ch)
	}
	idX, x = write(0xaa)
	idY, y = write(0xcc)
	for _, n := range []int{p, q}[:copies] {
		if recorded {
			r.rot.rotAt(n, ch, 0, sim.DamageRead)
		} else {
			c.rotAt(n, ch, 0, sim.DamageRead)
		}
	}
	for _, n := range []int{p, q} {
		c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n))
	}
	return s, r, idX, idY, x, y
}

// everyCopyRun is everyCopyRestart with the cluster run until the next decision.
func everyCopyRun(t *testing.T, recorded bool) (r *primaryRun, idX, idY core.RequestID, x, y uint64) {
	s, r, idX, idY, x, y := everyCopyRestart(t, recorded, 2)
	s.tick(30_000_000)
	if k, ok := r.decision(r.chunks[0], intervalOf(y)); !ok || k != x {
		t.Fatalf("the decision after Y (%#x) kept %#x (%v), want X (%#x): Y is in doubt on both members", y, k, ok, x)
	}
	return r, idX, idY, x, y
}

// Regression (#287, seed 429530782355 of the rot run): rep2. X, then Y, are acknowledged on both members; Y's block
// goes bad on both, and both restart, so each replay holds Y in doubt and neither holds it whole. The next peering
// drops Y and keeps X: the one loss of an acknowledged write the design accepts (LostOnEveryCopy in models/epoch).
// The rot run's check of acknowledged writes, which failed the seed, excuses Y and counts X among the kept writes, and
// the check of the chunk's history accepts a read of X after Y (#304, seed 429556053267).
func TestAnAcknowledgedVersionRottedOnEveryCopyIsLostOnEveryCopy(t *testing.T) {
	r, idX, idY, x, y := everyCopyRun(t, true)
	if !r.ackedKept(idX, x) {
		t.Errorf("the check leaves kept X (%#x) out of the kept writes", x)
	}
	if r.ackedKept(idY, y) {
		t.Errorf("the check counts dropped Y (%#x) among the kept writes", y)
	}
	if err := r.errs[invAckedKept]; err != nil {
		t.Errorf("Y (%#x) rotted on every copy, and the check fails: %v", y, err)
	}
	if got := r.c.readNow(pg0, r.chunks[0], 0, core.BlockSize); !bytes.Equal(got, r.ops[idX].data) {
		t.Fatalf("read %#x after Y was lost, want X's bytes", got[0])
	}
	if err := r.c.hist.check(); err != nil {
		t.Errorf("Y (%#x) lost on every copy, and the history check fails a read of X: %v", y, err)
	}
}

// As TestAnAcknowledgedVersionRottedOnEveryCopyIsLostOnEveryCopy, but Y's blocks go bad behind the rot run's back:
// each member's report, Y in doubt and not whole, is what a replay bug marking a clean acknowledged record torn on
// every member would send, a loss the design does not accept. The members' reports prove nothing alone, so the check
// fails on Y, in a rot run and outside one.
func TestADoubtOnEveryCopyTheRotRunDidNotCauseIsNotExcused(t *testing.T) {
	for _, inRot := range []bool{true, false} {
		r, _, idY, _, y := everyCopyRun(t, false)
		if !inRot {
			r.rot = nil
		}
		r.ackedKept(idY, y)
		if r.errs[invAckedKept] == nil {
			t.Errorf("rot run %v: acknowledged Y (%#x) was dropped with no bad block the run made, and the check excuses it", inRot, y)
		}
	}
}

// As TestADoubtOnEveryCopyTheRotRunDidNotCauseIsNotExcused, but the run also made a block bad on each member after Y
// was ordered: the last block of the disk, under no record, then X's block, a record replay kept whole. Neither is Y's
// record nor one replay dropped Y behind, so neither excuses Y (#297).
func TestRotOffTheLostRecordDoesNotExcuseIt(t *testing.T) {
	r, _, idY, _, y := everyCopyRun(t, false)
	c, ch := r.c, r.chunks[0]
	pv := r.rot.peers[r.decidedIn(intervalOf(y))]
	ms := membersIn(&pv.e, intervalOf(y))
	if len(ms) != 2 {
		t.Fatalf("Y's interval has members %v, want both of the rep2 PG", ms)
	}
	for _, m := range ms {
		n := c.node(m.Disk)
		lba := core.LBA(c.s.Node(uint32(n)).Disk(0).Blocks() - 1)
		c.s.Node(uint32(n)).Disk(0).StickyBad(lba, lba, sim.DamageRead)
		r.rot.regions = append(r.rot.regions, rotRegion{node: n, first: lba, last: lba, effect: sim.DamageRead})
	}
	for _, far := range []bool{true, false} {
		if !far {
			for _, m := range ms {
				r.rot.rotAt(c.node(m.Disk), ch, 0, sim.DamageRead)
			}
		}
		delete(r.errs, invAckedKept)
		r.ackedKept(idY, y)
		if r.errs[invAckedKept] == nil {
			t.Errorf("far %v: Y (%#x) dropped with no bad block the run made on its record, and the check excuses it", far, y)
		}
	}
}

// Versions count per chunk, so an earlier record of another chunk that replay drops, v behind it, can carry a larger
// version than v (#297 review). rep2 at commit_depth 2: X of ch, then three writes of other, then O of other (1.4) and
// Y of ch (1.2) in flight together, all acknowledged on both members. The run rots O's record on both, and both
// restart; replay drops O and Y behind it. Y is lost on every copy by the run's own rot, and is excused.
func TestRotOnAnotherChunksEarlierRecordExcusesTheVersionDroppedBehindIt(t *testing.T) {
	seeds.Find(t, 1, 40, "O and Y in flight together on both members, O's record before Y's", func(seed uint64) bool { return rotOnTheRecordBefore(t, seed) })
}

// rotOnTheRecordBefore is the run at seed, or false if O and Y were not in flight together on both members, or Y's record was written before O's on one.
func rotOnTheRecordBefore(t *testing.T, seed uint64) bool {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := seededSoleRunOn(t, seed, 2, 3, sim.DefaultSettings(), geo, func(cfg *Config) { cfg.Log.MaxRecordBytes, cfg.Log.CommitDepth = 3*core.BlockSize, 2 })
	c := s.c
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	r := &primaryRun{c: c, chunks: [2]core.ChunkID{ch, other}, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	r.rot = &rotRun{r: r}
	c.onPass = r.pass
	c.record()
	ms := s.members()
	p, q := c.node(ms[0].Disk), c.node(ms[1].Disk)
	write := func(to core.ChunkID, fill byte) (core.RequestID, uint64) {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, to, 0, data)
		r.ops[id] = faultOp{c: to, n: core.BlockSize, data: data}
		if rp, ok := s.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write of %#x answered %+v %v", fill, rp, ok)
		}
		c.settle()
		return id, c.newest(p, to)
	}
	_, x := write(ch, 0xaa)
	for i := range 3 {
		write(other, byte(0x10+i))
	}
	submit := func(to core.ChunkID, fill byte) core.RequestID {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, to, 0, data)
		r.ops[id] = faultOp{c: to, n: core.BlockSize, data: data}
		return id
	}
	idO, idY := submit(other, 0xbb), submit(ch, 0xcc)
	together := map[int]bool{}
	for _, id := range []core.RequestID{idO, idY} {
		for i := 0; i < 100_000 && c.cl.replies[id] == (Response{}); i++ {
			c.step()
			for _, n := range []int{p, q} {
				together[n] = together[n] || c.reps[n].Store().Log().InFlight() == 2
			}
		}
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write %d answered %+v", id, rp)
		}
	}
	if !together[p] || !together[q] {
		return false
	}
	c.settle()
	o, y := c.newest(p, other), c.newest(p, ch)
	if o <= y {
		t.Fatalf("O %#x not above Y %#x", o, y)
	}
	for _, n := range []int{p, q} {
		eo, _ := c.reps[n].Store().Index().Lookup(testPool, other, 0)
		if ey, _ := c.reps[n].Store().Index().Lookup(testPool, ch, 0); eo.Header >= ey.Header {
			return false
		}
	}
	for _, n := range []int{p, q} {
		r.rot.rotAt(n, other, 0, sim.DamageRead)
	}
	for _, n := range []int{p, q} {
		c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n))
	}
	s.tick(30_000_000)
	if k, ok := r.decision(ch, intervalOf(y)); !ok || k != x {
		t.Fatalf("the decision after Y (%#x) kept %#x (%v), want X (%#x): Y dropped behind O on both", y, k, ok, x)
	}
	r.ackedKept(idY, y)
	if err := r.errs[invAckedKept]; err != nil {
		t.Errorf("Y (%#x) dropped behind rotted O (%#x) on every copy, and the check fails: %v", y, o, err)
	}
	r.ackedKept(idO, o)
	c.readNow(pg0, ch, 0, core.BlockSize)
	c.readNow(pg0, other, 0, core.BlockSize)
	if err := c.hist.check(); err != nil {
		t.Errorf("Y and O lost on every copy, and the history check fails the reads back: %v", err)
	}
	return true
}
