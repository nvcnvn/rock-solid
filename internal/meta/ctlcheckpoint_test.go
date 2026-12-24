package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// smallDisk is a disk of 16 segments of 256 KiB, which the crash run's Txns fill several times over.
var smallDisk = disklog.Geometry{SegmentBlocks: 64, SegmentCount: 16}

var counterKey = attr(1, 2, 1)

// compactingRun is a single voter whose log checkpoints once 64 KiB of records follow the last
// manifest, on a small disk, its tree merging in steps of stepBytes, its state checked at every
// index across crashes.
func compactingRun(t *testing.T, stepBytes int) *hostRun {
	lc := ctlLogConfig()
	lc.MaxReplayBytes = 64 << 10
	r := newHostGroupOnDisks(t, 1, lc, smallDisk, stepBytes, nil)
	r.states = []map[uint64][]byte{{}}
	r.lead()
	return r
}

// count is the counter the run's Txns add to.
func (r *hostRun) count() uint64 {
	v, ok := r.h.Shard().State().Tree().Get(counterKey)
	if !ok {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// crashRound asks n Txns next makes, calling answered after each one answered, then hands one
// more and crashes host 0 after some of its disk actions, where crash picks: mid-round, or while a
// checkpoint runs, after 0 to 8 of the next disk actions, or once every piece of the checkpoint is
// durable and its manifest in flight, after 0 or 1 more. It returns the blocks the log wrote.
func (r *hostRun) crashRound(n, crash int, token *uint64, next func() *Txn, answered func()) uint64 {
	r.t.Helper()
	for range n {
		*token++
		if a := r.ask(0, *token, next()); a != nil && a.Err == nil {
			answered()
		}
	}
	for range 200 {
		*token++
		var m core.Msg
		if err := EncodeTxn(r.pool, hostGroup, *token, next(), &m); err != nil {
			r.t.Fatal(err)
		}
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			r.h.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: hostNode, Msg: m}, out)
		})
		if crash%3 == 0 || r.h.cp.running {
			break
		}
		for !r.h.cp.running && r.step() {
		}
		if r.h.cp.running {
			break
		}
	}
	steps := crash % 9
	if crash%5 == 4 {
		for cp := &r.h.cp; cp.running && (cp.inPiece || cp.pieceWait) && r.step(); {
		}
		steps = crash % 2
	}
	for range steps {
		r.step()
	}
	return r.h.disk.Log.Writes().Disk
}

// step runs the oldest disk action or voter message, and reports whether there was one.
func (r *hostRun) step() bool {
	if len(r.work) == 0 {
		return false
	}
	w := r.work[0]
	r.work = r.work[1:]
	ev := r.disks[w.at].Execute(r.pool, &w.a)
	r.do(w.at, func(ctx *core.Context, out *CtlHostOutput) { r.hs[w.at].OnEvent(ctx, &ev, out) })
	return true
}

// crashWindows counts the crashes of host 0 by where its checkpoint stands: none running, a
// piece in flight or waiting for a buffer, or every piece durable and the manifest in flight.
type crashWindows [3]int

func (w *crashWindows) add(h *CtlHost) {
	switch cp := &h.cp; {
	case !cp.running:
		w[0]++
	case cp.inPiece || cp.pieceWait:
		w[1]++
	default:
		w[2]++
	}
}

// check fails the run unless its crashes landed in every window.
func (w *crashWindows) check(t *testing.T) {
	t.Helper()
	t.Logf("crashes with no checkpoint running %d, with a piece in flight %d, with the manifest in flight %d", w[0], w[1], w[2])
	if slices.Contains(w[:], 0) {
		t.Fatal("a window had no crash")
	}
}

// addOne is the Txn that adds one to the counter.
func addOne() *Txn { return &Txn{Ops: []Op{Update(counterKey, 0, Add, 1)}} }

// The control-plane host checkpoints its group's tree once max_replay_bytes of records follow the
// last manifest, compacts the log to the index the runs hold, and frees the segments left with
// nothing live, so its Txns fill the disk several times over. Each crash, while a checkpoint runs
// or mid-round, landing the unflushed writes or not, restarts it from its manifest's runs, the
// base and applied index they carry, and the log after its replay LSN, the blobs it reported dead
// gone with the segments reused: its state at every index equals what it was before (MetaStore
// invariants), and the counter holds every increment answered.
func TestAHostCompactsAndRestartsFromItsManifest(t *testing.T) {
	r := compactingRun(t, 0)
	var token, want, written uint64
	compacted := false
	var windows crashWindows
	for crash := range 16 {
		written += r.crashRound(40, crash, &token, addOne, func() { want++ })
		windows.add(r.h)
		compacted = compacted || r.h.Shard().log.Base().Index > 1
		r.keep = crash%2 == 1
		r.restart(0)
		r.lead()
		got := r.count()
		if got < want {
			t.Fatalf("crash %d: the counter is %d after a restart, %d increments were answered", crash, got, want)
		}
		want = got
	}
	if !compacted || written < 2*smallDisk.DiskBlocks() {
		t.Fatalf("the log compacted %v and wrote %d blocks on a disk of %d", compacted, written, smallDisk.DiskBlocks())
	}
	windows.check(t)
}

// Planted: a restore from runs that takes the base they carry for the index applied hands the
// entries after the base to the state again, and the state check of the crash run fires.
func TestARestoreThatReappliesEntriesBreaksTheStateCheck(t *testing.T) {
	r := compactingRun(t, 0)
	r.plant = func(h *CtlHost) { h.cp.plantAppliedIsBase = true }
	var token uint64
	for range 4 {
		r.crashRound(40, 0, &token, addOne, func() {})
		r.restart(0)
		r.lead()
		if r.diverged > 0 {
			return
		}
	}
	t.Fatal("a restore that reapplies entries kept every state check")
}

// bigTreeRun crashes a single voter 24 times, at a different step each time, while its Txns each
// put a key of 900 bytes and delete the key put 200 Txns before, so that its tree holds about 200
// live keys in runs of several pieces, merged in steps of stepBytes, or whole for 0. No answered
// delete comes back after a restart.
func bigTreeRun(t *testing.T, stepBytes int) {
	r := compactingRun(t, stepBytes)
	val := make([]byte, 900)
	var token, seq uint64
	gone := map[uint64]bool{}
	next := func() *Txn {
		seq++
		ops := []Op{Put(attr(1, 2, seq), val)}
		if seq > 200 {
			ops = append(ops, Delete(attr(1, 2, seq-200)))
		}
		return &Txn{Ops: ops}
	}
	answered := func() {
		if seq > 200 {
			gone[seq-200] = true
		}
	}
	var windows crashWindows
	nonRoot := 0
	for crash := range 24 {
		r.crashRound(40, crash, &token, next, answered)
		windows.add(r.h)
		r.keep = crash%2 == 1
		r.restart(0)
		tree := r.h.Shard().State().Tree()
		nonRoot += max(0, len(tree.Pieces(nil))-tree.Runs())
		r.lead()
		tree = r.h.Shard().State().Tree()
		for k := range seq {
			if _, ok := tree.Get(attr(1, 2, k+1)); ok && gone[k+1] {
				t.Fatalf("crash %d: key %d, deleted by an answered Txn, came back", crash, k+1)
			}
		}
	}
	windows.check(t)
	t.Logf("restarts loaded %d pieces besides their runs' roots", nonRoot)
	if nonRoot == 0 {
		t.Fatal("no restart loaded a run of more than its root")
	}
}

// The big-tree run with whole merges, whose restarts load runs of several pieces.
func TestAHostRestartsFromRunsOfManyPieces(t *testing.T) { bigTreeRun(t, 0) }

// A tree whose merges take several steps of 8 KiB takes each step at a checkpoint until the merge
// ends, so its runs stay few and the log keeps room across crashes.
func TestAHostMergesItsTreeInStepsAcrossCrashes(t *testing.T) { bigTreeRun(t, 8<<10) }

// A tree that outgrows its disk leaves a checkpoint with no free segment, the reserve included,
// and nothing but a checkpoint frees one: the host stops with ErrNoSpace rather than wait.
func TestAHostWhoseCheckpointHasNoRoomStops(t *testing.T) {
	r := compactingRun(t, 0)
	r.failing = true
	val := make([]byte, 900)
	for k := range uint64(20_000) {
		r.ask(0, k+1, &Txn{Ops: []Op{Put(attr(1, 2, k+1), val)}})
		if err := r.h.Err(); err != nil {
			if !errors.Is(err, disklog.ErrNoSpace) {
				t.Fatalf("the host stopped with %v", err)
			}
			return
		}
	}
	t.Fatalf("the host still runs, its checkpoint running %v and its log stalled %v", r.h.cp.running, r.h.disk.Log.Stalled())
}

// A log stalled for room with too few records after the last manifest for a checkpoint to be due
// still checkpoints: the stall makes one due, which compacts the log and frees its segments, so
// the host's Txns go on past the disk's size.
func TestAStallForRoomMakesACheckpointDue(t *testing.T) {
	lc := ctlLogConfig()
	lc.MaxReplayBytes, lc.NoReserve, lc.Reserve = 1<<40, false, 8
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 64}
	r := newHostGroupOnDisks(t, 1, lc, geo, 0, nil)
	r.states = []map[uint64][]byte{{}}
	r.lead()
	for k := range 3 * geo.DiskBlocks() {
		if a := r.ask(0, k+1, addOne()); a == nil || a.Err != nil {
			t.Fatalf("Txn %d not answered (%+v): the log stalled %v, its checkpoint running %v", k+1, a, r.h.disk.Log.Stalled(), r.h.cp.running)
		}
	}
}

// A leader cut off from its followers keeps appending Txns it cannot commit: its oldest round
// holds an entry past its commit, so a checkpoint writes every entry past its compaction again in
// a full rewrite, after which the replay floor passes that round. A crash then recovers every
// entry the leader held, at the same index and term, from the rewrite.
func TestACutOffLeaderRewritesItsEntriesAndKeepsThemAcrossACrash(t *testing.T) {
	lc := ctlLogConfig()
	lc.MaxReplayBytes = 64 << 10
	r := newHostGroupOnDisks(t, 3, lc, smallDisk, 0, nil)
	l := r.leader()
	for k := range uint64(10) {
		if a := r.txnAt(l, k+1, "v"); a == nil || a.Err != nil {
			t.Fatalf("Txn %d before the cut: %+v", k+1, a)
		}
	}
	for i := range r.down {
		r.down[i] = i != l
	}
	h := r.hs[l]
	val := make([]byte, 1000)
	r.ask(l, 100, &Txn{Ops: []Op{Put(attr(1, 2, 100), val)}})
	cut := h.disk.Log.DurableLSN()
	for k := uint64(101); h.disk.Log.ReplayFloor() <= cut; k++ {
		if k == 2000 {
			t.Fatalf("the replay floor stayed at %d, behind the round at %d holding the first entry past the commit", h.disk.Log.ReplayFloor(), cut)
		}
		r.ask(l, k, &Txn{Ops: []Op{Put(attr(1, 2, k), val)}})
	}
	st := h.Shard().log
	first, _ := st.FirstIndex()
	last, _ := st.LastIndex()
	if commit := st.HardState().Commit; commit >= last {
		t.Fatalf("the leader committed through %d of %d entries", commit, last)
	}
	want, err := st.Entries(first, last+1, 1<<62)
	if err != nil {
		t.Fatal(err)
	}
	want = slices.Clone(want)
	for i := range want {
		want[i].Data = slices.Clone(want[i].Data)
	}
	r.restart(l)
	st = r.hs[l].Shard().log
	got, err := st.Entries(first, last+1, 1<<62)
	if err != nil {
		t.Fatalf("after the crash entries %d to %d: %v", first, last, err)
	}
	if len(got) != len(want) {
		t.Fatalf("after the crash %d entries from %d, before it %d", len(got), first, len(want))
	}
	for i := range want {
		if got[i].Index != want[i].Index || got[i].Term != want[i].Term || !bytes.Equal(got[i].Data, want[i].Data) {
			t.Fatalf("after the crash entry %d is at term %d, before it at term %d", want[i].Index, got[i].Term, want[i].Term)
		}
	}
}

// A voter's peer records change many times, each change a new entry of the whole set; once a
// checkpoint passes them the records owner holds the newest entry alone, and a restart loads it.
func TestCtlVoterRecordsKeepOnlyTheNewestEntry(t *testing.T) {
	r := compactingRun(t, 0)
	h := r.hs[0]
	for n := range uint32(300) {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			p := h.recs.peer(100 + n%7)
			p.log, p.heard, p.ver = uint64(n)+8, true, 0
			h.fail(h.writeRecords(ctx), out)
		})
		r.run(StepInterval)
	}
	want := slices.Clone(h.recs.peers)
	cut := h.disk.Log.DurableLSN()
	val := make([]byte, 1000)
	for k := uint64(2); h.disk.Log.ReplayFloor() <= cut; k++ {
		if k == 2000 {
			t.Fatalf("the replay floor stayed at %d, behind the records at %d", h.disk.Log.ReplayFloor(), cut)
		}
		r.ask(0, k, &Txn{Ops: []Op{Put(attr(1, 2, k), val)}})
	}
	r.restart(0)
	st := r.hs[0].recs.st
	first, _ := st.FirstIndex()
	last, _ := st.LastIndex()
	if last+1-first != 1 {
		t.Fatalf("the records owner holds %d entries after a checkpoint", last+1-first)
	}
	got := r.hs[0].recs.peers
	if len(got) != len(want) {
		t.Fatalf("after a restart the records are %+v, before it %+v", got, want)
	}
	for i := range want {
		if got[i].node != want[i].node || got[i].log != want[i].log || got[i].heard != want[i].heard || got[i].deleted != want[i].deleted {
			t.Fatalf("after a restart the records are %+v, before it %+v", got, want)
		}
	}
}

// A log an older release wrote holds one records entry per version at increasing indexes: a
// restart loads the last, and the next version, written at index 1, replaces them all.
func TestCtlVoterRecordsOfAnOlderReleaseLoad(t *testing.T) {
	r := compactingRun(t, 0)
	h := r.hs[0]
	set := func(log uint64) []byte {
		return append(le.AppendUint64(le.AppendUint32(nil, 100), log), recordHeard)
	}
	for ver := uint64(1); ver <= 3; ver++ {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			rs := &h.recs
			rs.ent[0] = raftpb.Entry{Index: ver, Term: 1, Data: set(10 + ver)}
			rs.st.Append(rs.ent[:])
			rs.round = raftshard.Round{Entries: rs.ent[:], HardState: raftpb.HardState{Term: 1}}
			h.fail(h.disk.Write(ctx, recordsOwner, ver, &rs.round, &h.lout), out)
		})
		r.run(StepInterval)
	}
	r.restart(0)
	h = r.hs[0]
	if p := h.recs.peers; len(p) != 1 || p[0].log != 13 || h.recs.durable != 3 {
		t.Fatalf("an older release's records load as %+v at version %d", p, h.recs.durable)
	}
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		h.recs.peer(100).log, h.recs.peer(100).ver = 20, 0
		h.fail(h.writeRecords(ctx), out)
	})
	r.run(StepInterval)
	r.restart(0)
	if p := r.hs[0].recs.peers; len(p) != 1 || p[0].log != 20 || r.hs[0].recs.durable != 4 {
		t.Fatalf("the records written over an older release's load as %+v at version %d", p, r.hs[0].recs.durable)
	}
}

// The group's log and a voter's peer records are two owners on one disk log, so a restart replays from the
// older of their two replay points, and with it blobs of the other that were dead before the crash. The
// voter restarts at many points between checkpoints, and each time goes on: it counts no block of such a
// blob dead twice, and its log frees what is dead.
func TestAVoterRestartedWithDeadBlobsToReplayGoesOn(t *testing.T) {
	r := compactingRun(t, 0)
	val, token := make([]byte, 1000), uint64(1)
	for n := range 60 {
		if n%3 == 0 {
			h := r.hs[0]
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
				p := h.recs.peer(100)
				p.log, p.heard, p.ver = uint64(n)+8, true, 0
				h.fail(h.writeRecords(ctx), out)
			})
		}
		for range 1 + n%11 {
			token++
			r.ask(0, token, &Txn{Ops: []Op{Put(attr(1, 2, 2+token%50), val)}})
		}
		r.restart(0)
		r.lead()
	}
}
