package disklog_test

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

type look2 struct{ runs, stops, quiet, misreads, regress int }

// history: starts, writes, checkpoints, power cuts at any step landing any sectors. Then one start misreads the head of segment seg for `reads` reads, some use follows, a cut, a start.
func review2(t *testing.T, seed uint64, seg uint32, use, reads, blocks int, seen *look2) (err error) {
	r := core.NewRand(seed*7919 + 13)
	cfg := testConfig(0)
	cfg.CommitDepth = int(r.Range(1, 4))
	cfg.NoTrim = r.Chance(1, 2)
	h := slotHarness(t, core.BlocksPerChunk, 12, cfg)
	h.byLog = true
	acked, next, said := map[uint32]uint64{}, uint32(0), ""
	h.onEvent = func(ev disklog.Event) { if ev.Kind == disklog.Durable { said += fmt.Sprintf(" {%d at %d+%d, %d}", ev.LSN, ev.Segment, ev.Block, len(ev.Entries)) } }
	land := func(int, core.LBA, int) bool { return r.Chance(1, 2) }
	stream := func() disklog.Stream { return []disklog.Stream{disklog.Hot, disklog.Cold}[r.Below(2)] }
	put := func(s disklog.Stream) {
		next++
		h.put(s, h.chunkWrite(next, 0, 1, uint64(next)))
		if h.log.Err() == nil {
			acked[next] = h.log.DurableLSN()
			said += fmt.Sprintf(" put%d@%d", next, acked[next])
		}
	}
	starts := int(r.Range(2, 7))
	for n := range starts {
		for range r.Below(3) {
			switch {
			case r.Chance(1, 8):
				h.run()
				h.checkpointAll()
				said += " cp"
			case r.Chance(1, 3):
				h.lookOne()
			case r.Chance(1, 2):
				put(stream())
			default:
				next++
				h.submit(stream(), h.chunkWrite(next, 0, uint16(r.Range(1, 3)), uint64(next)))
				said += fmt.Sprintf(" fly%d", next)
			}
			if e := h.log.Err(); e != nil {
				return fmt.Errorf("NOMISREAD stop: %w", e)
			}
		}
		h.disk.CrashSectors(land)
		left := r.Below(60)
		res := h.recoverCrashing(disklog.ModeOpen, func(core.Action) bool {
			if left--; left != 0 {
				return false
			}
			said += " cut"
			h.disk.CrashSectors(land)
			return true
		})
		said += fmt.Sprintf(" |start%d opened %d", n, res.opened)
		if res.err != nil || h.log.Err() != nil {
			return fmt.Errorf("NOMISREAD start: %v %v", res, h.log.Err())
		}
	}
	for range r.Below(3) {
		put(stream())
	}
	h.disk.CrashSectors(land)
	if h.disk.Durable(h.geo.LBA(seg, 1)) == nil {
		return nil
	}
	seen.runs++
	// the misread
	at, n := h.geo.LBA(seg, 0), 0
	h.wrong = map[core.LBA][]byte{}
	for b := range 3 {
		if blocks>>b&1 != 0 {
			h.wrong[at+core.LBA(b)] = make([]byte, core.BlockSize)
		}
	}
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= at+1 && at+1 < a.LBA+core.LBA(a.Len/core.BlockSize) {
			if n++; n > reads {
				clear(h.wrong)
			}
		}
		return core.DiskOK
	}
	res := h.recover(disklog.ModeOpen)
	h.failWhen = nil
	clear(h.wrong)
	if res.err != nil {
		return nil // refused: said
	}
	told := func(res *recovered, idx uint32) bool {
		for _, l := range append(append([]disklog.LostRecord{}, res.outranked...), res.lostRecords...) {
			if l.LSN == acked[idx] {
				return true
			}
			for _, e := range l.Entries {
				if e.Chunk == chunkOf(idx) {
					return true
				}
			}
		}
		return false
	}
	miss := map[uint32]bool{}
	for idx, lsn := range acked {
		if lsn > res.replayLSN && !res.holds(idx) && !told(res, idx) {
			miss[idx] = true
		}
	}
	if len(miss) > 0 {
		seen.misreads++
	}
	floor := res.replayLSN
	sub := func(s disklog.Stream, it disklog.Item) {
		if h.log.Err() == nil {
			_, _ = h.log.Submit(&h.ctx, s, it, &h.out)
			h.absorb()
		}
	}
	use1 := func() {
		if h.log.Err() != nil {
			return
		}
		switch use {
		case 0:
			h.run()
		case 1:
			h.checkpointAll()
		case 2:
			for range 3 {
				next++
				sub(stream(), h.chunkWrite(next, 0, 1, uint64(next)))
				h.run()
			}
		case 3: // writes faster than looks, cut in the middle
			next++
			sub(disklog.Hot, h.chunkWrite(next, 0, 1, uint64(next)))
			sub(disklog.Cold, h.chunkWrite(next, 0, 1, uint64(next)))
			for k := r.Below(8); k > 0 && len(h.pending) > 0; k-- {
				h.step(0)
			}
		case 4:
			if h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}) == nil {
				_ = h.log.EndCheckpoint(&h.ctx, &h.out)
				h.absorb()
				for k := r.Below(30); k > 0 && (len(h.pending) > 0 || len(h.looks) > 0); k-- {
					if len(h.pending) > 0 && r.Chance(2, 3) {
						h.step(0)
					} else {
						h.lookOne()
					}
				}
			}
		}
	}
	use1()
	stop := h.log.Err()
	var mis *disklog.MisreadError
	if errors.As(stop, &mis) {
		seen.stops++
		if len(miss) == 0 {
			seen.quiet++
		}
	} else if stop != nil {
		return fmt.Errorf("other stop %w", stop)
	}
	h.disk.CrashSectors(land)
	first := res
	for _, ev := range res.raw { said += fmt.Sprintf("\n  F %d at %d+%d", ev.LSN, ev.Segment, ev.Block) }
	was := h.log.DurableLSN()
	res = h.recover(disklog.ModeOpen)
	for _, ev := range res.raw { said += fmt.Sprintf("\n  T %d at %d+%d", ev.LSN, ev.Segment, ev.Block) }
	said += fmt.Sprintf("\n first %v opened %d\n newly durable %d\n then %v outranked %v doubts %v", first, first.opened, was, res, res.outranked, res.headerless)
	if res.err != nil {
		if stop == nil && len(miss) > 0 {
			seen.regress++
		}
		return fmt.Errorf("REFUSED after misread (stop %v, miss %v): %v [%s]", stop, miss, res.err, said)
	}
	for idx := range miss {
		if !res.holds(idx) && len(res.outranked)+len(res.lostRecords) == 0 {
			return fmt.Errorf("SILENT loss of %d@%d (floor %d, now %d, stop %v) [%s]", idx, acked[idx], floor, res.replayLSN, stop, said)
		}
	}
	return nil
}

func TestZZReview2(t *testing.T) {
	from, _ := strconv.Atoi(os.Getenv("R2FROM"))
	n, _ := strconv.Atoi(os.Getenv("R2N"))
	n = max(n, 1)
	for shard := range 8 {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			var seen look2
			kinds := map[string]int{}
			for seed := from + shard; seed < from+n; seed += 8 {
				for seg := uint32(1); seg < 6; seg++ {
					for use := range 5 {
						for _, blocks := range []int{2, 3} {
							err := review2(t, uint64(seed), seg, use, 1, blocks, &seen)
							if err == nil {
								continue
							}
							k := err.Error()[:9]
							if kinds[k]++; kinds[k] <= 3 || k == "NOMISREAD" || k == "SILENT lo" {
								t.Logf("seed %d seg %d use %d blocks %d: %v", seed, seg, use, blocks, err)
							}
							if k != "REFUSED a" {
								t.Fail()
							}
						}
					}
				}
			}
			t.Logf("SUM %+v %v", seen, kinds)
		})
	}
}
