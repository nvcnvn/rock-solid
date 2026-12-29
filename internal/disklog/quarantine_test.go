package disklog_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// usedSegments reads every segment header and returns the segments of this log, and the
// newest manifest they name.
func (h *harness) usedSegments() ([]uint32, disklog.ManifestPos) {
	var used []uint32
	var newest disklog.ManifestPos
	for s := uint32(1); s < h.geo.SegmentCount; s++ {
		sh, err := disklog.DecodeSegmentHeader(h.read(h.geo.LBA(s, 0), 1))
		if err == nil && sh.LogID == h.logID && sh.Index == s {
			used = append(used, s)
			if sh.Manifest.LSN > newest.LSN {
				newest = sh.Manifest
			}
		}
	}
	return used, newest
}

func TestQuarantinedSegmentsAreNeverReused(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := core.NewRand(sim.Salted(seed))
		cfg := testConfig(4)
		cfg.MaxReplayBytes = 40 * core.BlockSize
		h := formatted(t, 4096*core.BlockSize, cfg)
		n := newNode(h, 0)
		lastLSN := map[uint32]uint64{}
		firstLSN := map[uint32]uint64{}
		h.onEvent = func(ev disklog.Event) {
			n.onEvent(ev)
			if ev.Kind == disklog.Durable {
				lastLSN[ev.Segment] = ev.LSN
				if _, ok := firstLSN[ev.Segment]; !ok {
					firstLSN[ev.Segment] = ev.LSN
				}
			}
		}
		for i := range 300 {
			h.submit(disklog.Hot, h.chunkWrite(uint32(r.Below(16)), 0, uint16(r.Range(1, 2)), uint64(i+1)))
			for {
				h.run()
				if !n.step() {
					break
				}
			}
		}
		used, named := h.usedSegments()
		replayLSN := h.readManifestAt(named).Indexes[0].ReplayLSN
		var old []uint32
		for _, s := range used {
			if lastLSN[s] <= replayLSN {
				old = append(old, s)
			}
		}
		r.Shuffle(len(old), func(i, j int) { old[i], old[j] = old[j], old[i] })
		damaged := slices.Sorted(slices.Values(old[:3]))
		saved := map[uint32][]byte{}
		for _, s := range damaged {
			disklogtest.RotHeader(h.disk, h.geo.LBA(s, 0), int(r.Below(52)), 1<<r.Below(8))
			saved[s] = h.read(h.geo.LBA(s, 0), uint64(h.geo.SegmentBlocks))
		}
		freeSeg := h.geo.SegmentCount - 1
		disklogtest.RotHeader(h.disk, h.geo.LBA(freeSeg, 0), int(r.Below(52)), 1<<r.Below(8))
		h.ioRand = r.Fork()

		res := h.reopen()
		if !slices.Equal(res.quarantined, damaged) {
			t.Fatalf("seed %d: quarantined %v, want %v", seed, res.quarantined, damaged)
		}
		want := int(h.geo.SegmentCount) - 1 - len(used)
		if s := h.log.Lanes(nil)[0].Segment; !slices.Contains(used, s) {
			want-- // The lanes were full, and the start's own record opened it.
		}
		if free := disklog.FreeSegments(h.log); free != want {
			t.Fatalf("seed %d: %d segments free, want %d", seed, free, want)
		}
		h.wantModel("open", res.index, n.live)
		n.live = res.index
		h.onEvent = n.onEvent
		noSpace := false
		for i := 0; !noSpace; i++ {
			h.submit(disklog.Hot, h.chunkWrite(uint32(r.Below(16)), 0, 2, uint64(1000+i)))
			for {
				h.run()
				if !n.step() {
					break
				}
			}
			for _, ev := range h.eventsOf(disklog.Failed) {
				noSpace = noSpace || errors.Is(ev.Err, disklog.ErrNoSpace)
			}
		}
		if err := h.allAnswered(n); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for _, s := range damaged {
			if !bytes.Equal(h.read(h.geo.LBA(s, 0), uint64(h.geo.SegmentBlocks)), saved[s]) {
				t.Fatalf("seed %d: quarantined segment %d was written", seed, s)
			}
		}
		if sh, err := disklog.DecodeSegmentHeader(h.read(h.geo.LBA(freeSeg, 0), 1)); err != nil || sh.LogID != testLogID {
			t.Fatalf("seed %d: the free segment with a damaged header was never reused: %+v, %v", seed, sh, err)
		}
		res = h.reopen()
		h.wantModel("after filling", res.index, n.live)
		h.readBack(res.index)
		minLSN := firstLSN[damaged[0]]
		for _, s := range damaged {
			minLSN = min(minLSN, firstLSN[s])
		}
		wantCorrupt(t, h.recover(disklog.ModeRebuild), minLSN)
	})
}

// readManifestAt reads the manifest whose last piece sits at pos.
func (h *harness) readManifestAt(pos disklog.ManifestPos) disklog.Manifest {
	h.t.Helper()
	return h.readManifest(disklog.Event{LSN: pos.LSN, Segment: pos.Segment, Block: pos.Block, LBA: h.geo.LBA(pos.Segment, pos.Block)})
}

func TestQuarantineReplayThroughADamagedSegmentIsCorruption(t *testing.T) {
	oneBlockWrites := func(h *harness, n int) {
		for i := range n {
			h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
		}
	}
	t.Run("the first segment", func(t *testing.T) {
		h := formatted(t, 1<<16*core.BlockSize, testConfig(0))
		oneBlockWrites(h, 60)
		disklogtest.RotHeader(h.disk, h.geo.LBA(1, 0), 30, 1)
		wantCorrupt(t, h.recover(disklog.ModeOpen), 1)
	})
	t.Run("the newest segment with several records", func(t *testing.T) {
		h := formatted(t, 1<<16*core.BlockSize, testConfig(0))
		oneBlockWrites(h, 60)
		last := h.eventsOf(disklog.Durable)[59]
		first := slices.IndexFunc(h.eventsOf(disklog.Durable), func(ev disklog.Event) bool { return ev.Segment == last.Segment })
		disklogtest.RotHeader(h.disk, h.geo.LBA(last.Segment, 0), 30, 1)
		wantCorrupt(t, h.recover(disklog.ModeOpen), uint64(first+1))
	})
	t.Run("the newest segment with one record", func(t *testing.T) {
		h := formatted(t, 1<<16*core.BlockSize, testConfig(0))
		oneBlockWrites(h, 64)
		durable := h.eventsOf(disklog.Durable)
		last := durable[63]
		if durable[62].Segment == last.Segment || last.Block != 1 {
			t.Fatalf("record 64 at segment %d block %d does not open a segment", last.Segment, last.Block)
		}
		disklogtest.RotHeader(h.disk, h.geo.LBA(last.Segment, 0), 30, 1)
		segment := h.read(h.geo.LBA(last.Segment, 0), uint64(h.geo.SegmentBlocks))
		wantCorrupt(t, h.recover(disklog.ModeOpen), 64)
		if !bytes.Equal(h.read(h.geo.LBA(last.Segment, 0), uint64(h.geo.SegmentBlocks)), segment) {
			t.Fatal("recovery wrote into the damaged segment")
		}
	})
}

// A freed quarantined segment stays closed until a named manifest lists it free: no lane opens it
// before, so a crash in between, which recovers it quarantined from the older manifest, loses no
// record; once named, a lane opens it, and its records replay after a crash.
func TestAFreedQuarantinedSegmentOpensOnlyOnceAManifestListsItFree(t *testing.T) {
	h, n, _, _ := usedLog(t)
	q := uint32(1)
	for ; q < h.geo.SegmentCount && !h.log.Cleanable(q); q++ {
	}
	if err := h.log.Quarantine(q); err != nil {
		t.Fatal(err)
	}
	i := 0
	for ; ; i++ {
		pos := h.named()
		if !pos.IsNone() && slices.ContainsFunc(h.readManifestAt(pos).Segments, func(u disklog.SegmentUsage) bool { return u.Segment == q && u.State == disklog.SegmentQuarantined }) {
			break
		}
		h.submit(disklog.Hot, h.chunkWrite(uint32(100+i%16), 0, 1, uint64(1000+i)))
		for {
			h.run()
			if !n.step() {
				break
			}
		}
	}
	u, _ := h.log.Usage(q)
	if err := h.log.AddLive(q, -int(u.Live)); err != nil {
		t.Fatal(err)
	}
	if err := h.log.Free(&h.ctx, q, &h.out); err != nil {
		t.Fatal(err)
	}
	inQ := 0
	h.onEvent = func(ev disklog.Event) {
		n.onEvent(ev)
		if ev.Kind == disklog.Durable && ev.Segment == q {
			inQ++
		}
	}
	for end := i + 300; i < end; i++ {
		h.submit(disklog.Hot, h.chunkWrite(uint32(100+i%16), 0, 1, uint64(1000+i)))
		h.run()
	}
	if inQ > 0 {
		t.Fatalf("a lane opened freed quarantined segment %d before a manifest listing it free was named", q)
	}
	want := h.acked()
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < want {
		t.Fatalf("recovery %v, durable %d; want %d", res.err, res.durable, want)
	}
	if u, _ := h.log.Usage(q); u.State != disklog.SegmentQuarantined {
		t.Fatalf("segment %d is %v after the restart; want quarantined, as the named manifest lists it", q, u.State)
	}
	u, _ = h.log.Usage(q)
	if err := h.log.AddLive(q, -int(u.Live)); err != nil {
		t.Fatal(err)
	}
	if err := h.log.Free(&h.ctx, q, &h.out); err != nil {
		t.Fatal(err)
	}
	for ; inQ < 3 && i < 8000; i++ {
		h.submit(disklog.Hot, h.chunkWrite(uint32(100+i%16), 0, 1, uint64(1000+i)))
		for {
			h.run()
			if !n.step() {
				break
			}
		}
	}
	if inQ < 3 {
		t.Fatalf("no lane opened segment %d once a manifest listing it free was named", q)
	}
	want = h.acked()
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < want {
		t.Fatalf("second restart: recovery %v, durable %d; want %d", res.err, res.durable, want)
	}
}
