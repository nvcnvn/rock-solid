package looptest

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A disk whose reserve holds no whole checkpoint fills with live data, no fault planted, and writes and
// Txns go on coming, all refused. A checkpoint that fails for room is then begun again at most once for
// each round that became durable, however many calls the store gets.
func TestADiskFullOfLiveDataBeginsNoCheckpointWithoutADurableRound(t *testing.T) {
	cfg := smallSegments()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	cfg.Log.Reserve, cfg.NoSizeCheck = 1, true
	sh := newMetaShards(t, cfg, 1)
	sh.tick()
	log := sh.r.S.Log()
	failed, begun, at := 0, 0, uint64(0)
	sh.r.Mail = func(m *raftshard.Mail) {
		switch m.Kind {
		case raftshard.MailFlush:
			if d := log.DurableLSN(); d != at {
				begun, at = 0, d
			}
			if begun++; begun > 1 {
				t.Fatalf("checkpoint begun %d times at durable LSN %d, %d segments free", begun, at, log.FreeSegments())
			}
		case raftshard.MailFlushFailed:
			failed++
		}
		sh.mail(m)
	}
	const size = 32 << 10
	refused := 0
	for n := uint64(0); refused < 3000; n++ {
		off := n * size
		id := sh.r.Write(storetest.Chunk(uint32(100+off/core.ChunkSize)), uint32(off%core.ChunkSize), storetest.Fill(size, 7), 0)
		// Started again in place after a failed round, the replica leads no more, as no clock runs here.
		if n%8 == 0 && sh.reps[1].a.Shard().Raft().Leader() == 1 {
			sh.propose(1, 1, 600)
		}
		sh.r.Settle()
		switch reply, _ := sh.r.Reply(id); {
		case errors.Is(reply.Err, disklog.ErrNoSpace):
			refused++
		case reply.Err != nil:
			t.Fatalf("write %d: %v", n, reply.Err)
		}
	}
	if failed == 0 || log.FreeSegments() != 0 {
		t.Fatalf("%d checkpoints failed, %d segments free: the disk never was full", failed, log.FreeSegments())
	}
	t.Logf("%d checkpoints failed over %d refused writes", failed, refused)
}
