package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A removed shard stays removed: a crash before the checkpoint after its removal, whose manifest
// still names it, and one after it restart without it and with every other shard whole; its owner
// goes to no new shard until the replay floor passes its blobs, the segments of its tree's pieces
// are freed, and a new shard given its owner then
// restarts with its own entries alone, none of the removed shard's runs or rounds.
func TestARemovedShardStaysRemovedAcrossACrash(t *testing.T) {
	t.Parallel()
	for _, after := range []bool{false, true} {
		r := newRaftRig(t, raftConfig(), raftGeometry, 7, 9)
		rnd := core.NewRand(5)
		for range 300 {
			r.write(r.shards[rnd.Below(2)], 1+int(rnd.Below(8)), 1000+int(rnd.Below(7000)))
			for range rnd.Below(6) {
				r.step()
			}
		}
		r.settle()
		names9 := func() bool {
			return slices.ContainsFunc(r.s.idx, func(ix disklog.CheckpointIndex) bool { return ix.Owner == 9 })
		}
		if !names9() {
			t.Fatal("the last manifest before the removal does not name the shard")
		}
		pieces := map[uint32]bool{}
		for _, p := range r.shards[1].tree.Pieces(nil) {
			pieces[p.Segment] = true
		}
		if err := r.s.RemoveRaft(&r.ctx, 9, &r.out); err != nil {
			t.Fatal(err)
		}
		r.take()
		r.shards = r.shards[:1]
		if r.s.shardOf(9) >= 0 || r.s.raft.Reusable(9) {
			t.Fatalf("after the removal: hosted %v, owner reusable %v", r.s.shardOf(9) >= 0, r.s.raft.Reusable(9))
		}
		if after {
			for names9() || r.s.checkpointing {
				r.write(r.shards[0], 4, 4000)
				r.settle()
			}
			for i := 0; len(pieces) > 0; i++ {
				if i == 3000 {
					t.Fatalf("segments %v holding the removed shard's pieces were never freed", pieces)
				}
				r.write(r.shards[0], 1+int(rnd.Below(8)), 1000+int(rnd.Below(7000)))
				r.step()
				for seg := range pieces {
					if u, _ := r.s.log.Usage(seg); u.State == disklog.SegmentFree {
						delete(pieces, seg)
					}
				}
			}
		}
		r.crash(rnd)
		for i := 0; !r.s.raft.Reusable(9); i++ {
			if i == 2000 {
				t.Fatalf("after %v: the removed shard's owner never became reusable", after)
			}
			r.write(r.shards[0], 4, 4000)
			r.step()
		}
		r.settle()
		k := newKVShard(t, 9, r.maxPiece)
		r.s.AddRaft(9, k.st, k)
		r.shards = append(r.shards, k)
		for range 3 {
			r.write(k, 1, 1000)
		}
		r.settle()
		r.crash(rnd)
		k = r.shards[1]
		if last, _ := k.st.LastIndex(); k.applied != 3 || last != 3 {
			t.Fatalf("after %v: the new shard under the removed one's owner restarted at applied %d with entries to %d, want 3", after, k.applied, last)
		}
	}
}

// A removed shard's tree pieces stay live until a checkpoint begun after the removal ends, since
// until then the newest manifest recovery may load names them: their segments keep every live
// block, and a crash at the last step before that checkpoint ends restarts the shard, added again
// as a driver that learns its deletion from the replay would, with all it had applied.
func TestARemovedShardsPiecesStayLiveUntilAManifestLeavesItOut(t *testing.T) {
	// run removes the shard and steps until the checkpoint after it ends, crashing instead at
	// step crashAt, and returns the steps it took.
	cfg := raftConfig()
	cfg.Log.MaxReplayBytes = 2 * uint64(raftGeometry.SegmentBlocks) * core.BlockSize
	run := func(crashAt int) int {
		r := newRaftRig(t, cfg, raftGeometry, 7, 9)
		rnd := core.NewRand(5)
		for range 300 {
			r.write(r.shards[rnd.Below(2)], 1+int(rnd.Below(8)), 1000+int(rnd.Below(7000)))
			for range rnd.Below(6) {
				r.step()
			}
		}
		r.settle()
		removed := r.shards[1]
		live := map[uint32]uint32{}
		for _, p := range removed.tree.Pieces(nil) {
			u, _ := r.s.log.Usage(p.Segment)
			live[p.Segment] = u.Live
		}
		if err := r.s.RemoveRaft(&r.ctx, 9, &r.out); err != nil {
			t.Fatal(err)
		}
		r.take()
		r.shards = r.shards[:1]
		began, n := false, 0
		for ; !began || r.s.checkpointing; n++ {
			if n == crashAt {
				r.shards = append(r.shards, removed)
				r.crash(rnd)
				return n
			}
			for seg, was := range live {
				if u, _ := r.s.log.Usage(seg); u.Live < was || u.State == disklog.SegmentFree {
					t.Fatalf("step %d: segment %d holding the removed shard's pieces fell to %d live blocks from %d before a manifest left it out", n, seg, u.Live, was)
				}
			}
			r.write(r.shards[0], 4, 4000)
			r.step()
			began = began || r.s.checkpointing
		}
		return n
	}
	run(run(-1) - 1)
}

// A shard on the round driver removed part way through its tree's flush under a checkpoint keeps
// its pieces live through that checkpoint and the next, begun after the removal, whose manifest is
// the first to leave the shard out: that one reports dead its runs' pieces and those of the flush,
// written before the removal or after, and once a segment header names its manifest the log holds
// them no more. The first due checkpoint that wrote its runs begins with nothing durable.
func TestARemovedRemoteShardsPiecesDieOnceAManifestLeavesItOut(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	r.s.AddRemote(9, 2, 4, disklog.Replica{})
	r.remotePiece = fill(core.BlockSize, 9)
	for i := range 2 {
		r.s.RemoteFull()
		r.chunkWrite(chunk(1), fill(core.BlockSize, byte(i)))
		r.settle()
	}
	runs := r.s.raft.RemoteIndexes(nil, r.s.log.DurableLSN())[0].Runs
	if len(runs) != 2 {
		t.Fatalf("two due checkpoints left the shard on the round driver runs %v", runs)
	}
	busy := func(n int, why string) {
		if n == settleSteps {
			t.Fatal(why)
		}
		r.write(r.shards[0], 4, 4000)
		r.step()
	}
	r.s.RemoteFull()
	for n := 0; !r.s.raft.Flushing() || r.remoteSent < 2; n++ {
		busy(n, "the shard on the round driver never had a piece durable under a due checkpoint")
	}
	r.s.RemoveRemote(9, 0)
	manifest, ended := r.s.log.Manifest(), 0
	var dead []disklog.BlobRef
	for n := 0; ended < 2; n++ {
		busy(n, "the checkpoints running at the removal and after never ended")
		if m := r.s.log.Manifest(); m != manifest {
			manifest, ended = m, ended+1
		}
		if ended == 1 && r.s.checkpointing {
			dead = slices.Clone(r.s.removedPieces)
		}
	}
	if len(dead) != 3*2 || !slices.Contains(dead, runs[0]) || !slices.Contains(dead, runs[1]) {
		t.Fatalf("the checkpoint begun after the removal will report dead %v, want the two pieces of each of runs %v and of the flush", dead, runs)
	}
	for n := 0; r.s.log.NamedLSN() < manifest.LSN; n++ {
		busy(n, "no segment header named the manifest that left the removed shard out")
	}
	for _, p := range dead {
		if err := r.s.log.PiecesDead([]disklog.BlobRef{p}); !errors.Is(err, disklog.ErrMalformed) {
			t.Fatalf("the log still holds the removed shard's piece %v once a segment header names the manifest that left it out", p)
		}
	}
}

// RemoveRaft refuses an owner the store does not host, or one it is already removing.
func TestRemoveRaftRefusesAnOwnerNotHosted(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	if err := r.s.RemoveRaft(&r.ctx, 9, &r.out); !errors.Is(err, ErrNotHosted) {
		t.Fatalf("removing an owner never hosted: %v", err)
	}
	if err := r.s.RemoveRaft(&r.ctx, 7, &r.out); err != nil {
		t.Fatal(err)
	}
	if err := r.s.RemoveRaft(&r.ctx, 7, &r.out); !errors.Is(err, ErrNotHosted) {
		t.Fatalf("removing an owner twice: %v", err)
	}
	r.take()
}
