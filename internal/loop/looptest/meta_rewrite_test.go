package looptest

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Two followers on a disk each hold entries their groups have not committed, as while the groups lack a
// majority, and what each holds comes to about max_replay_bytes. After a checkpoint a follower writes
// again what its log keeps, if an older manifest's base passed it. That may not make the next checkpoint
// due, after which the other writes, and so on without end: with nothing asked of it, the disk rests.
func TestFollowersWithUncommittedTailsLetTheDiskRest(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 32 << 10
	sh := (&metaShards{t: t, cfg: cfg, on: []int{0, 1}, trio: true}).format()
	sh.r.Settle()
	log := sh.r.S.Log()
	from, manifest, checkpoints, at, rests := log.DurableLSN(), log.Manifest().LSN, 0, uint64(1), true
	for ; at < 200 && rests; at++ {
		for _, i := range sh.on {
			m := raftpb.Message{Type: raftpb.MsgApp, From: 2, To: 1, Term: 2, LogTerm: min(at, 2), Index: at, Commit: 1,
				Entries: []raftpb.Entry{{Term: 2, Index: at + 1, Data: make([]byte, 180)}}}
			sh.loops[i].Inbox().Post(&core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: sh.node, Loop: 2}, Msg: raftFrom(t, m, sh.reps[i].group)})
		}
		rests = false
		for n := 0; n < 50_000 && !rests; n++ {
			rests = !sh.s.Step()
			if m := log.Manifest().LSN; m != manifest {
				manifest, checkpoints = m, checkpoints+1
			}
		}
	}
	t.Logf("%d checkpoints, %d records, %d segments free", checkpoints, log.DurableLSN()-from, log.FreeSegments())
	if !rests {
		t.Fatalf("the disk never rests once each follower holds %d entries not committed", at-1)
	}
}
