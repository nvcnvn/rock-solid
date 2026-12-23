package raftshard

import (
	"reflect"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// commit writes owner's round and, once it is durable, takes it into st as the shard does; it
// returns the durable LSN before the round, the LSN its record follows.
func (r *rig) commit(st *Storage, owner uint32, flush uint64, rd Round) uint64 {
	r.t.Helper()
	before := r.host.Log.DurableLSN()
	r.write(owner, flush, &rd)
	r.run()
	st.Append(rd.Entries)
	if rd.HardState != (raftpb.HardState{}) {
		st.SetHardState(rd.HardState)
	}
	st.removed = st.removed || rd.Removed
	st.Took(flush)
	if d := r.takeDone(); len(d) != 1 || d[0].Round != flush {
		r.t.Fatalf("owner %d round %d: done %v", owner, flush, d)
	}
	return before
}

// roll writes and removes a shard of its own until the log opens a segment, whose header names
// the newest manifest, so that a restart loads it.
func (r *rig) roll() {
	r.t.Helper()
	owner := uint32(99)
	for !r.host.Reusable(owner) {
		owner--
	}
	r.host.Add(owner, NewStorage())
	for i := uint64(1); i <= 40; i++ {
		r.write(owner, i, &Round{Entries: entries(i, 1, 1, 8<<10)})
		r.run()
	}
	r.takeDone()
	r.host.Remove(owner)
}

func (r *rig) replayLSN(owner uint32) uint64 {
	r.t.Helper()
	for _, ix := range r.host.Indexes(nil, r.host.Log.DurableLSN()) {
		if ix.Owner == owner {
			return ix.ReplayLSN
		}
	}
	r.t.Fatalf("owner %d not in the checkpoint's indexes", owner)
	return 0
}

// A shard's replay LSN is the LSN before its oldest round a restart needs, moving past a round
// once a compaction and a newer hard state make it dead, and before a blob still in flight.
func TestAShardsReplayLSNIsBeforeItsOldestLiveRound(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	first := r.commit(st, 5, 1, Round{Entries: entries(1, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1}})
	second := r.commit(st, 5, 2, Round{Entries: entries(3, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 3}})
	if got := r.replayLSN(5); got != first {
		t.Fatalf("replay LSN %d, want %d before the first round", got, first)
	}
	if err := r.host.Compact(5, 2, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	if got := r.replayLSN(5); got != second {
		t.Fatalf("with the first round dead the replay LSN is %d, want %d before the second", got, second)
	}
	idle := NewStorage()
	r.host.Add(6, idle)
	durable := r.host.Log.DurableLSN()
	if got := r.replayLSN(6); got != durable {
		t.Fatalf("a shard with no round has replay LSN %d, want the durable %d", got, durable)
	}
	r.write(6, 1, &Round{Entries: entries(1, 1, 1, 100)})
	if got := r.host.Indexes(nil, durable+5)[1].ReplayLSN; got != durable {
		t.Fatalf("a shard with a round in flight has replay LSN %d, want %d, the durable LSN at its submit", got, durable)
	}
}

// A checkpoint names every shard, so its manifest's replay floor stays before the oldest round a
// restart needs; the restart replays each shard from its own replay LSN on the base its runs
// restore, skipping the dead rounds between the floor and it.
func TestACheckpointKeepsTheFloorAtTheOldestLiveRound(t *testing.T) {
	r := newRig(t)
	busy, idle := NewStorage(), NewStorage()
	r.host.Add(5, busy)
	r.host.Add(6, idle)
	held := r.commit(idle, 6, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 6, Commit: 1}})
	r.commit(busy, 5, 1, Round{Entries: entries(1, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1}})
	live := r.commit(busy, 5, 2, Round{Entries: entries(3, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 4}})
	if err := r.host.Compact(5, 2, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	if floor := r.checkpoint(); floor != held {
		t.Fatalf("the manifest's replay floor is %d, want %d before the idle shard's round", floor, held)
	}
	r.roll()
	refs := map[uint32]int{5: len(r.host.shard(5).refs), 6: len(r.host.shard(6).refs)}
	r.bases = map[uint32]raftpb.SnapshotMetadata{5: busy.Base()}
	sts := r.crash(5, 6)
	for o, want := range map[uint32]*Storage{5: busy, 6: idle} {
		got := sts[o]
		gl, _ := got.LastIndex()
		wl, _ := want.LastIndex()
		if got.HardState() != want.HardState() || gl != wl || got.Base().Index != want.Base().Index {
			t.Fatalf("owner %d recovered hard state %+v, last %d, base %d; want %+v, %d, %d", o, got.HardState(), gl, got.Base().Index, want.HardState(), wl, want.Base().Index)
		}
		if n := len(r.host.shard(o).refs); n != refs[o] {
			t.Fatalf("owner %d holds %d blobs after the restart, want %d: a dead round before its replay LSN came back", o, n, refs[o])
		}
	}
	if got := r.replayLSN(5); got != live {
		t.Fatalf("after the restart owner 5's replay LSN is %d, want %d", got, live)
	}
}

// An idle shard's newest hard state would hold the floor back for good: a checkpoint writes it
// again, with the replica's removal and deletion, and the next checkpoint's floor passes the old
// round, from which a restart recovers the same hard state, removal and deletion.
func TestACheckpointRewritesAnIdleShardsHardState(t *testing.T) {
	r := newRig(t)
	busy, idle := NewStorage(), NewStorage()
	r.host.Add(5, busy)
	r.host.Add(6, idle)
	hs := raftpb.HardState{Term: 2, Vote: 3, Commit: 2}
	held := r.commit(idle, 6, 1, Round{Entries: entries(1, 2, 2, 100), HardState: hs, Removed: true, Deleted: true})
	if err := r.host.Compact(6, 2, raftpb.ConfState{Voters: []uint64{3}}); err != nil {
		t.Fatal(err)
	}
	r.commit(busy, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	base := r.host.Log.DurableLSN()
	if floor := r.checkpoint(); floor != held {
		t.Fatalf("the first manifest's floor is %d, want %d before the idle shard's round", floor, held)
	}
	if err := r.host.Rewrite(&r.ctx, base, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	if len(r.takeDone()) != 0 {
		t.Fatal("the host's own round was reported done to the shard")
	}
	if floor := r.checkpoint(); floor <= held {
		t.Fatalf("after the rewrite the floor is %d, still at or before the old round's %d", floor, held)
	}
	r.roll()
	r.bases = map[uint32]raftpb.SnapshotMetadata{6: idle.Base()}
	sts := r.crashCleaned(5, 6)
	if got := sts[6]; got.HardState() != hs || !got.Removed() || !got.Deleted() {
		t.Fatalf("the idle shard recovered hard state %+v, removed %v, deleted %v; want %+v, removed and deleted", got.HardState(), got.Removed(), got.Deleted(), hs)
	}
}

// A shard that never had a hard state, a replica its leader has not reached yet, holds only its
// boot state, written twice as a new replica does, the second round making the first dead; that
// would hold the floor back for good: a checkpoint writes the boot state again, the next
// checkpoint's floor passes the old round, and a restart recovers the same base.
func TestACheckpointRewritesTheBootStateOfAShardWithNoHardState(t *testing.T) {
	r := newRig(t)
	busy, idle := NewStorage(), NewStorage()
	boot := raftpb.SnapshotMetadata{Index: 3, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}
	if err := idle.ApplySnapshot(raftpb.Snapshot{Metadata: boot}); err != nil {
		t.Fatal(err)
	}
	r.host.Add(5, busy)
	r.host.Add(6, idle)
	r.commit(idle, 6, 1, Round{Snapshot: raftpb.Snapshot{Metadata: boot}})
	held := r.commit(idle, 6, 2, Round{Snapshot: raftpb.Snapshot{Metadata: boot}})
	r.commit(busy, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	base := r.host.Log.DurableLSN()
	if floor := r.checkpoint(); floor != held {
		t.Fatalf("the first manifest's floor is %d, want %d before the boot round", floor, held)
	}
	if err := r.host.Rewrite(&r.ctx, base, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	if len(r.takeDone()) != 0 {
		t.Fatal("the host's own round was reported done to the shard")
	}
	if floor := r.checkpoint(); floor <= held {
		t.Fatalf("after the rewrite the floor is %d, still at or before the old round's %d", floor, held)
	}
	r.roll()
	sts := r.crashCleaned(5, 6)
	if got := sts[6]; got.Base().Index != boot.Index || got.Base().Term != boot.Term || !reflect.DeepEqual(got.Base().ConfState.Voters, boot.ConfState.Voters) {
		t.Fatalf("the shard recovered base %+v, want %+v", got.Base(), boot)
	}
}

// A deleted shard whose oldest live round holds an entry past its commit is written again whole
// by a checkpoint, the deletion flag with it: once the rewrite kills the deletion round, a crash
// still restarts the shard deleted, with every entry and its hard state.
func TestAFullRewriteOfADeletedShardKeepsItDeleted(t *testing.T) {
	r := newRig(t)
	busy, deleted := NewStorage(), NewStorage()
	r.host.Add(5, busy)
	r.host.Add(6, deleted)
	hs := raftpb.HardState{Term: 2, Vote: 3, Commit: 2}
	held := r.commit(deleted, 6, 1, Round{Entries: entries(1, 3, 2, 100), HardState: hs, Removed: true, Deleted: true})
	r.commit(busy, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	base := r.host.Log.DurableLSN()
	if floor := r.checkpoint(); floor != held {
		t.Fatalf("the first manifest's floor is %d, want %d before the deleted shard's round", floor, held)
	}
	if err := r.host.Rewrite(&r.ctx, base, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	if len(r.takeDone()) != 0 {
		t.Fatal("the host's own round was reported done to the shard")
	}
	if floor := r.checkpoint(); floor <= held {
		t.Fatalf("after the rewrite the floor is %d, still at or before the old round's %d", floor, held)
	}
	r.roll()
	sts := r.crashCleaned(5, 6)
	got := sts[6]
	if last, _ := got.LastIndex(); last != 3 || got.HardState() != hs || !got.Removed() || !got.Deleted() {
		t.Fatalf("the deleted shard recovered entries to %d, hard state %+v, removed %v, deleted %v; want 3, %+v, removed and deleted", last, got.HardState(), got.Removed(), got.Deleted(), hs)
	}
}

// A shard whose round lies past the LSN a rewrite is given is not rewritten; one with a round in
// flight is left to that round, whose hard state is newer; one whose oldest live round holds
// entries a compaction has not reached is not rewritten either.
func TestRewriteLeavesAShardWithARoundInFlightOrLiveEntries(t *testing.T) {
	r := newRig(t)
	st, other := NewStorage(), NewStorage()
	r.host.Add(5, st)
	r.host.Add(6, other)
	r.commit(st, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	if err := r.host.Compact(5, 1, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	r.commit(other, 6, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	rewrite := func(lsn uint64, why string) {
		t.Helper()
		n := len(r.host.flights)
		if err := r.host.Rewrite(&r.ctx, lsn, &r.out); err != nil {
			t.Fatal(err)
		}
		if len(r.host.flights) != n {
			t.Fatalf("rewrite submitted %d blobs %s, want none", len(r.host.flights)-n, why)
		}
	}
	rewrite(r.host.shard(5).refs[0].LSN-1, "for a round past its LSN")
	r.write(5, 2, &Round{HardState: raftpb.HardState{Term: 2, Vote: 1, Commit: 1}})
	rewrite(r.host.Log.DurableLSN(), "with a round in flight")
}

// An owner whose removed shard's blobs can still replay is given to no shard until a manifest's
// floor passes them, and a restart that replays them as an owner hosted by none keeps it so.
func TestARemovedOwnerIsReusableOnceTheFloorPassesItsBlobs(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	r.host.Remove(5)
	if r.host.Reusable(5) {
		t.Fatal("a removed owner is reusable while its blobs can replay")
	}
	r.crash()
	if r.host.Reusable(5) {
		t.Fatal("after a restart that replayed its blobs a removed owner is reusable")
	}
	r.checkpoint()
	r.roll()
	if !r.host.Reusable(5) {
		t.Fatal("a removed owner whose blobs lie before the floor is not reusable")
	}
	r.host.Add(5, NewStorage())
}

// A manifest made durable is not loaded until a segment header names it, so an owner whose removed
// shard's blobs only that manifest's floor passes is not given to a new shard until then, which
// would replay them as its own.
func TestARemovedOwnerIsNotReusableBeforeASegmentHeaderNamesTheManifest(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	r.host.Remove(5)
	r.checkpoint()
	if r.host.Reusable(5) {
		t.Fatal("owner 5 is reusable while recovery would still load the manifest before the one whose floor passes its blobs")
	}
	r.roll()
	fresh := NewStorage()
	r.host.Add(5, fresh)
	hs := raftpb.HardState{Term: 3, Vote: 2}
	r.commit(fresh, 5, 1, Round{HardState: hs})
	sts := r.crash(5)
	if l, _ := sts[5].LastIndex(); l != 0 || sts[5].HardState() != hs {
		t.Fatalf("the new shard of owner 5 recovered last index %d and hard state %+v, want 0 and %+v", l, sts[5].HardState(), hs)
	}
}

// A shard removed from the round driver leaves its owner to no new shard while a manifest a
// restart may load names it: neither the checkpoint running at the removal nor a later manifest
// no segment header names yet frees it, only a header naming a manifest begun after the removal.
func TestARemovedRemoteOwnerIsReusableOnceAManifestLeavingItOutIsNamed(t *testing.T) {
	r := newRig(t)
	r.host.AddRemote(6, 1, 0, disklog.Replica{Group: 3, ID: 4})
	durable := r.host.Log.DurableLSN()
	if err := r.host.Log.BeginCheckpoint(r.host.RemoteIndexes(nil, durable)); err != nil {
		t.Fatal(err)
	}
	r.host.RemoveRemote(6, 0)
	if err := r.host.Log.EndCheckpoint(&r.ctx, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	r.roll()
	if r.host.Reusable(6) {
		t.Fatal("owner 6 is reusable while the manifest a restart loads names its removed shard")
	}
	r.checkpoint()
	if r.host.Reusable(6) {
		t.Fatal("owner 6 is reusable before a segment header names the manifest leaving it out")
	}
	r.roll()
	if !r.host.Reusable(6) {
		t.Fatal("owner 6 is not reusable once a segment header names a manifest leaving it out")
	}
}

// A shard hosted on a restored base takes its compaction index from it, so a replayed round the
// base covers is dead after the restart, as it was before, and one past the base stays live.
func TestARestartTakesTheCompactionIndexFromTheBase(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Entries: entries(1, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1}})
	r.commit(st, 5, 2, Round{Entries: entries(3, 1, 1, 100)})
	r.commit(st, 5, 3, Round{Entries: entries(4, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 4}})
	if err := r.host.Compact(5, 3, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	want := len(r.host.shard(5).refs)
	r.checkpoint()
	r.roll()
	r.bases = map[uint32]raftpb.SnapshotMetadata{5: st.Base()}
	r.crash(5)
	if hd := r.host.shard(5); hd.compacted != 3 || len(hd.refs) != want {
		t.Fatalf("after the restart the host's compaction index is %d and it holds %d blobs; want 3 and %d", hd.compacted, len(hd.refs), want)
	}
}

// A rewrite repeats the newest hard state the host made durable, which the shard may not have
// taken yet: its storage's older one would replace it on a restart, a vote and term gone back.
func TestARewriteWritesTheHostsNewestHardStateBeforeTheShardTakesIt(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(6, st)
	r.commit(st, 6, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	if err := r.host.Compact(6, 1, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	newer := raftpb.HardState{Term: 2, Vote: 2, Commit: 1}
	r.write(6, 2, &Round{HardState: newer, Removed: true})
	r.run()
	r.checkpoint()
	if err := r.host.Rewrite(&r.ctx, r.host.Log.DurableLSN(), &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	st.SetHardState(newer)
	r.bases = map[uint32]raftpb.SnapshotMetadata{6: st.Base()}
	sts := r.crashCleaned(6)
	if got := sts[6]; got.HardState() != newer || !got.Removed() {
		t.Fatalf("the restart recovered hard state %+v, removed %v; want %+v, removed", got.HardState(), got.Removed(), newer)
	}
}

// A shard started on a base no run holds yet, as format's boot state or a snapshot is, keeps the
// round that wrote the base live: only a restart that restores the base from its runs compacts to it.
func TestTheRoundOfABaseNoRunHoldsStaysLive(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	boot := raftpb.SnapshotMetadata{Index: 3, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: boot}); err != nil {
		t.Fatal(err)
	}
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Snapshot: raftpb.Snapshot{Metadata: boot}})
	r.commit(st, 5, 2, Round{HardState: raftpb.HardState{Term: 2, Vote: 1, Commit: 3}})
	r.commit(st, 5, 3, Round{HardState: raftpb.HardState{Term: 3, Vote: 2, Commit: 3}})
	sts := r.crashCleaned(5)
	if got := sts[5].Base(); got.Index != 3 || len(got.ConfState.Voters) != 3 {
		t.Fatalf("the restart lost the boot base: %+v", got)
	}
}

// A removed shard's round that turns durable after the removal keeps its owner from a new shard
// until the loadable manifest's floor passes that round too.
func TestARemovedShardsRoundInFlightKeepsItsOwnerOnceDurable(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	r.write(5, 2, &Round{Entries: entries(2, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 2}})
	r.host.Remove(5)
	floor := r.checkpoint()
	r.roll()
	if r.host.Reusable(5) {
		t.Fatalf("owner 5 is reusable with its removed shard's round durable after the floor %d", floor)
	}
}

// A restart on a base its runs restore past the host's last compaction reports dead the replayed
// entry rounds that base covers, even when the one round holding a hard state closes no earlier one.
func TestARestartCollectsTheRoundsItsRestoredBaseCovers(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(5, st)
	r.commit(st, 5, 1, Round{Entries: entries(1, 2, 1, 100)})
	r.commit(st, 5, 2, Round{Entries: entries(3, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 3}})
	want := r.host.shard(5).rounds[1].blobs
	r.checkpoint()
	r.roll()
	if err := st.Compact(3, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	r.bases = map[uint32]raftpb.SnapshotMetadata{5: st.Base()}
	r.crash(5)
	if n := len(r.host.shard(5).refs); n != want {
		t.Fatalf("after the restart the host holds %d blobs of owner 5, want %d of the round holding its hard state", n, want)
	}
}

// A shard retains the payload its storage holds and that of its rounds written and not yet
// taken into it, durable or not, so a shard told late of its durable rounds is never under its
// bound only for the time being.
func TestRetainedCountsTheStorageAndTheRoundsNotTaken(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(6, st)
	r.commit(st, 6, 1, Round{Entries: entries(1, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1}})
	if got := r.host.Retained(6); got != 200 {
		t.Fatalf("retained %d after a round of 200 bytes", got)
	}
	next := Round{Entries: entries(3, 1, 1, 300)}
	r.write(6, 2, &next)
	if got := r.host.Retained(6); got != 500 {
		t.Fatalf("retained %d with a round of 300 bytes in flight, want 500", got)
	}
	r.run()
	if got := r.host.Retained(6); got != 500 {
		t.Fatalf("retained %d with the round durable and not taken, want 500", got)
	}
	st.Append(next.Entries)
	st.Took(2)
	if got := r.host.Retained(6); got != 500 {
		t.Fatalf("retained %d once the shard took the round, want 500", got)
	}
}

// Regression: a full rewrite writes the storage's entries, so one taken after a round is durable
// and before the shard took that round into its storage, as a chunk store's due checkpoint in the
// same handler is, would make the round dead without its entries.
func TestAFullRewriteWaitsForTheShardToTakeEveryDurableRound(t *testing.T) {
	r := newRig(t)
	st := NewStorage()
	r.host.Add(6, st)
	hs := raftpb.HardState{Term: 1, Vote: 2}
	r.commit(st, 6, 1, Round{Entries: entries(1, 2, 1, 100), HardState: hs})
	second := Round{Entries: entries(3, 2, 1, 100), HardState: hs}
	r.write(6, 2, &second)
	r.run()
	r.checkpoint()
	if err := r.host.Rewrite(&r.ctx, r.host.Log.DurableLSN(), &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	st.Append(second.Entries)
	r.takeDone()
	sts := r.crashCleaned(6)
	if last, _ := sts[6].LastIndex(); last != 4 {
		t.Fatalf("the restart recovered entries to %d, want the 4 the shard was told durable", last)
	}
}

// A full rewrite holding more than the pool has free goes out a few blobs at a time as buffers
// free, a compaction waiting until it read the entries, which a later Compact(0) of a step
// checkpoint leaves as it is, and a shard after it in the host still gets its own rewrite: both
// floors move on, and a restart recovers every entry and hard state.
func TestAFullRewriteLargerThanThePoolGoesOutAsBuffersFree(t *testing.T) {
	r := newRig(t)
	stuck, idle := NewStorage(), NewStorage()
	r.host.Add(6, stuck)
	r.host.Add(5, idle)
	hs := raftpb.HardState{Term: 1, Vote: 2, Commit: 2}
	for i := uint64(1); i <= 12; i++ {
		r.commit(stuck, 6, i, Round{Entries: entries(4*i-3, 4, 1, 2000), HardState: hs})
	}
	idleHS := raftpb.HardState{Term: 2, Vote: 3, Commit: 1}
	r.commit(idle, 5, 1, Round{Entries: entries(1, 1, 2, 100), HardState: idleHS})
	if err := r.host.Compact(5, 1, raftpb.ConfState{Voters: []uint64{3}}); err != nil {
		t.Fatal(err)
	}
	r.checkpoint()
	pool := r.ctx.Pool.(*sim.Pool)
	hog, err := pool.Alloc(pool.Available() - 32<<10)
	if err != nil {
		t.Fatal(err)
	}
	before := r.host.Log.DurableLSN()
	if err := r.host.Rewrite(&r.ctx, before, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	if err := r.host.Compact(6, 2, raftpb.ConfState{Voters: []uint64{2}}); err != nil {
		t.Fatal(err)
	}
	if err := r.host.Compact(6, 0, raftpb.ConfState{}); err != nil {
		t.Fatal(err)
	}
	if b := stuck.Base().Index; b != 0 {
		t.Fatalf("the storage compacted to %d while its rewrite was going out", b)
	}
	r.run()
	pool.Free(hog)
	if b := stuck.Base().Index; b != 2 {
		t.Fatalf("the storage is at base %d once its rewrite went out, want 2", b)
	}
	if floor := r.checkpoint(); floor < before {
		t.Fatalf("after the rewrites the floor is %d, before the rounds durable at %d", floor, before)
	}
	r.roll()
	r.bases = map[uint32]raftpb.SnapshotMetadata{5: idle.Base(), 6: stuck.Base()}
	sts := r.crashCleaned(5, 6)
	if last, _ := sts[6].LastIndex(); last != 48 || sts[6].HardState() != hs {
		t.Fatalf("the stuck shard recovered entries to %d and hard state %+v, want 48 and %+v", last, sts[6].HardState(), hs)
	}
	if got := sts[5].HardState(); got != idleHS {
		t.Fatalf("the idle shard recovered hard state %+v, want %+v", got, idleHS)
	}
}

// A round written while a full rewrite goes out waits behind it, so a crash at any point of the two, the
// cleaner run or not, keeps every entry the shard was told durable and never a part of the rewrite.
func TestARoundHeldBehindAFullRewriteSurvivesACrashAtEveryPoint(t *testing.T) {
	for _, cleaned := range []bool{false, true} {
		for k := 0; ; k++ {
			r := newRig(t)
			stuck := NewStorage()
			r.host.Add(6, stuck)
			hs := raftpb.HardState{Term: 1, Vote: 2, Commit: 2}
			for i := uint64(1); i <= 12; i++ {
				r.commit(stuck, 6, i, Round{Entries: entries(4*i-3, 4, 1, 2000), HardState: hs})
			}
			r.checkpoint()
			pool := r.ctx.Pool.(*sim.Pool)
			if _, err := pool.Alloc(pool.Available() - 32<<10); err != nil {
				t.Fatal(err)
			}
			if err := r.host.Rewrite(&r.ctx, r.host.Log.DurableLSN(), &r.out); err != nil {
				t.Fatal(err)
			}
			r.absorb()
			if r.host.shard(6).rw == nil {
				t.Fatal("rewrite went out whole")
			}
			hs2 := raftpb.HardState{Term: 1, Vote: 2, Commit: 3}
			held := Round{Entries: entries(49, 4, 1, 2000), HardState: hs2}
			r.write(6, 13, &held)
			if r.host.shard(6).wait != 13 {
				t.Fatal("round 13 not held")
			}
			for n := 0; n < k && len(r.queue) > 0; n++ {
				r.step()
			}
			finished := len(r.queue) == 0
			want, wantHS := uint64(48), hs
			for _, d := range r.takeDone() {
				if d.Round == 13 {
					want, wantHS = 52, hs2
				}
			}
			var sts map[uint32]*Storage
			if cleaned {
				sts = r.crashCleaned(6)
			} else {
				sts = r.crash(6)
			}
			last, _ := sts[6].LastIndex()
			got := sts[6].HardState()
			if last < want || last > 52 || (want == 52 && got != wantHS) || (got != hs && got != hs2) {
				t.Fatalf("cleaned %v, crash after %d steps: last %d hs %+v, want >= %d hs %+v", cleaned, k, last, got, want, wantHS)
			}
			if finished {
				break
			}
		}
	}
}

// TestARestartMailsAShardOnTheRoundDriverItsLiveRounds restarts a disk whose shard 6 moved to the
// round driver: its blobs past its replay LSN reach it as mail, in order, then the end of the
// replay, and a Rounds taking them rebuilds its storage; its blobs a compaction and a newer hard
// state made dead, which another shard's older round keeps in the replay, are not mailed.
func TestARestartMailsAShardOnTheRoundDriverItsLiveRounds(t *testing.T) {
	r := newRig(t)
	st5, st6 := NewStorage(), NewStorage()
	r.host.Add(5, st5)
	r.host.Add(6, st6)
	cs := raftpb.ConfState{Voters: []uint64{1}}
	r.commit(st5, 5, 1, Round{Entries: entries(1, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}})
	r.commit(st6, 6, 1, Round{Entries: entries(1, 2, 1, 100)})
	r.commit(st6, 6, 2, Round{Entries: entries(3, 1, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 3}})
	if err := r.host.Compact(6, 3, cs); err != nil {
		t.Fatal(err)
	}
	r.commit(st6, 6, 3, Round{Entries: entries(4, 2, 1, 100), HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 5}})
	from := r.replayLSN(6)
	if floor := r.checkpoint(); floor >= from {
		t.Fatalf("the floor %d is not behind shard 6's replay LSN %d", floor, from)
	}
	r.roll()
	r.remote = []uint32{6}
	r.crash(5)
	mail := r.host.Mail(nil)
	if len(mail) < 2 || mail[len(mail)-1].Kind != MailRecovered {
		t.Fatalf("mail %+v ends with no end of the replay", mail)
	}
	base := st6.Base()
	st := NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: base}); err != nil {
		t.Fatal(err)
	}
	rs := NewRounds(6, st, r.host.Log.MaxBlobBytes())
	for _, m := range mail[:len(mail)-1] {
		if m.Loop != 1 || m.Shard != 0 || m.Kind != MailReplayed || m.Ref.LSN <= from {
			t.Fatalf("mail %+v for shard 6, whose replay LSN is %d", m, from)
		}
		if err := rs.Replay(m.Ref, m.Blob, m.Data); err != nil {
			t.Fatal(err)
		}
	}
	rs.Replayed()
	if last, _ := st.LastIndex(); last != 5 || st.HardState() != st6.HardState() {
		t.Fatalf("shard 6 replayed to last index %d, hard state %+v; want 5 and %+v", last, st.HardState(), st6.HardState())
	}
	if dead := rs.Dead(nil); len(dead) != 0 {
		t.Fatalf("its one live round replayed, the shard reports %v dead", dead)
	}
}

func (r *rig) remoteReplayLSN(owner uint32) uint64 {
	r.t.Helper()
	durable := r.host.Log.DurableLSN()
	for _, ix := range r.host.RemoteIndexes(nil, durable) {
		if ix.Owner == owner {
			return ix.ReplayLSN
		}
	}
	r.t.Fatalf("owner %d not on the round driver", owner)
	return 0
}

// TestAShardOnTheRoundDriverIsNamedBeforeItsFirstReport adds shard 6 on the round driver: until it
// reports, a checkpoint names it with the durable LSN when it was added, before every blob it
// writes, which later records pass; once it reports, with that LSN; and after a restart, before it
// reports again, with the LSN the loaded manifest names it with.
func TestAShardOnTheRoundDriverIsNamedBeforeItsFirstReport(t *testing.T) {
	r := newRig(t)
	st5 := NewStorage()
	r.host.Add(5, st5)
	r.commit(st5, 5, 1, Round{Entries: entries(1, 1, 1, 100)})
	added := r.host.Log.DurableLSN()
	r.host.AddRemote(6, 1, 0, disklog.Replica{})
	r.commit(st5, 5, 2, Round{Entries: entries(2, 1, 1, 100)})
	if got := r.remoteReplayLSN(6); got != added {
		t.Fatalf("shard 6, added at durable LSN %d, is named with %d before it reports", added, got)
	}
	reported := r.host.Log.DurableLSN() - 1
	r.host.RemoteReplay(6, reported)
	if floor := r.checkpoint(); floor > reported {
		t.Fatalf("the floor %d passed shard 6's reported replay LSN %d", floor, reported)
	}
	r.roll()
	r.remote = []uint32{6}
	r.crash(5)
	if got := r.remoteReplayLSN(6); got != reported {
		t.Fatalf("after a restart shard 6 is named with %d before it reports, the manifest's %d", got, reported)
	}
}

// TestALoadedManifestNamesAShardsRunsWithTheirBounds loads a manifest naming shard 6's run with
// a merge bound: until the shard's flush names its runs again, a checkpoint names that run with its
// bound, or a crash after it would load the run whole, dead pieces included.
func TestALoadedManifestNamesAShardsRunsWithTheirBounds(t *testing.T) {
	h := NewHost(nil)
	h.AddRemote(6, 1, 0, disklog.Replica{})
	run := disklog.BlobRef{Segment: 2, Block: 3, LSN: 4}
	bounds := []disklog.MergeBound{{Run: run, Key: []byte("k"), Dead: 1}}
	h.Loaded(&disklog.Manifest{Indexes: []disklog.ManifestIndex{{Owner: 6, ReplayLSN: 5, Runs: []disklog.BlobRef{run}, Bounds: bounds}}})
	if ix := h.RemoteIndexes(nil, 9)[0]; !reflect.DeepEqual(ix.Bounds, bounds) {
		t.Fatalf("after a load shard 6 is named with bounds %+v, want %+v", ix.Bounds, bounds)
	}
}

// remoteFlush runs a due checkpoint in which owner's shard on the round driver names carried as
// the runs its flush carries and writes one piece, root marking it a run's last; cut replies its
// flush cut, as its loop does for a removed shard, and removed takes the shard off the round
// driver, both before its flush ends.
func (r *rig) remoteFlush(owner uint32, carried []disklog.BlobRef, root, cut, removed bool) {
	r.t.Helper()
	durable := r.host.Log.DurableLSN()
	if err := r.host.Log.BeginCheckpoint(r.host.RemoteIndexes(nil, durable)); err != nil {
		r.t.Fatal(err)
	}
	r.host.BeginFlush(durable)
	r.host.RemoteRuns(owner, r.host.cp, carried, nil)
	r.host.RemotePiece(owner, r.host.cp, []byte("piece"), root)
	if err := r.host.WritePieces(&r.ctx, &r.out); err != nil {
		r.t.Fatal(err)
	}
	r.absorb()
	r.run()
	if cut {
		r.host.RemotePiece(owner, r.host.cp, nil, true)
	}
	if removed {
		r.host.RemoveRemote(owner, 0)
	} else if !cut {
		r.host.RemotePiece(owner, r.host.cp, nil, false)
	}
	if err := r.host.Log.EndCheckpoint(&r.ctx, &r.out); err != nil {
		r.t.Fatal(err)
	}
	r.absorb()
	r.run()
	r.host.Checkpointed(durable)
	r.host.Mail(nil)
}

// The pieces of shards on the round driver go out, and their checkpoint ends, with every ordinary
// buffer held, as by writes that wait for that very checkpoint, and one at a time, so that they
// leave the cleaner its share of the reserve; a piece whose checkpoint failed holds back none.
func TestRemoteShardsPiecesGoOutWithTheOrdinaryPoolHeld(t *testing.T) {
	r := newRig(t)
	owners := []uint32{5, 6, 7}
	for _, o := range owners {
		r.host.AddRemote(o, 1, uint32(o), disklog.Replica{Group: 3, ID: uint64(o)})
	}
	pool := r.ctx.Pool.(*sim.Pool)
	if _, err := pool.Alloc(pool.LargestFree()); err != nil {
		t.Fatal(err)
	}
	for _, err := pool.Alloc(core.BlockSize); err == nil; _, err = pool.Alloc(core.BlockSize) {
	}
	r.host.pieces = []remotePiece{{ticket: 1 << 40, owner: 5}}
	r.host.FlushFailed(nil)
	durable, kept := r.host.Log.DurableLSN(), pool.Use().ReserveUsed
	if err := r.host.Log.BeginCheckpoint(r.host.RemoteIndexes(nil, durable)); err != nil {
		t.Fatal(err)
	}
	r.host.BeginFlush(durable)
	for _, o := range owners {
		r.host.RemoteRuns(o, r.host.cp, nil, nil)
		r.host.RemotePiece(o, r.host.cp, []byte("piece"), true)
	}
	for n := len(r.written); len(r.written) < n+len(owners); {
		at := len(r.written)
		if err := r.host.WritePieces(&r.ctx, &r.out); err != nil {
			t.Fatal(err)
		}
		if used := pool.Use().ReserveUsed - kept; used > core.BlockSize {
			t.Fatalf("%d bytes of the reserve taken at once", used)
		}
		r.absorb()
		r.run()
		if len(r.written) == at {
			t.Fatalf("%d of %d pieces went out", at-n, len(owners))
		}
	}
	for _, o := range owners {
		r.host.RemotePiece(o, r.host.cp, nil, false)
	}
	if err := r.host.Log.EndCheckpoint(&r.ctx, &r.out); err != nil {
		t.Fatal(err)
	}
	r.absorb()
	r.run()
	if r.checkpoints != 1 {
		t.Fatalf("%d checkpoints ended, want 1", r.checkpoints)
	}
}

// A shard whose flush is cut, taken off the round driver or answered cut by its loop or by
// itself, is named by the running checkpoint's manifest with the runs its begin named: the runs
// the flush carried in their place, a merge having replaced some, lack what its unwritten pieces
// held, and a restart before a manifest leaving the shard out is named restores it.
func TestARemoteShardWhoseFlushIsCutKeepsTheRunsItsCheckpointBegan(t *testing.T) {
	for _, c := range []struct{ cut, removed bool }{{false, true}, {true, true}, {true, false}} {
		r := newRig(t)
		r.host.AddRemote(6, 1, 0, disklog.Replica{Group: 3, ID: 4})
		r.remoteFlush(6, nil, true, false, false)
		began := r.host.remote[r.host.remoteAt[6]].runs
		if len(began) != 1 {
			t.Fatalf("shard 6 holds runs %v after its first flush, want one", began)
		}
		r.remoteFlush(6, nil, false, c.cut, c.removed)
		r.roll()
		r.remote = []uint32{6}
		r.crash()
		if got := r.host.remote[0].runs; !reflect.DeepEqual(got, began) {
			t.Fatalf("cut %v, removed %v: a restart names shard 6 with runs %v, want %v, those the checkpoint running at the cut began with", c.cut, c.removed, got, began)
		}
	}
}

// A checkpoint fails and the next begins with no record durable in between, so at the same base,
// while the shard's word that it wrote all it has for the first is still on its way. The shard has
// written nothing for the second: that must not end before the shard's own answer to it, or its
// manifest would leave out what the shard's memtable holds.
func TestALateReplyToAFailedCheckpointIsNotTakenForTheNext(t *testing.T) {
	r := newRig(t)
	r.host.AddRemote(6, 1, 6, disklog.Replica{Group: 3, ID: 6})
	base := r.host.Log.DurableLSN()
	begin := func() uint64 {
		r.host.BeginFlush(base)
		mail := r.host.Mail(nil)
		if m := mail[len(mail)-1]; m.Kind == MailFlush {
			return m.Base
		}
		t.Fatalf("the shard was mailed %+v, want a flush last", mail)
		return 0
	}
	first := begin()
	r.host.FlushFailed(nil)
	second := begin()
	r.host.RemotePiece(6, first, nil, false)
	if !r.host.Flushing() {
		t.Fatal("the second checkpoint took the shard's reply to the first as its own")
	}
	r.host.RemotePiece(6, second, nil, false)
	if r.host.Flushing() {
		t.Fatal("the second checkpoint did not take the shard's reply to it")
	}
}
