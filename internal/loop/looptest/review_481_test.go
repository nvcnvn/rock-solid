package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// review: #481 with a metadata replica on the disk's own loop, where a node runs them. The disk has
// no free segment and a checkpoint is due. Two chunk writes overlap. The first is durable, and the
// second, which still fits in the open segment, waits for the pass that hears so to end. The store
// begins the checkpoint, which fails for room in the same call. The replica was asked for its part
// and replies, so the loop calls the store again before the pass ends (loop.Log.drain), which begins
// the next one, without end. The checkpoints begun in one pass are counted, so the test ends by count
// and not by time.
func TestReviewAFailedCheckpointIsBegunOnceInAPass(t *testing.T) {
	endless, failed, runs := 0, 0, 0
	for before := range 24 {
		cfg := smallSegments()
		cfg.Log.MaxReplayBytes = 16 * core.BlockSize
		f := &metaFollower{(&metaShards{t: t, cfg: cfg, on: []int{1}, trio: true}).format(), 1}
		f.r.Settle()
		log, asks := f.r.S.Log(), 0
		type endlessPass struct{}
		f.r.Mail = func(m *raftshard.Mail) {
			switch m.Kind {
			case raftshard.MailFlush:
				if asks++; asks == 50 {
					t.Errorf("after %d writes: %d checkpoints begun in one pass, %d items still queued, %d rounds in flight, the log stalled %v",
						before, asks, log.Queued(), log.InFlight(), log.Stalled())
					panic(endlessPass{})
				}
			case raftshard.MailFlushFailed:
				failed++
			}
			f.mail(m)
		}
		func() {
			defer func() {
				switch p := recover(); p.(type) {
				case nil:
				case endlessPass:
					endless++
				default:
					panic(p)
				}
			}()
			for range before {
				f.write()
			}
			runs++
			log.SetNoRoom(true)
			for range 6 {
				for c := range uint32(2) {
					f.r.Write(storetest.Chunk(1+c), 0, storetest.Fill(core.BlockSize, 9), 0)
				}
				asks = 0
				for f.s.Step() {
					asks = 0
				}
			}
		}()
	}
	t.Logf("%d of %d runs had a pass that does not end; %d flushes failed", endless, runs, failed)
	if failed == 0 {
		t.Error("no checkpoint failed")
	}
}
