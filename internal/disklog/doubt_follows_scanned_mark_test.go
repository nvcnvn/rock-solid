package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Rounds L and L+1 go out together in two lanes (commit_depth 2), and L's first data block does not land. The
// restart drops both, L torn and L+1 within commit_depth after it, and marks both in doubt, but the power goes once
// L's mark has landed and before L+1's. L's segment header is then lost, so the next start finds L's mark only by
// reading that segment in full: L+1 must still be in doubt, as with the header intact, whether L opened the segment
// (its mark at block 1, read before replay) or followed a round a checkpoint passed there (found after replay).
func TestARecordWithinCommitDepthAfterAMarkUnderALostHeaderIsInDoubt(t *testing.T) {
	for _, c := range []struct {
		name         string
		behind, lost bool
	}{{"block 1, header intact", false, false}, {"block 1, header lost", false, true}, {"past block 1, header lost", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 4096, 8, cfg)
			h.submit(disklog.Cold, h.write(3, 1, 3))
			h.run()
			lLane, l1Lane := disklog.Hot, disklog.Cold
			if c.behind {
				h.checkpointRuns(nil, 0)
				h.nameManifest()
				lLane, l1Lane = disklog.Cold, disklog.Hot
			}
			n := len(h.pending)
			h.submit(lLane, h.write(1, 2, 1))
			lHeader := firstWrite(h, n)
			n = len(h.pending)
			h.submit(l1Lane, h.write(2, 1, 2))
			l1Header := firstWrite(h, n)
			lSeg, lBlock := uint32(lHeader)/h.geo.SegmentBlocks, uint32(lHeader)%h.geo.SegmentBlocks
			if (lBlock == 1) == c.behind || uint32(l1Header)/h.geo.SegmentBlocks == lSeg {
				t.Fatalf("L's header at block %d of segment %d, L+1's at LBA %d", lBlock, lSeg, l1Header)
			}
			lbas := pendingWriteLBAs(h, lHeader+1)
			h.stepWrites()
			h.crashLanding(lbas...)
			l1 := h.read(l1Header, 1)
			h.unbegun = true
			if res := h.reopen(); len(res.doubted) != 2 {
				t.Fatalf("first restart: %d writes in doubt, want 2: %+v", len(res.doubted), res.doubted)
			}
			for _, lba := range []core.LBA{lHeader, l1Header} {
				if m := h.read(lba, 1); string(m[:4]) != "RSRD" {
					t.Fatalf("block %d not marked: %q", lba, m[:4])
				}
			}
			h.disk.Put(l1Header, l1)
			h.unbegun = false
			if c.lost {
				h.disk.Put(h.geo.LBA(lSeg, 0), make([]byte, core.BlockSize))
			}
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if len(res.doubted) != 2 {
				t.Fatalf("opened at LSN %d with %d writes in doubt, want L's and L+1's: %+v", res.durable, len(res.doubted), res.doubted)
			}
			if m := h.read(l1Header, 1); string(m[:4]) != "RSRD" {
				t.Fatalf("L+1's header holds %q after the start, not its doubt mark", m[:4])
			}
		})
	}
}

// firstWrite is the header LBA of the first write pending from index from on.
func firstWrite(h *harness, from int) core.LBA {
	h.t.Helper()
	for _, p := range h.pending[from:] {
		if p.act.Kind == core.ActDiskWrite {
			if uint32(p.act.LBA)%h.geo.SegmentBlocks == 0 {
				return p.act.LBA + 1
			}
			return p.act.LBA
		}
	}
	h.t.Fatal("no write pending")
	return 0
}

func pendingWriteLBAs(h *harness, skip ...core.LBA) []core.LBA {
	var lbas []core.LBA
	for _, p := range h.pending {
		if p.act.Kind == core.ActDiskWrite {
			for b := range p.act.Len / core.BlockSize {
				if lba := p.act.LBA + core.LBA(b); !slices.Contains(skip, lba) {
					lbas = append(lbas, lba)
				}
			}
		}
	}
	return lbas
}

// An earlier restart dropped and marked round L (hot, opening segment S at block 1), and the log went on from L in
// the cold lane with no checkpoint since: L' durable, then L+1', L+2', L+3' out together (commit_depth 3) with L+1”s
// header lost. L+2' lies within commit_depth after L's mark, L+3' beyond it but after L+2'. With S's header intact
// the lane passes L's mark and replay puts both in doubt; with it lost the scan finds the mark after replay, and
// the end of replay must put both in doubt too, L+3' as a record dropped after one in doubt.
// The restart is an older release's: the first record of one now goes behind the mark, in its lane, and settles it.
func TestARecordDroppedAfterOneInDoubtIsInDoubtBeyondCommitDepthOfAMarkUnderALostHeader(t *testing.T) {
	for _, c := range []struct{ lost, blob bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		lost := c.lost
		t.Run(fmt.Sprintf("header lost %v, L+2' a blob %v", c.lost, c.blob), func(t *testing.T) {
			cfg := older(testConfig(0))
			cfg.CommitDepth = 3
			h := slotHarness(t, 4096, 8, cfg)
			h.submit(disklog.Cold, h.write(3, 1, 3))
			h.run()
			n := len(h.pending)
			h.submit(disklog.Hot, h.write(1, 2, 1))
			lHeader := firstWrite(h, n)
			lSeg := uint32(lHeader) / h.geo.SegmentBlocks
			if lHeader%core.LBA(h.geo.SegmentBlocks) != 1 {
				t.Fatalf("L's header at LBA %d, want block 1", lHeader)
			}
			lbas := pendingWriteLBAs(h, lHeader+1)
			h.stepWrites()
			h.crashLanding(lbas...)
			if res := h.reopen(); len(res.doubted) != 1 {
				t.Fatalf("first restart: %d writes in doubt, want L's", len(res.doubted))
			}
			if m := h.read(lHeader, 1); string(m[:4]) != "RSRD" {
				t.Fatalf("L not marked: %q", m[:4])
			}
			h.submit(disklog.Cold, h.write(4, 1, 4))
			h.run()
			var headers []core.LBA
			for i, idx := range []uint32{5, 6, 7} {
				n := len(h.pending)
				it := h.write(idx, 1, uint64(10+i))
				if c.blob && i == 1 {
					it = h.blob(disklog.BlobRaftEntries, 7, 100, 2)
				}
				h.submit(disklog.Cold, it)
				headers = append(headers, firstWrite(h, n))
			}
			for _, x := range headers {
				if uint32(x)/h.geo.SegmentBlocks == lSeg {
					t.Fatalf("a cold round in L's segment %d: %v", lSeg, headers)
				}
			}
			lbas = pendingWriteLBAs(h, headers[0])
			h.stepWrites()
			h.crashLanding(lbas...)
			if lost {
				h.disk.Put(h.geo.LBA(lSeg, 0), make([]byte, core.BlockSize))
			}
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			t.Logf("durable %d, doubted %d: %+v", res.durable, len(res.doubted), res.doubted)
			if c.blob {
				if len(res.doubted) != 1 {
					t.Errorf("opened at LSN %d with %d writes in doubt, want L's alone: L+2', in doubt, holds no write to follow", res.durable, len(res.doubted))
				}
				if m := h.read(headers[2], 1); string(m[:4]) == "RSRD" {
					t.Errorf("L+3''s header is a doubt mark")
				}
				return
			}
			if len(res.doubted) != 3 {
				t.Errorf("opened at LSN %d with %d writes in doubt, want L's, L+2''s and L+3''s", res.durable, len(res.doubted))
			}
			for i, x := range headers[1:] {
				if m := h.read(x, 1); string(m[:4]) != "RSRD" {
					t.Errorf("L+%d''s header holds %q, not its doubt mark", i+2, m[:4])
				}
			}
		})
	}
}

// TestARecordWithinCommitDepthAfterAMarkUnderALostHeaderIsInDoubt's block-1 case, with the start that marks L+1 late
// cut before its flush, each write it issued landed whole, not at all, or torn: the next start must still report L
// and L+1 in doubt.
func TestAStartCutBeforeItsLateMarksLandKeepsTheDoubt(t *testing.T) {
	for fate := range 3 {
		t.Run(fmt.Sprintf("fate %d", fate), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 4096, 8, cfg)
			h.submit(disklog.Cold, h.write(3, 1, 3))
			h.run()
			n := len(h.pending)
			h.submit(disklog.Hot, h.write(1, 2, 1))
			lHeader := firstWrite(h, n)
			n = len(h.pending)
			h.submit(disklog.Cold, h.write(2, 1, 2))
			l1Header := firstWrite(h, n)
			lSeg := uint32(lHeader) / h.geo.SegmentBlocks
			lbas := pendingWriteLBAs(h, lHeader+1)
			h.stepWrites()
			h.crashLanding(lbas...)
			l1 := h.read(l1Header, 1)
			if res := h.reopen(); len(res.doubted) != 2 {
				t.Fatalf("first restart: %d writes in doubt, want 2", len(res.doubted))
			}
			h.disk.Put(l1Header, l1)
			h.disk.Put(h.geo.LBA(lSeg, 0), make([]byte, core.BlockSize))
			h.crashLanding()
			var written []core.LBA
			crashed := false
			res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
				if crashed {
					return false
				}
				switch a.Kind {
				case core.ActDiskWrite:
					written = append(written, a.LBA)
					return false
				case core.ActDiskFsync:
					if len(written) == 0 {
						return false
					}
				default:
					return false
				}
				crashed = true
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
					if !slices.Contains(written, lba) {
						return false
					}
					switch fate {
					case 0:
						return true
					case 1:
						return false
					}
					return s < 4
				})
				return true
			})
			if !crashed {
				t.Fatalf("second start issued no write before a flush")
			}
			t.Logf("second start wrote %v (L+1 at %d)", written, l1Header)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if len(res.doubted) != 2 {
				t.Fatalf("third start: %d writes in doubt, want L's and L+1's: %+v", len(res.doubted), res.doubted)
			}
			if m := h.read(l1Header, 1); string(m[:4]) != "RSRD" {
				t.Fatalf("L+1's header holds %q, not its doubt mark", m[:4])
			}
		})
	}
}
