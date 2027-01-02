package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// keptPlain, keptMixed and keptTrunc are the mounts' run, its disks small on the seeds that draw so, the mixed clients' and the
// truncate run whose daemons keep their buffers, each daemon's crash adopted.
func keptPlain(t testing.TB, seed uint64, p plants) *fsRun { return keeping(newDrawnRun(t, seed, p)) }

func keptMixed(t testing.TB, seed uint64, p plants) *fsRun {
	r := keeping(newMixRun(t, seed, p))
	r.lapsing = seed%2 == 1
	return r
}

func keptTrunc(t testing.TB, seed uint64, p plants) *fsRun { return keeping(newTruncRun(t, seed, p)) }

func keeping(r *fsRun) *fsRun {
	r.adopting, r.writeBack, r.kept = true, true, true
	return r
}

// keptSeen adds up what kept runs reached.
type keptSeen struct{ bytes, both, three, sizes, unkept, olders, burnt, stores, small int }

func (k *keptSeen) add(r *fsRun) {
	k.bytes, k.both, k.sizes, k.unkept = k.bytes+r.tookBytes, k.both+r.tookBoth, k.sizes+r.tookSizes, k.unkept+r.unkeptLost
	k.three += r.tookThree
	k.olders, k.burnt, k.stores = k.olders+r.olders, k.burnt+r.burnt, k.stores+r.burntStores
	if r.fillRng != nil {
		k.small++
	}
}

// The mounts' adoption run whose daemons keep their buffers keeps its invariants, though an adoption that takes them excuses nothing: no
// call fails for it, and every read finds what was written before. Crashes fall in the middle of a pass, before or after a
// store to the area, a state write, a reply or a send; a second one often comes as the successor starts; and one adoption in
// ten is by a daemon of the release before. Over its seeds successors take entries with bytes and with a size alone, and some
// seeds' disks are small and fill.
func TestTheMountsAdoptionRunKeepsItsInvariantsWithKeptBuffers(t *testing.T) {
	var seen keptSeen
	run := func(seed uint64) {
		r := keptPlain(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen.add(r)
	}
	seeds.Run(t, 1, 5, run)
	met := seeds.Meet(t, 6, 10, func() bool {
		return seen.bytes >= 10 && seen.sizes >= 5 && seen.olders >= 5 && seen.small >= 1 && seen.stores >= 20 && seen.burnt >= seen.stores+10
	}, run)
	t.Logf("%+v", seen)
	if !met {
		t.Fatalf("the seeds reached too little: %+v", seen)
	}
}

// The mixed clients' run whose daemons keep their buffers keeps its invariants: each append under the lock is in the log once, though the
// kernel sends it again to a successor, and each increment let go of is the next holder's.
func TestTheMixedClientsRunKeepsItsInvariantsWithKeptBuffers(t *testing.T) {
	var seen keptSeen
	appended := 0
	run := func(seed uint64) {
		r := keptMixed(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen.add(r)
		appended += r.mix.appended
	}
	seeds.Run(t, 1, 4, run)
	met := seeds.Meet(t, 5, 8, func() bool {
		return seen.bytes >= 20 && seen.stores >= 20 && appended >= 100
	}, run)
	t.Logf("%+v, %d log reads", seen, appended)
	if !met {
		t.Fatalf("the seeds reached too little: %+v, %d log reads", seen, appended)
	}
}

// The truncate run whose daemons keep their buffers keeps its invariants: no kept write brings back a byte or a size another node's
// truncate cut while no daemon ran.
func TestTheTruncateRunKeepsItsInvariantsWithKeptBuffers(t *testing.T) {
	var seen keptSeen
	run := func(seed uint64) {
		r := keptTrunc(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen.add(r)
	}
	seeds.Run(t, 1, 4, run)
	met := seeds.Meet(t, 5, 8, func() bool {
		return seen.bytes >= 20 && seen.stores >= 20
	}, run)
	t.Logf("%+v", seen)
	if !met {
		t.Fatalf("the seeds reached too little: %+v", seen)
	}
}

// A refused flush loses writes only if the daemon lived to take the refusal: state in, a flush a device refused at 30 and the daemon's crash; state
// out, if its successor finds the bytes in their entry and no state tells of the loss, no refusal, for the successor sends them again; and one if a
// state told of it, or the entry is gone, as whoever cleared it had to tell.
func TestARefusalNoDaemonLivedToTakeLosesNothing(t *testing.T) {
	const ino = 5
	for _, c := range []struct {
		name              string
		told, held, loses bool
	}{
		{"not taken", false, true, false},
		{"told", true, true, true},
		{"told, its entry gone", true, false, true},
		{"its entry gone untold", false, false, true},
	} {
		r := keptPlain(t, 1, plants{})
		d := r.ds[0]
		pr := &runProc{ino: ino, owed: 30}
		d.procs = []*runProc{pr}
		d.live, d.stSession = 1, 1
		d.refusals = []refusal{{id: 9, ino: ino, at: 30, told: c.told}}
		r.refusedAt[0] = map[uint64][]core.Tick{ino: {10, 30}}
		r.refusedRange[0] = map[uint64][][2]uint64{ino: {{0, 8}, {8, 16}}}
		r.adopt.lossAt[0] = map[uint64][]core.Tick{ino: {10, 30}}
		es := []Entry{{Index: 1, Ino: ino, Spans: [KeptSpans]Span{{Buf: core.IOBuf{Gen: 1}, Hi: 8}}}}
		if !c.held {
			es = nil
		}
		r.withdraw(d, es)
		want := []core.Tick{10}
		if c.loses {
			want = append(want, 30)
		}
		if got := r.refusedAt[0][ino]; !slices.Equal(got, want) || !slices.Equal(r.adopt.lossAt[0][ino], want) || len(r.refusedRange[0][ino]) != len(want) || (pr.owed != 0) != c.loses {
			t.Errorf("%s: the run counts refusals at %v and losses at %v, want %v; its process is owed %d", c.name, got, r.adopt.lossAt[0][ino], want, pr.owed)
		}
	}
}

// A write the kernel split is only half told of by the daemon that dies between its parts: state in, a write still out as its daemon dies and
// the successor finds no bytes of its file, whose program hears ENOSPC of another write at its next fsync; state out, the write is not synced, and is
// if its bytes were kept.
func TestAWriteItsDaemonDiedInIsNotSyncedByAFailedFsync(t *testing.T) {
	const ino = 5
	for _, lost := range []bool{true, false} {
		r := keptTrunc(t, 1, plants{})
		d := r.ds[0]
		pr := &runProc{d: d, p: &sim.Process{}, ino: ino}
		w := &ghostWrite{op: r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 4000, 200}), ino: ino, off: 4000, end: 4200}
		r.tg.writes[1], r.tg.byIno[ino] = w, []*ghostWrite{w}
		r.tg.lostBuffers(r, d.k, func(uint64) bool { return lost })
		r.hist.Complete(w.op, [sim.OpWords]uint64{0, 200})
		r.s.Advance(r.s.Time() + 1)
		pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileFsync | ino<<8})
		r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(ENOSPC)})
		pr.truncNext()
		if got := w.synced == 0 && w.lost; got != lost {
			t.Errorf("buffers lost %v: the write is synced at %d, lost %v", lost, w.synced, w.lost)
		}
	}
}
