package looptest

import (
	"errors"
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A MetaStore replica on the device loop proposing a Txn with each chunk write that fills its
// disk's log has a round failed when the store's stall finds no victim. The failure reaches the
// replica, which answers each Txn it held dropped and starts again from its storage and state, as
// a process restart restores it: it neither waits on its failed round for good nor stops with its
// replay LSN pinning the replay floor (stack117 review F1).
func TestAMetaShardWhoseRoundFailsForRoomStartsAgain(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log = disklog.DefaultConfig().ScaledTo(storetest.DiskBytes)
	cfg.Log.Check = true
	sh := newMetaShards(t, cfg, 1)
	sh.tick()
	sh.propose(1, 4, 600)
	rep := sh.reps[1]
	before := rep.a.Shard()
	data := storetest.Fill(32<<10, 7)
	per := core.ChunkSize / len(data)
	for n := 0; !dropped(rep); n++ {
		if n == 2*int(storetest.DiskBytes)/len(data) {
			t.Fatalf("no round of the replica failed for room; %d of %d Txns answered", len(rep.answers), len(rep.keys))
		}
		rep.next++
		rep.keys[rep.next] = []byte(fmt.Sprintf("\x01k%06d", rep.next))
		rep.pending = append(rep.pending, rep.next)
		sh.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer, IO: 600})
		id := sh.r.Write(storetest.Chunk(uint32(100+n/per)), uint32(n%per*len(data)), data, 0)
		sh.r.Settle()
		if reply, _ := sh.r.Reply(id); reply.Err != nil && !errors.Is(reply.Err, disklog.ErrNoSpace) {
			t.Fatalf("write %d: %v", n, reply.Err)
		}
		if waiting := len(rep.keys) - len(rep.answers) - len(rep.refused); waiting > 8 {
			t.Fatalf("%d Txns wait unanswered; the replica's round is in flight %v, its error %v", waiting, rep.a.Shard().Raft().Flushing(), rep.a.Err())
		}
	}
	if waiting := len(rep.keys) - len(rep.answers) - len(rep.refused); waiting > 0 {
		t.Fatalf("%d Txns wait unanswered once a round failed", waiting)
	}
	if err := rep.a.Err(); err != nil {
		t.Fatalf("the replica stopped with %v", err)
	}
	if rep.a.Shard() == before || rep.a.Shard().Raft().Flushing() {
		t.Fatal("the replica did not start again with no round in flight")
	}
}

func dropped(rep *metaRep) bool {
	for _, err := range rep.answers {
		if errors.Is(err, raft.ErrProposalDropped) {
			return true
		}
	}
	return false
}
