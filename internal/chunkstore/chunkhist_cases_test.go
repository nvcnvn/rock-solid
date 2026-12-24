package chunkstore

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/anishathalye/porcupine"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/lincheck"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// scripted is an operation of a history written by hand on one chunk, with its call and return, 0
// for none, and its output.
type scripted struct {
	histOp
	call, ret int64
	out       [sim.OpWords]uint64
}

func linearizable(ops []scripted) bool {
	x := &chunkHist{chunks: []PoolChunk{{}}, activated: map[PGInterval]bool{}, decided: map[chunkInterval]uint64{}}
	var recorded []sim.Op
	var pops []porcupine.Operation
	for i, o := range ops {
		x.ops = append(x.ops, o.histOp)
		in := [sim.OpWords]uint64{o.kind, 0, uint64(o.off)<<32 | uint64(o.n), uint64(i)}
		recorded = append(recorded, sim.Op{Invoke: core.Tick(o.call), Complete: core.Tick(o.ret), Done: o.ret != 0, Input: in, Output: o.out})
		ret := int64(math.MaxInt64)
		if o.ret != 0 {
			ret = o.ret
		}
		pops = append(pops, porcupine.Operation{Input: in, Call: o.call, Output: lincheck.Result{Done: o.ret != 0, Output: o.out}, Return: ret, Metadata: i})
	}
	x.prepare(recorded)
	return porcupine.CheckOperationsTimeout(x.model(), pops, checkTimeout) == porcupine.Ok
}

// write is a write of data at off called at call and answered OK as ver at ret, or, with ret 0,
// ordered as ver and never answered.
func write(off uint32, data string, call, ret int64, ver uint64) scripted {
	s := scripted{histOp: histOp{kind: histWrite, off: off, n: uint32(len(data)), data: []byte(data), version: ver}, call: call, ret: ret}
	if ret != 0 {
		s.out = [sim.OpWords]uint64{ver, uint64(StatusOK)}
	}
	return s
}

func punch(off, n uint32, call, ret int64, ver uint64) scripted {
	s := write(off, "", call, ret, ver)
	s.kind, s.n = histPunch, n
	return s
}

func read(off uint32, data string, call, ret int64, ver uint64) scripted {
	return scripted{histOp: histOp{kind: histRead, off: off, n: uint32(len(data))}, call: call, ret: ret, out: [sim.OpWords]uint64{ver, uint64(StatusOK), hashOf([]byte(data))}}
}

func expecting(s scripted, ver uint64) scripted {
	s.expect, s.hasExpect = ver, true
	return s
}

func lost(s scripted) scripted {
	s.lostAt = core.Tick(s.ret)
	return s
}

func readAt(s scripted, ver uint64) scripted {
	s.at, s.hasAt = ver, true
	return s
}

// The chunk model of the consistency check: each history is linearizable as written and not with
// the operation that follows it.
func TestTheChunkModel(t *testing.T) {
	v1, v2, v3 := MakeVersion(1, 1), MakeVersion(1, 2), MakeVersion(1, 3)
	// Tried in the order of their calls, the write goes before the read of v1, and the check then takes back each set of
	// the 40 reads before it takes back the write.
	overlapped := []scripted{write(0, "a", 1, 2, v1), write(0, "b", 3, 100, v2), read(0, "a", 4, 50, v1)}
	for i := range int64(40) {
		overlapped = append(overlapped, read(0, "b", 5+i, 60+i, v2))
	}
	for _, c := range []struct {
		name    string
		legal   []scripted
		illegal scripted
		why     string
	}{
		{"a write then a read", []scripted{write(10, "ab", 1, 2, v1), read(9, "\x00ab\x00", 3, 4, v1)},
			read(9, "\x00a\x00\x00", 5, 6, v1), "a read missing a byte the write gave"},
		{"a punch", []scripted{write(0, "abcd", 1, 2, v1), punch(1, 2, 3, 4, v2), read(0, "a\x00\x00d", 5, 6, v2)},
			read(0, "abcd", 7, 8, v1), "a read of the version the punch replaced"},
		{"a write expecting the chunk's version", []scripted{write(0, "a", 1, 2, v1), expecting(write(0, "b", 3, 4, v2), v1)},
			expecting(write(0, "c", 5, 6, v3), v1), "a write expecting a version the chunk passed, answered OK"},
		{"a read at a version", []scripted{write(0, "a", 1, 2, v1), write(0, "b", 3, 4, v2), readAt(read(0, "a", 5, 6, 0), v1)},
			readAt(read(0, "b", 7, 8, 0), v1), "a read at a version returning a later version's bytes"},
		{"an unknown write seen", []scripted{write(0, "a", 1, 2, v1), write(0, "b", 3, 0, v2), read(0, "b", 5, 6, v2)},
			read(0, "a", 7, 8, v1), "a later read undoing the unknown write it saw"},
		{"an unknown write never seen", []scripted{write(0, "a", 1, 2, v1), write(0, "b", 3, 0, v2), read(0, "a", 5, 6, v1), write(0, "c", 7, 8, MakeVersion(2, 1))},
			read(0, "b", 9, 10, v2), "a read of the unknown write after a later interval's write"},
		{"a punch of an absent chunk", []scripted{punch(0, 4, 1, 2, 0), write(0, "a", 3, 4, v1)},
			punch(0, 4, 5, 6, 0), "an unordered punch after a write"},
		{"a write lost on every copy", []scripted{write(0, "a", 1, 2, v1), lost(write(0, "b", 3, 4, v2)), read(0, "a", 5, 6, v1), write(0, "c", 7, 8, MakeVersion(2, 1))},
			read(0, "b", 9, 10, v2), "a read of the lost write"},
		{"versions without a gap", []scripted{write(0, "a", 1, 2, v1), write(0, "b", 3, 4, v2), write(0, "c", 5, 6, MakeVersion(2, 1))},
			write(0, "d", 7, 8, MakeVersion(2, 3)), "a version skipping 2.2"},
		{"many reads beside a write called before a read of the version it replaces", overlapped,
			read(0, "a", 61, 101, v1), "a read of the replaced version after a read of the new one"},
	} {
		if !linearizable(c.legal) {
			t.Errorf("%s: rejected", c.name)
		}
		if linearizable(append(slices.Clone(c.legal), c.illegal)) {
			t.Errorf("%s: accepted %s", c.name, c.why)
		}
	}
}

// Each planted bug breaks the check of chunk histories, checked alone, at the first seed that fails
// it: a primary committing a version once its own log holds it, whose reads return a pending version
// the next interval drops; an old primary serving reads with no lease check (P1), which a client
// that missed the new primary's table reads from after the new one acknowledged a write; merging on
// the committed version (sub-block spike M2), which loses bytes a read back sees; and peering
// dropping a subset of a chunk's pending versions rather than a suffix (M7), which leaves a member
// with other bytes that a read sees once that member leads.
func TestPlantedBugsBreakChunkHistories(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		run  func(seed uint64) error
	}{
		{"commit on the primary's own log", 0, seeds.For(87, 99), func(seed uint64) error {
			return runReads(t, seed, &readPlant{inv: invLinearizable, set: func(r *readRun) { r.d.replicaPlants.commitOnOwnLog = true }})
		}},
		{"no lease check", 12, seeds.For(9, 99), func(seed uint64) error {
			return runReads(t, seed, &readPlant{inv: invLinearizable, set: func(r *readRun) { r.d.replicaPlants.noLeaseCheck = true }})
		}},
		{"M2", 0, seeds.For(99, 99), func(seed uint64) error {
			return replicatedSubBlocks{clients: 1, pipeline: 4, writes: 8, maxLen: 300, span: core.BlockSize, mergeCommitted: true}.run(t, seed)
		}},
		{"M7", 51, seeds.For(10, 99), func(seed uint64) error {
			return runPrimaries(t, seed, &peerPlant{invLinearizable, func(r *primaryRun) { r.c.storePlants.settleSubset = true }})
		}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(p.run(seed), invLinearizable) }) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, invLinearizable)
		}
	}
}

// A resend after a lost acknowledgment, with another client's write between: client A's write of X
// commits as 1.1 and its reply is lost, a read sees X, client B writes Y as 1.2, a read sees Y, and A
// sends X again under its request ID. The resend table answers it 1.1 and orders nothing, so a read
// still sees Y, and the history, the two attempts one write, is linearizable. Without the table
// (noResendTable, the epoch change model's NoResendTable) X is ordered again as 1.3: X, Y, X, and the
// one write answered 1.3 leaves no write to take the 1.1 the first read returned.
func TestAResentWriteIsAppliedOnce(t *testing.T) {
	t.Parallel()
	if err := resentOnce(t, false); err != nil {
		t.Fatal(err)
	}
	if err := resentOnce(t, true); err == nil {
		t.Fatal("ordered again with no resend table, the resend passed")
	}
}

func resentOnce(t *testing.T, noTable bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.plant.noResendTable = noTable
	}
	x := c.record()
	ch := chunkIn(pg0, 4, 0)
	xs, ys := bytes.Repeat([]byte{'x'}, 100), bytes.Repeat([]byte{'y'}, 100)
	lost := c.nextID + 1
	dropped := false
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		drop := !dropped && a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == lost
		dropped = dropped || drop
		return drop
	}
	for _, data := range [][]byte{xs, ys} {
		c.write(pg0, ch, 0, data)
		c.settle()
		if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, data) {
			return fmt.Errorf("read %q after writing %q", got[:1], data[:1])
		}
	}
	c.resend(lost, pg0, ch, 0, xs)
	c.settle()
	if rp := c.reply(lost); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
		return fmt.Errorf("the resend answered %+v, want 1.1", rp)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, ys) {
		return fmt.Errorf("read %q after the resend, want Y", got[:1])
	}
	return x.check()
}

// A lost write is left out of the history check only because every read of its chunk follows the
// loss: a read before the rot run's check judged Y lost on every copy fails the check, whatever it
// returned.
func TestAReadBeforeALossFailsTheHistoryCheck(t *testing.T) {
	r, _, idY, _, y := everyCopyRun(t, true)
	r.c.readNow(pg0, r.chunks[0], 0, core.BlockSize)
	r.ackedKept(idY, y)
	if err := r.c.hist.check(); err == nil || !strings.Contains(err.Error(), "before its loss was judged") {
		t.Errorf("a read invoked before Y (%#x) was judged lost, and the history check answers %v", y, err)
	}
}

// A history failure names the steps from the version its operation saw, not from the last table, and the writes of its
// chunk the check left out as lost on every copy.
func TestAHistoryFailureNamesItsVersionAndTheLostWrites(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.tapeOn()
	x := c.record()
	ch := chunkIn(pg0, 4, 0)
	v1, v2 := MakeVersion(1, 1), MakeVersion(1, 2)
	op := func(o histOp, out [sim.OpWords]uint64) int {
		o.chunk = ch
		c.runFor(10)
		i := x.h.Invoke(0, [sim.OpWords]uint64{o.kind, x.key(PoolChunk{testPool, ch}), uint64(o.off)<<32 | uint64(o.n), uint64(len(x.ops))})
		x.ops = append(x.ops, o)
		c.runFor(10)
		x.h.Complete(i, out)
		return i
	}
	op(histOp{kind: histWrite, n: 1, data: []byte("a")}, [sim.OpWords]uint64{v1})
	c.tape.Record(ch.Hash(), v2, 0, "the client hears %s", ver(v2))
	lost := op(histOp{kind: histWrite, n: 1, data: []byte("b")}, [sim.OpWords]uint64{v2})
	x.ops[lost].lostAt = c.s.Time()
	c.tabled = c.s.Time()
	op(histOp{kind: histRead, n: 1}, [sim.OpWords]uint64{v2, uint64(StatusOK), hashOf([]byte("b"))})
	err := c.sliced(x.check())
	for _, want := range []string{"operation 1 at 1.2, judged lost on every copy", "the client hears 1.2"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v lacks %q", err, want)
		}
	}
}
