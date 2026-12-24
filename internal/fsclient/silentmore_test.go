package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The truncate run whose processes close half their files with no FLUSH keeps its invariants: what a
// last RELEASE commits claims no byte another node's truncate cut, and is all there.
func TestTheTruncateRunKeepsItsInvariantsClosingSilently(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.silent, r.writeBack = true, seed%2 == 1
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	})
}

// The adoption run whose processes close half their files with no FLUSH keeps its invariants.
func TestTheMountsAdoptionRunKeepsItsInvariantsClosingSilently(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.silent, r.adopting, r.writeBack = true, true, seed%2 == 0
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	})
}

// A close after a commit of the mount's own failed is excused under the fault that failed the commit,
// though that came before the close was called, and under no other. Seed 322126703626 of the run above:
//  1. a writer and a reader have a file open, the writer writes inside its size, and the daemon restarts;
//  2. the writer closes with no FLUSH, so the successor commits its mtime on its own;
//  3. the commit's Read is answered with an error that lasts, and every open handle hears of the loss;
//  4. the reader's close fails EIO. What was written is there: only the mtime did not move.
func TestAReadersCloseIsExcusedUnderTheFaultThatFailedAWritersRelease(t *testing.T) {
	for _, c := range []struct {
		fault core.Tick
		wants bool
	}{{25, true}, {15, false}, {35, false}, {0, false}} {
		h := newMount(t, Config{})
		ino, writer := flushed(h)
		reader := h.open(ino).Fh
		h.ok(h.write(ino, writer, 0, words(2, 0, 64)))
		h.successor(h.m.Handles(nil), nil)

		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 1)
		d := &daemon{r: r, g: &Mount{m: h.m}}
		r.ds = []*daemon{d}
		if c.fault != 0 {
			r.faultAt[0] = []core.Tick{c.fault}
		}
		r.s.Advance(20)
		h.held = true
		h.release(ino, writer)
		r.seeOwnCommits(d)
		r.s.Advance(30)
		reads := h.reads
		h.reads, h.held = nil, false
		for _, rd := range reads {
			h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
		}
		h.serve()
		r.seeOwnCommits(d)

		r.s.Advance(40)
		i := r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileClose | ino<<8})
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: reader}), EIO)
		r.hist.Complete(i, [sim.OpWords]uint64{uint64(EIO)})
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, openAt: 10}
		if got := r.excused(pr, r.hist.Ops()[i], int32(EIO)); got != c.wants {
			t.Errorf("a fault at %d, the writer's commit from 20 to 30: the reader's close at 40 excused %v, want %v", c.fault, got, c.wants)
		}
		h.errno(h.sync(fuseproto.OpFsync, ino, h.open(ino).Fh), EIO)
		if got := h.read(ino, h.open(ino).Fh, 0, 64); !bytes.Equal(got, words(2, 0, 64)) {
			t.Errorf("after the failed commit the file reads %x, not what the writer wrote", got)
		}
	}
}

// The run's bound on a request counts a RELEASE's wait from the end of the file's purge, as that of the calls that wait for
// one, and not at all while it is pending: the commit the RELEASE is held for waits for the purge of another node's cut, and
// nobody waits for the RELEASE. One held for as long past the purge's end still fails the run.
func TestAReleaseMayWaitAsLongAsThePurgeItsCommitWaitsFor(t *testing.T) {
	const waited = 2 * liveWait
	for _, c := range []struct {
		name string
		// purged is how long before the run's end the purge ended, 0 for one still pending.
		purged core.Tick
		fails  bool
	}{{"pending", 0, false}, {"ended just now", liveWait / 2, false}, {"ended long ago", waited, true}} {
		h := newMount(t, Config{})
		ino, fh := flushed(h)
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.truncatedElsewhere(ino)
		h.held = true
		h.release(ino, fh)
		h.settle()
		if len(h.m.ops) != 2 || h.m.ops[0].req.Opcode != fuseproto.OpRelease || h.m.ops[1].step != writePurge {
			t.Fatalf("%d requests in hand, not a RELEASE and its commit polling the purge", len(h.m.ops))
		}

		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), ended: true}
		r.hist = sim.NewHistory(r.s, 1)
		r.hist.Complete(r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileClose | ino<<8}), [sim.OpWords]uint64{})
		d := &daemon{r: r, n: r.s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {}), g: &Mount{m: h.m}, ready: true}
		r.ds = []*daemon{d}
		r.s.Advance(settleFrom + waited)
		end := r.s.Time()
		purge := cut{at: end - waited}
		if c.purged != 0 {
			purge.purged = end - c.purged
		}
		r.tg.cuts = map[uint64][]cut{ino: {purge}}
		for _, o := range h.m.ops {
			o.now = realtime + int64(d.n.Context().Now-waited)*1000
		}
		if err := r.live(); (err != nil) != c.fails {
			t.Errorf("a purge %s: the check says %v", c.name, err)
		}
	}
}

// A read through a handle opened while a commit of the mount's own ran is excused under the fault that
// failed the commit, though that came before the open, and under none before the commit. Seed 85900375588 of the
// truncate run recreating files:
//  1. a writer closes with no FLUSH, and its release's commit waits for a purge;
//  2. another process opens the file, which waits for no commit;
//  3. a Read of the commit's fails, and every open handle, the new one too, hears of the loss;
//  4. a read through it fails EIO until its fsync or close reports the loss.
func TestAReadIsExcusedUnderTheFaultThatFailedACommitItsOpenRanBeside(t *testing.T) {
	for _, c := range []struct {
		fault core.Tick
		wants bool
	}{{25, true}, {15, false}, {0, false}} {
		h := newMount(t, Config{})
		ino, writer := flushed(h)
		h.ok(h.write(ino, writer, 64, words(2, 64, 64)))
		h.truncatedElsewhere(ino)

		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 1)
		d := &daemon{r: r, g: &Mount{m: h.m}}
		r.ds = []*daemon{d}
		if c.fault != 0 {
			r.faultAt[0] = []core.Tick{c.fault}
		}
		r.s.Advance(20)
		h.held = true
		h.release(ino, writer)
		r.seeOwnCommits(d)
		h.settle()
		open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
		h.settle()
		o, err := fuseproto.DecodeOpen(h.ok(open))
		if err != nil {
			t.Fatal(err)
		}
		r.s.Advance(30)
		polls := h.reads
		h.reads, h.held = nil, false
		for _, rd := range polls {
			h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
		}
		h.serve()
		r.seeOwnCommits(d)

		r.s.Advance(40)
		i := r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileRead | ino<<8, 0, 64})
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: o.Fh, Size: 64}), EIO)
		r.hist.Complete(i, [sim.OpWords]uint64{uint64(EIO)})
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, openAt: 27}
		if got := r.excused(pr, r.hist.Ops()[i], int32(EIO)); got != c.wants {
			t.Errorf("a fault at %d, a commit from 20 to 30: the read at 40 through a handle opened at 27 excused %v, want %v", c.fault, got, c.wants)
		}
	}
}
