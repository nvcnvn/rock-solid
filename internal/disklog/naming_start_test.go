package disklog_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// onlyName is a log cut off as a round opened a segment, whose header landed, the only one to name the newest checkpoint, and whose record did not.
// The checkpoint before that one replays a record of segment cold, which this one no longer needs.
type onlyName struct {
	*harness
	name       string
	checkpoint disklog.ManifestPos
	cold       uint32
	// slots is the version in the slot of each chunk that has one.
	slots map[uint32]uint64
}

// cutNaming cuts the log off. With slot, the segment held a chunk slot freed since the newest checkpoint's replay point; with full, it was the last
// free one outside the reserve.
func cutNaming(t *testing.T, cfg disklog.Config, slot, full bool) *onlyName {
	h := slotHarness(t, core.BlocksPerChunk, 12, cfg)
	h.byLog = true // The log may write an empty record later too.
	u := &onlyName{harness: h, slots: map[uint32]uint64{}, name: fmt.Sprintf("no TRIM %v, a slot segment before %v, disk full %v, a reserve of %d", cfg.NoTrim, slot, full, cfg.Reserve)}
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.checkpointAll()
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	u.cold = h.laneOpen("cold")
	for h.laneOpen("cold") == u.cold {
		h.put(disklog.Cold, h.chunkWrite(3, 0, 200, 3))
	}
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 4))
	for n := uint32(10); full && h.log.FreeSegments() > 1+cfg.Reserve; n++ {
		u.whole(n)
	}
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.log.DurableLSN()}}); err != nil {
		t.Fatal(err)
	}
	if slot {
		// Behind the checkpoint's base, so that replay finds the slot in use, and the segment after it opened again.
		h.put(disklog.Hot, h.whole(5, 5, chunkData(5, 5)))
		h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 6))
		u.freeSuperseded()
		h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 7))
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.log.NameNewest()
	u.checkpoint = h.log.Manifest()
	h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 8))
	h.stepWrites()
	h.crashLanding(h.geo.LBA(h.laneOpen("hot"), 0))
	return u
}

func (u *onlyName) whole(idx uint32) {
	u.put(disklog.Hot, u.harness.whole(idx, uint64(idx), chunkData(idx, uint64(idx))))
	u.slots[idx] = uint64(idx)
}

// freeSuperseded frees the slot of chunk 5, if it is still in use, which a later record rewrote.
func (u *onlyName) freeSuperseded() {
	u.t.Helper()
	for _, lba := range u.log.SlotsInUse(nil) {
		kept := false
		for idx, v := range u.slots {
			kept = kept || bytes.Equal(u.read(lba, core.BlocksPerChunk), chunkData(idx, v))
		}
		if kept {
			continue
		}
		if err := u.log.FreeSlot(lba, &u.out); err != nil {
			u.t.Fatal(err)
		}
		u.absorb()
	}
}

// named fails the test unless some segment header names the checkpoint, or a newer one, whichever unflushed writes a power cut now lets land.
func (u *onlyName) named(when string) {
	u.t.Helper()
	names := func(b []byte) bool {
		hd, err := disklog.DecodeSegmentHeader(b)
		return err == nil && hd.Manifest.LSN >= u.checkpoint.LSN
	}
	for s := uint32(1); s < u.geo.SegmentCount; s++ {
		if at := u.geo.LBA(s, 0); u.disk.Durable(at) != nil && names(u.disk.Durable(at)) && names(u.read(at, 1)) {
			return
		}
	}
	u.t.Fatalf("%s: %s, no header names the checkpoint at LSN %d any more", u.name, when, u.checkpoint.LSN)
}

// inUse reports whether a segment in use has a header that names the checkpoint.
func (u *onlyName) inUse() bool {
	for s := uint32(1); s < u.geo.SegmentCount; s++ {
		us, _ := u.log.Usage(s)
		if hd, err := disklog.DecodeSegmentHeader(u.read(u.geo.LBA(s, 0), 1)); err == nil && us.State == disklog.SegmentUsed && hd.Manifest.LSN >= u.checkpoint.LSN {
			return true
		}
	}
	return false
}

func (u *onlyName) runNamed(when string) {
	u.t.Helper()
	for len(u.pending) > 0 || u.reread() {
		u.step(0)
		u.named(when)
	}
}

// start opens the log, which wants everything acknowledged and the checkpoint or a newer one.
func (u *onlyName) start(durable uint64) {
	u.t.Helper()
	res := u.recoverCrashing(disklog.ModeOpen, func(core.Action) bool { u.named("a start"); return false })
	if res.err != nil || res.durable < durable || res.manifest.LSN < u.checkpoint.LSN || res.lost != 0 || len(res.outranked) != 0 {
		u.t.Fatalf("%s: a disk that lost nothing, acknowledged to LSN %d, its checkpoint at LSN %d: %v, loading %+v", u.name, durable, u.checkpoint.LSN, res, res.manifest)
	}
	for idx, v := range u.slots {
		if !u.holds(idx, v) {
			u.t.Fatalf("%s: chunk %d is in no slot in use", u.name, idx)
		}
	}
}

func (u *onlyName) holds(idx uint32, v uint64) bool {
	for _, lba := range u.log.SlotsInUse(nil) {
		if bytes.Equal(u.read(lba, core.BlocksPerChunk), chunkData(idx, v)) {
			return true
		}
	}
	return false
}

// [scripted] A power cut lands the header of a segment a round opened, the only one that names the newest checkpoint, and not the record. The
// start after it finds nothing in the segment, and may use it for anything. Before it does, another header names the checkpoint: else the start
// after the next power cut loads the checkpoint before, and refuses the disk, "log corrupt", once a segment that one replays was used again. So
// it is after several starts cut short as they write their own first record, each time to another point, which leave no segment used, and on a
// disk with no other segment free. A slot segment that such a round opened again is the same (main refuses that one too).
func TestTheCheckpointStaysNamedPastAStartThatFreesTheSegmentNamingIt(t *testing.T) {
	t.Parallel()
	for i := range 2 * 3 * 4 {
		cfg := testConfig(0)
		slot, fill, cuts := i&1 != 0, i/2%3, i/6
		cfg.NoTrim = (fill+cuts)%2 != 0
		if fill == 2 {
			cfg.NoReserve, cfg.Reserve = false, 4
		}
		u := cutNaming(t, cfg, slot, fill > 0)
		u.name = fmt.Sprintf("%s, %d starts cut short", u.name, cuts)
		acked := u.checkpoint.LSN
		free := uint32(0)
		for n := range cuts {
			u.unbegun = true
			u.start(acked)
			if f := u.log.FreeSegments(); n > 0 && f != free {
				t.Fatalf("%s: %d segments free after one more start cut short, %d before", u.name, f, free)
			}
			free = u.log.FreeSegments()
			u.log.Begin(&u.ctx, &u.out)
			u.absorb()
			u.named("a start's own record sent")
			var land []core.LBA
			if head := u.pending[0].act.LBA; n > 0 {
				land = []core.LBA{head, head + core.LBA(n-1)} // nothing, then the header alone, then all of it
			}
			u.stepWrites()
			u.named("a start's own record written")
			u.crashLanding(land...)
		}
		u.unbegun = false
		u.start(acked)
		for u.lookNow(); len(u.pending) > 0; u.step(0) { // The looks something waits for alone: the log owes a header that names the checkpoint.
		}
		if room := u.log.FreeSegments(); room > 0 && !u.inUse() || room > cfg.Reserve && !u.slotReady(core.NoBuf) {
			t.Fatalf("%s: with %d segments free, the start leaves the checkpoint named by a segment in use %v, and gives whole chunks slots %v",
				u.name, room, u.inUse(), u.log.SlotAvailable(u.pool, core.NoBuf))
		}
		u.freeSuperseded()
		us, _ := u.log.Usage(u.cold)
		if err := u.log.AddLive(u.cold, -int(us.Live)); err != nil {
			t.Fatal(err)
		}
		if err := u.log.Free(&u.ctx, u.cold, &u.out); err != nil {
			t.Fatal(err)
		}
		u.absorb()
		for n := range uint32(4) {
			u.submit(disklog.Hot, u.chunkWrite(7, 0, 1, uint64(50+n)))
			u.runNamed("writes after the start")
			if u.log.SlotAvailable(u.pool, core.NoBuf) {
				u.submit(disklog.Hot, u.harness.whole(20+n, uint64(20+n), chunkData(20+n, uint64(20+n))))
				u.slots[20+n] = uint64(20 + n)
				u.runNamed("whole chunks after the start")
			}
		}
		acked = u.acked()
		u.crashLanding()
		u.start(acked)
		free = u.log.FreeSegments()
		u.crashLanding()
		if u.start(acked); u.log.FreeSegments() != free && u.inUse() {
			t.Fatalf("%s: a start with the checkpoint named by a segment in use leaves %d segments free, %d before", u.name, u.log.FreeSegments(), free)
		}
	}
}

// A log with no checkpoint has none to name: it takes a whole chunk to a slot before its own first record is written.
func TestALogWithNoCheckpointGivesSlotsFromItsStart(t *testing.T) {
	t.Parallel()
	h := slotHarness(t, core.BlocksPerChunk, 12, testConfig(0))
	h.crashLanding()
	h.unbegun = true
	if h.reopen(); !h.slotReady(core.NoBuf) {
		t.Fatal("no slot for a whole chunk")
	}
}

// [scripted] A disk is full of slot segments, each with one of its two slots in use, when a round opened the last free segment and the power went:
// the header that names the newest checkpoint landed, the record did not. The start has no segment to name the checkpoint in again, and the client
// only writes whole chunks anew, for which the lanes have no room. The first is answered, and those after it get slots again.
func TestAFullDiskThatMustNameItsCheckpointGoesOnTakingWholeChunks(t *testing.T) {
	t.Parallel()
	for i := range 3 {
		early, fails := i == 1, i == 2 // The owner frees the superseded slots before the start's own record, or after, and with fails the disk fails then.
		u := &onlyName{harness: slotHarness(t, 2*core.BlocksPerChunk, 9, testConfig(0)), slots: map[uint32]uint64{}}
		u.name, u.byLog = fmt.Sprintf("slots freed early %v, the disk fails %v", early, fails), true
		u.put(disklog.Hot, u.chunkWrite(1, 0, 1, 1))
		u.checkpointAll()
		u.put(disklog.Hot, u.chunkWrite(1, 0, 1, 3))
		full := uint32(10)
		for ; u.log.FreeSegments() > 1 || full%2 != 0; full++ {
			u.whole(full)
		}
		for range (u.geo.SegmentBlocks - 200) / 200 {
			u.put(disklog.Hot, u.chunkWrite(1, 0, 199, 4))
		}
		u.put(disklog.Hot, u.chunkWrite(1, 0, 140, 4)) // less room left than an item of a whole chunk takes
		// The last free segment held two slots, the first freed before the checkpoint's base and the second behind it, so replay finds that one alone.
		u.put(disklog.Hot, u.harness.whole(7, 7, chunkData(7, 7)))
		u.put(disklog.Hot, u.harness.whole(5, 5, chunkData(5, 5)))
		u.slots[5] = 5
		u.freeSuperseded()
		if err := u.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: u.log.DurableLSN()}}); err != nil {
			t.Fatal(err)
		}
		delete(u.slots, 5)
		u.put(disklog.Hot, u.chunkWrite(5, 0, 1, 6))
		for idx := uint32(10); idx < full; idx += 2 {
			delete(u.slots, idx)
			u.put(disklog.Hot, u.chunkWrite(idx, 0, 1, 8))
		}
		u.freeSuperseded()
		u.put(disklog.Hot, u.chunkWrite(4, 0, 1, 7))
		if err := u.log.EndCheckpoint(&u.ctx, &u.out); err != nil {
			t.Fatal(err)
		}
		u.absorb()
		u.run()
		u.log.NameNewest()
		u.checkpoint = u.log.Manifest()
		u.submit(disklog.Hot, u.chunkWrite(6, 0, 1, 9))
		u.stepWrites()
		u.crashLanding(u.geo.LBA(u.laneOpen("hot"), 0))
		u.unbegun = early
		opens := len(u.eventsOf(disklog.Opened))
		u.start(u.checkpoint.LSN)
		u.unbegun = false
		if n := u.log.FreeSegments(); n != 0 {
			t.Fatalf("%s: %d segments free after the start, want a full disk", u.name, n)
		}
		if !early && u.log.SlotAvailable(u.pool, core.NoBuf) {
			u.submit(disklog.Hot, u.harness.whole(20, 20, chunkData(20, 20)))
			u.runNamed("a whole chunk before any slot is freed")
		}
		u.freeSuperseded()
		if early {
			u.log.Begin(&u.ctx, &u.out)
			u.absorb()
			u.runNamed("the start's own record")
		}
		if fails {
			u.failWhen = func(core.Action) core.DiskError { return core.DiskIO }
			u.submit(disklog.Hot, u.chunkWrite(1, 0, 1, 10))
			u.run()
			if n := len(u.eventsOf(disklog.RecoveryFailed)); n != 0 || u.log.Err() == nil {
				t.Fatalf("%s: a log that was open says that its recovery failed: %d times, the log's error is %v", u.name, n, u.log.Err())
			}
			continue
		}
		for n := range uint64(6) {
			idx, v := uint32(11), 100+n
			if !u.log.SlotAvailable(u.pool, core.NoBuf) {
				if n > 0 || early {
					t.Fatalf("%s: whole chunk %d finds no slot, with %d segments free", u.name, n, u.log.FreeSegments())
				}
				for at := uint16(0); at < core.BlocksPerChunk; at += 128 {
					u.submit(disklog.Hot, u.chunkWrite(idx, at, 128, v))
				}
				u.runNamed("a whole chunk written to the log")
				continue
			}
			u.submit(disklog.Hot, u.harness.whole(idx, v, chunkData(idx, v)))
			u.slots[idx] = v
			u.runNamed("whole chunks after the start")
			u.freeSuperseded()
		}
		if n := len(u.tickets.unanswered); n != 0 {
			t.Fatalf("%s: %d writes are never answered", u.name, n)
		}
		if n := len(u.eventsOf(disklog.Opened)); n != opens+1 {
			t.Fatalf("%s: the start says %d times that the log is open", u.name, n-opens)
		}
		acked := u.log.DurableLSN()
		u.crashLanding()
		u.start(acked)
	}
}
