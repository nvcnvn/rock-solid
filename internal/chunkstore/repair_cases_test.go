package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// supplyGood hands the store another member's copy of f's block, good.
func (h *harness) supplyGood(f BaseFetch, good []byte) {
	h.t.Helper()
	buf, err := h.pool.Alloc(core.BlockSize)
	if err != nil {
		h.t.Fatal(err)
	}
	copy(h.pool.Bytes(buf), good)
	h.s.SupplyBase(&h.ctx, f, buf, nil, &h.out)
	h.take()
	h.settle()
}

func (h *harness) indexHolds() {
	h.t.Helper()
	if err := h.s.Index().Check(); err != nil {
		h.t.Fatal(err)
	}
	h.checkSlots()
}

// slotBlockFive writes chunkC whole into its slot, then everything but block 5 into the log, and
// freezes the chunk at epoch 1 with a write of block over; it returns the slot and the data.
func slotBlockFive(t *testing.T, over uint16) (*harness, core.LBA, []byte) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	data := pattern(7, core.ChunkSize)
	h.sync(h.write(chunkC, 0, data, 0))
	slot := slotGeometry.SlotLBA(1, 0)
	h.sync(h.write(chunkC, 0, fill(5*core.BlockSize, 0x11), 0))
	h.sync(h.write(chunkC, 6*core.BlockSize, fill((core.BlocksPerChunk-6)*core.BlockSize, 0x22), 0))
	h.sync(h.write(chunkC, uint32(over)*core.BlockSize, fill(core.BlockSize, 0x33), 1))
	return h, slot, data
}

// A repair of a slot block the live and a frozen map both hold moves it out of both: the slot
// counts both and goes back, and both read the block's bytes, before and after a crash.
func TestARepairOfASlotBlockTwoMapsHoldMovesBoth(t *testing.T) {
	h, slot, data := slotBlockFive(t, 0)
	ix := h.s.Index()
	e, _ := ix.Lookup(testPool, chunkC, 5)
	if ix.Live(slot) != 2 {
		t.Fatalf("slot count %d, want 2", ix.Live(slot))
	}
	want := data[5*core.BlockSize:][:core.BlockSize]
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: chunkC, Block: 5, Version: e.Version, LBA: e.BlockLBA(5)}, want)
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is still in use", slot)
	}
	for _, ep := range []uint64{0, 1} {
		if got := h.block(chunkC, 5, ep); !bytes.Equal(got, want) {
			t.Fatalf("epoch %d reads % x...", ep, got[:8])
		}
	}
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.recoverStore(disklog.ModeOpen)
	h.indexHolds()
	for _, ep := range []uint64{0, 1} {
		if got := h.block(chunkC, 5, ep); !bytes.Equal(got, want) {
			t.Fatalf("after the restart epoch %d reads % x...", ep, got[:8])
		}
	}
}

// A read in flight on the last block of a chunk slot keeps the slot from going back when a repair
// moves the block out; it reads the slot's bytes, and the slot goes back once it ends.
func TestARepairEmptyingASlotWaitsForAReadInFlight(t *testing.T) {
	h, slot, data := slotBlockFive(t, 0)
	ix := h.s.Index()
	e, _ := ix.Lookup(testPool, chunkC, 5)
	want := data[5*core.BlockSize:][:core.BlockSize]
	id := h.read(chunkC, 5*core.BlockSize, core.BlockSize)
	parked := h.queue
	h.queue = nil
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: chunkC, Block: 5, Version: e.Version, LBA: e.BlockLBA(5)}, want)
	if n, _ := ix.Lookup(testPool, chunkC, 5); n.BlockLBA(5) == e.BlockLBA(5) {
		t.Fatal("the repair moved nothing")
	}
	if !slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d went back under a read in flight; parked %+v", slot, parked)
	}
	h.queue = append(h.queue, parked...)
	h.settle()
	if got := h.bytesOf(id, 5*core.BlockSize, core.BlockSize); !bytes.Equal(got, want) {
		t.Fatalf("the read in flight read % x...", got[:8])
	}
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is still in use once the read ended", slot)
	}
}

// A repair of the last block of a chunk slot that only a snapshot's frozen map still holds moves
// it out of the frozen map, frees the slot, and the snapshot reads the block's bytes, before and
// after a crash.
func TestARepairOfASlotBlockOnlyAFrozenMapHoldsFreesTheSlot(t *testing.T) {
	h, slot, data := slotBlockFive(t, 5)
	ix := h.s.Index()
	frozen, ok := ix.FrozenAt(testPool, chunkC, 1)
	e, _ := ix.lookup(testPool, chunkC, frozen, 5)
	if at, inSlot := ix.slotOf(e); !ok || !inSlot || at != slot || ix.Live(slot) != 1 {
		t.Fatalf("frozen %d %v: block 5 at %+v, slot count %d", frozen, ok, e, ix.Live(slot))
	}
	want := data[5*core.BlockSize:][:core.BlockSize]
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: chunkC, Block: 5, Version: e.Version, Map: frozen, LBA: e.BlockLBA(5)}, want)
	if n, _ := ix.lookup(testPool, chunkC, frozen, 5); n.BlockLBA(5) == e.BlockLBA(5) || h.s.RepairStats().Repaired != 1 {
		t.Fatalf("the frozen map's block 5 stays at %d: %+v", n.BlockLBA(5), h.s.RepairStats())
	}
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is still in use", slot)
	}
	if got := h.block(chunkC, 5, 1); !bytes.Equal(got, want) {
		t.Fatalf("the snapshot reads % x...", got[:8])
	}
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.recoverStore(disklog.ModeOpen)
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is in use after the restart", slot)
	}
	if got := h.block(chunkC, 5, 1); !bytes.Equal(got, want) {
		t.Fatalf("after the restart the snapshot reads % x...", got[:8])
	}
}

// The scrub reads a frozen map's block only where no map read before stores it: a snapshot of
// eight blocks with one overwritten since adds that one block to the chunk's read.
func TestTheScrubReadsOnlyAFrozenMapsOwnBlocks(t *testing.T) {
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(0))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 8, 4)
	w := c.update(c.pgFields(pg0), ch, 5*core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize), 0, func(u *Update) { u.Snapshot = 1 })
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write after the snapshot answered %+v", rp)
	}
	st := c.reps[0].Store()
	frozen, _ := st.Index().FrozenAt(testPool, ch, 1)
	old, _ := st.Index().lookup(testPool, ch, frozen, 5)
	pc := PoolChunk{testPool, ch}
	runs := st.scrubRuns(nil, pc, 0)
	live := len(runs)
	runs = st.scrubRuns(runs, pc, frozen)
	blocks := 0
	for _, r := range runs {
		blocks += int(r.e.Count)
	}
	if blocks != 9 || len(runs) != live+1 || runs[live].m != frozen || runs[live].e.First != 5 || runs[live].e.Count != 1 || runs[live].e.BlockLBA(5) != old.BlockLBA(5) {
		t.Fatalf("runs %+v, %d blocks", runs, blocks)
	}
}

// A block only a snapshot holds, its version older than the frozen map's, is fetched at the
// frozen map's version: a member asked at the block's own version has no map there and answers
// from its live map, whose newer bytes the asker refuses.
func TestTheScrubFetchesASnapshotsBlockAtItsMapsVersion(t *testing.T) {
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(20_000_000))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 8, 4)
	c.writeWhole(pg0, ch, 3, 1, 6)
	w := c.update(c.pgFields(pg0), ch, 5*core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize), 0, func(u *Update) { u.Snapshot = 1 })
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write after the snapshot answered %+v", rp)
	}
	m := (c.primary(pg0) + 1) % 3
	st := c.reps[m].Store()
	frozen, _ := st.Index().FrozenAt(testPool, ch, 1)
	old, _ := st.Index().lookup(testPool, ch, frozen, 5)
	if old.LBA == 0 || old.Version == frozen {
		t.Fatalf("block 5 of frozen map %d is %+v", frozen, old)
	}
	bad := old.BlockLBA(5)
	c.s.Node(uint32(m)).Disk(0).FlipBit(bad, 100, 1)
	c.runFor(25_000_000)
	e, _ := st.Index().lookup(testPool, ch, frozen, 5)
	if e.BlockLBA(5) == bad || st.RepairStats().Repaired != 1 {
		t.Fatalf("the snapshot's rotten block is still stored at %d; scrub %+v, repair %+v, unrepaired %+v", e.BlockLBA(5), st.ScrubStats(), st.RepairStats(), st.Unrepaired())
	}
	if got := c.s.Node(uint32(m)).Disk(0).Read(e.BlockLBA(5), 1); !bytes.Equal(got, bytes.Repeat([]byte{4}, core.BlockSize)) {
		t.Fatalf("the repaired block holds % x...", got[:8])
	}
}

// quarantinedWith has the cleaner quarantine a victim with n of its live blocks rotted; it returns
// the victim, a fetch of each bad block and its good bytes.
func quarantinedWith(t *testing.T, n int) (*harness, uint32, []BaseFetch, [][]byte) {
	h := primed(t)
	log := h.s.Log()
	h.freeEmpty()
	var bad uint32
	for _, v := range h.s.chooseVictims() {
		if u, stream := log.Usage(v); stream != disklog.Meta && u.Live >= uint32(n) {
			bad = v
			break
		}
	}
	lo := cleanGeo.LBA(bad, 0)
	var fs []BaseFetch
	for _, c := range []core.ChunkID{chunk(1), chunk(2)} {
		for b := range uint16(64) {
			if e, ok := h.s.Index().Lookup(testPool, c, b); ok && e.Header >= lo && e.Header < lo+core.LBA(cleanGeo.SegmentBlocks) && len(fs) < n {
				fs = append(fs, BaseFetch{Pool: testPool, Chunk: c, Block: b, Version: e.Version, LBA: e.BlockLBA(b)})
			}
		}
	}
	if len(fs) < n {
		t.Fatalf("victim %d holds %d live blocks", bad, len(fs))
	}
	h.inv.Off(invReads)
	var goods [][]byte
	for _, f := range fs {
		good := h.disk.Read(f.LBA, 1)
		goods = append(goods, good)
		corrupt := slices.Clone(good)
		corrupt[100] ^= 0xff
		h.disk.Put(f.LBA, corrupt)
	}
	h.clean(100)
	if u, _ := log.Usage(bad); u.State != disklog.SegmentQuarantined {
		t.Fatalf("victim %d is %+v", bad, u)
	}
	return h, bad, fs, goods
}

func (h *harness) stillQuarantined(seg uint32, f BaseFetch) {
	h.t.Helper()
	if u, _ := h.s.Log().Usage(seg); u.State != disklog.SegmentQuarantined {
		h.t.Fatalf("segment %d holding an unrepaired bad block is %+v, stats %+v", seg, u, h.s.CleanStats())
	}
	if e, _ := h.s.Index().Lookup(testPool, f.Chunk, f.Block); e.BlockLBA(f.Block) != f.LBA {
		h.t.Fatalf("the unrepaired block moved to %d", e.BlockLBA(f.Block))
	}
	if why, _, _ := h.s.judge(seg, h.s.log.CleanerRoom()); why != whyNotCleanable {
		h.t.Fatalf("segment %d, its bad block read again, is still a candidate: %s", seg, why)
	}
}

// A repair of one of a quarantined segment's two bad blocks lets the cleaner read it again, but
// the other's bad copy keeps it quarantined, mapped where it is, and no candidate again, before
// and after a restart.
func TestAQuarantinedSegmentWithAnUnrepairedBlockStaysQuarantined(t *testing.T) {
	h, bad, fs, goods := quarantinedWith(t, 2)
	h.supplyGood(fs[0], goods[0])
	for range 4 {
		h.clean(100)
	}
	h.stillQuarantined(bad, fs[1])
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.recoverStore(disklog.ModeOpen)
	for range 4 {
		h.clean(100)
	}
	h.stillQuarantined(bad, fs[1])
}

// A quarantined segment whose bad block was overwritten, not repaired, is read again after a
// restart and freed.
func TestARestartFreesAQuarantinedSegmentWhoseBadBlockDied(t *testing.T) {
	h, bad, fs, _ := quarantinedWith(t, 1)
	h.sync(h.write(fs[0].Chunk, uint32(fs[0].Block)*core.BlockSize, fill(core.BlockSize, 0x5a), 0))
	for range 4 {
		h.clean(100)
	}
	if u, _ := h.s.Log().Usage(bad); u.State != disklog.SegmentQuarantined {
		t.Fatalf("segment %d is %+v before the restart", bad, u)
	}
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.recoverStore(disklog.ModeOpen)
	for range 4 {
		h.clean(100)
	}
	if u, _ := h.s.Log().Usage(bad); u.State != disklog.SegmentFree {
		t.Fatalf("segment %d is %+v after a restart, stats %+v", bad, u, h.s.CleanStats())
	}
}

// Regression (seed 5634 of the rot run): block 2 is bad on the primary and on the first member
// it asks, which answers that its copy is bad too; that answer, delivered twice, comes again once
// the primary has asked the second member, which holds the block whole. The repeat is no answer of
// the second member's: the primary repairs the block from it and lists nothing lost.
func TestARepeatedAnswerOfOneMemberIsNotAnothersToABaseFetch(t *testing.T) {
	t.Parallel()
	const period = core.Tick(10_000_000)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	_, e := c.table.entry(pg0)
	p, first := c.primary(pg0), c.node(e.Members[1].Disk)
	c.rotAt(p, ch, 2, sim.DamageRead)
	c.rotAt(first, ch, 2, sim.DamageRead)
	rp := c.reps[p]
	// The members scrub at the same time, and the first would repair its own copy before the primary asks for it.
	c.call(p, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.scrub.credit = 0
		r.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ScrubTimer}, out)
	})
	askedSecond := func() int {
		return slices.IndexFunc(rp.bases, func(f baseFetch) bool { return f.Chunk == ch && f.asked == rp.addr(e.Members[2].Disk) })
	}
	for end := c.s.Time() + 2*period; askedSecond() < 0; {
		if c.s.Time() > end || !c.step() {
			t.Fatal("the primary never asked the second member for block 2")
		}
	}
	ev := core.Event{Kind: core.EvNetRecv, Peer: rp.addr(e.Members[1].Disk)}
	ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &Response{Kind: KindReadReply, ID: rp.bases[askedSecond()].rid, Status: StatusUnfound})))
	c.s.Node(uint32(p)).Feed(c.loops[p], ev)
	c.runFor(period / 5)
	if lost := rp.Store().Unrepaired(); len(lost) > 0 {
		t.Fatalf("the primary lists %+v lost, and disk %d holds it whole", lost, e.Members[2].Disk)
	}
	if got := c.diskBlock(p, ch, 2); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
		t.Fatalf("the primary's block 2 holds % x..., not the second member's copy", got[:8])
	}
}
