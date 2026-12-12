package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type oldLog struct {
	h     *harness
	n     *node
	r     *core.Rand
	seg   uint32
	named disklog.ManifestPos
}

// newOldLog fills a log past a few checkpoints and picks a used segment all of whose records lie
// before the named manifest's replay point, one the cleaner may take when cleanable is set.
func newOldLog(t *testing.T, cleanable bool) oldLog {
	r := core.NewRand(1)
	cfg := testConfig(4)
	cfg.MaxReplayBytes = 40 * core.BlockSize
	h := formatted(t, 4096*core.BlockSize, cfg)
	n := newNode(h, 0)
	lastLSN := map[uint32]uint64{}
	h.onEvent = func(ev disklog.Event) {
		n.onEvent(ev)
		if ev.Kind == disklog.Durable {
			lastLSN[ev.Segment] = ev.LSN
		}
	}
	for i := range 300 {
		h.submit(disklog.Hot, h.chunkWrite(uint32(r.Below(16)), 0, uint16(r.Range(1, 2)), uint64(i+1)))
		n.drive()
	}
	used, named := h.usedSegments()
	replayLSN := h.readManifestAt(named).Indexes[0].ReplayLSN
	for _, s := range used {
		if lastLSN[s] <= replayLSN && (!cleanable || h.log.Cleanable(s)) {
			return oldLog{h: h, n: n, r: r, seg: s, named: named}
		}
	}
	t.Fatal("no segment wholly before the replay point")
	return oldLog{}
}

func (n *node) drive() {
	for {
		n.h.run()
		if !n.step() {
			return
		}
	}
}

// A log segment whose records all lie before the replay point, and whose header then fails its
// read, is quarantined as a damaged one is (TestQuarantinedSegmentsAreNeverReused), and the store
// opens.
func TestAnOldSegmentWithAnUnreadableHeaderIsQuarantined(t *testing.T) {
	o := newOldLog(t, false)
	o.h.disk.StickyBad(o.h.geo.LBA(o.seg, 0), o.h.geo.LBA(o.seg, 0), sim.FailIO)
	if res := o.h.reopen(); !slices.Contains(res.quarantined, o.seg) {
		t.Fatalf("segment %d not quarantined: %v", o.seg, res.quarantined)
	}
}

// With its block 1 unreadable too, the segment's first record may lie there: the table listing the
// segment used proves nothing (TestBothHeadBlocksOfASegmentReopenedSinceTheManifest), so recovery
// fails naming block 1 (phase-6 "An old log segment with both head blocks bad opens").
func TestAnOldSegmentWithBothHeadBlocksUnreadableFailsOnBlock1(t *testing.T) {
	o := newOldLog(t, false)
	o.h.disk.StickyBad(o.h.geo.LBA(o.seg, 0), o.h.geo.LBA(o.seg, 1), sim.FailIO)
	res := o.h.recover(disklog.ModeOpen)
	if ue := (*disklog.UnreadError)(nil); !errors.As(res.err, &ue) || ue.Rule != disklog.RuleHeadBlocks || ue.LBA != o.h.geo.LBA(o.seg, 1) {
		t.Fatalf("segment %d with blocks 0 and 1 unreadable: %v", o.seg, res.err)
	}
}

// A segment the named manifest quarantines is opened again only once a named manifest lists it
// free, so its block 1 failing beside block 0 hides nothing replay needs.
func TestAQuarantinedSegmentWithBothHeadBlocksUnreadableOpens(t *testing.T) {
	o := newOldLog(t, false)
	h := o.h
	h.disk.StickyBad(h.geo.LBA(o.seg, 0), h.geo.LBA(o.seg, 0), sim.FailIO)
	res := h.reopen()
	o.n.live = res.index
	h.onEvent = o.n.onEvent
	named := h.log.NamedLSN()
	for i := 0; h.log.NamedLSN() == named; i++ {
		if i == 2000 {
			t.Fatal("no newer manifest was named")
		}
		h.submit(disklog.Hot, h.chunkWrite(uint32(o.r.Below(16)), 0, 1, uint64(1000+i)))
		o.n.drive()
	}
	_, pos := h.usedSegments()
	if m := h.readManifestAt(pos); !slices.ContainsFunc(m.Segments, func(u disklog.SegmentUsage) bool {
		return u.Segment == o.seg && u.State == disklog.SegmentQuarantined
	}) {
		t.Fatalf("the named manifest does not quarantine segment %d", o.seg)
	}
	h.disk.StickyBad(h.geo.LBA(o.seg, 1), h.geo.LBA(o.seg, 1), sim.FailIO)
	if res := h.reopen(); !slices.Contains(res.quarantined, o.seg) {
		t.Fatalf("segment %d not quarantined: %v", o.seg, res.quarantined)
	}
}

// Review blocker B1 of headblocks: Free lets a lane open a cleaned segment again at once, before any manifest
// lists it free. The loaded manifest then still lists it used with its newest record before the
// replay point, while block 1 holds an acknowledged record past it. With blocks 0 and 1 unreadable,
// recovery must not end the log before that record without a failure.
func TestBothHeadBlocksOfASegmentReopenedSinceTheManifest(t *testing.T) {
	o := newOldLog(t, true)
	h, old := o.h, o.seg
	if u, _ := h.log.Usage(old); u.Live > 0 {
		if err := h.log.AddLive(old, -int(u.Live)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.log.Free(&h.ctx, old, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	var acked disklog.Event
	for i := 300; i < 2000; i++ {
		tk := h.submit(disklog.Hot, h.chunkWrite(uint32(o.r.Below(16)), 0, 1, uint64(i+1)))
		h.run()
		if ev := h.durableOf(tk); ev.Segment == old {
			acked = ev
			break
		}
	}
	if acked.Segment != old {
		t.Fatalf("segment %d never opened again", old)
	}
	if h.log.NamedLSN() != o.named.LSN {
		t.Fatalf("a newer manifest was named: %d, was %d", h.log.NamedLSN(), o.named.LSN)
	}
	h.disk.StickyBad(h.geo.LBA(old, 0), h.geo.LBA(old, 1), sim.FailIO)
	res := h.recover(disklog.ModeOpen)
	if res.err == nil && res.durable < acked.LSN {
		t.Fatalf("opened with the log ending at %d, quarantined %v: acknowledged LSN %d in segment %d lost unseen", res.durable, res.quarantined, acked.LSN, old)
	}
}
