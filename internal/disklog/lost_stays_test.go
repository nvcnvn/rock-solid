package disklog_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// failReads fails every read of the blocks at until heal, but one written since reads well, as a drive remaps it.
func (h *harness) failReads(at ...core.LBA) (heal func()) {
	bad := slices.Clone(at)
	h.failWhen = func(a core.Action) core.DiskError {
		covers := func(l core.LBA) bool { return l >= a.LBA && l < a.LBA+core.LBA(a.Len/core.BlockSize) }
		switch {
		case a.Kind == core.ActDiskWrite:
			bad = slices.DeleteFunc(bad, covers)
		case a.Kind == core.ActDiskRead && slices.ContainsFunc(bad, covers):
			return core.DiskIO
		}
		return core.DiskOK
	}
	return func() { bad = nil }
}

// lostCase is a log whose blocks at bad hide the records lost, up to the newest, last.
type lostCase struct {
	name  string
	build func(t *testing.T) *harness
	bad   []core.LBA
	lost  []uint64
	last  uint64
	// maybe is set when one of bad hides no record.
	maybe bool
}

func lostCases() []lostCase {
	// On 1,024-block segments, one lane writes LSNs 2, 3 and 4 and the other LSN 1: 3's header, and the block past 1,
	// fail their reads, so either lane may have held 3. Which place recovery takes for it depends on the lanes.
	lanes := func(one disklog.Stream) func(t *testing.T) *harness {
		return func(t *testing.T) *harness {
			h := slotHarness(t, 1024, 16, testConfig(0))
			for v, s := range []disklog.Stream{disklog.Hot + disklog.Cold - one, one, one, one} {
				h.put(s, h.chunkWrite(uint32(v), 0, 1, uint64(v+1)))
			}
			return h
		}
	}
	return []lostCase{
		{name: "one", build: rotLog, bad: []core.LBA{9}, lost: []uint64{2}, last: 5},
		{name: "two", build: rotLog, bad: []core.LBA{9, 17}, lost: []uint64{2, 4}, last: 5},
		{name: "hot or cold", build: lanes(disklog.Hot), bad: []core.LBA{1024 + 3, 2048 + 3}, lost: []uint64{3}, last: 4, maybe: true},
		{name: "cold or hot", build: lanes(disklog.Cold), bad: []core.LBA{1024 + 3, 2048 + 3}, lost: []uint64{3}, last: 4, maybe: true},
		{name: "blob block", build: func(t *testing.T) *harness {
			h := slotHarness(t, 1024, 16, testConfig(0))
			h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
			h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
			h.run()
			h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
			return h
		}, bad: []core.LBA{1024 + 5}, lost: []uint64{2}, last: 3},
		{name: "blob block of zeros", build: func(t *testing.T) *harness {
			h := slotHarness(t, 1024, 16, testConfig(0))
			h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
			h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
			zeros := h.blob(disklog.BlobRaftEntries, 9, 100, 3)
			clear(h.pool.Bytes(zeros.Buf))
			h.submit(disklog.Hot, zeros)
			h.run()
			h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
			return h
		}, bad: []core.LBA{1024 + 5}, lost: []uint64{2}, last: 3},
	}
}

func lsnsOf(ls []disklog.LostRecord) (lsns []uint64) {
	for _, l := range ls {
		lsns = append(lsns, l.LSN)
	}
	return lsns
}

// A record a start reported lost is lost at every later one, though its blocks read well again, wherever it may have lain:
// what the owner told others it does not hold never comes back (#405).
func TestALostRecordStaysLostOnceItsBlocksReadWell(t *testing.T) {
	for _, c := range lostCases() {
		for _, damaged := range []bool{false, true} {
			if damaged && c.maybe {
				continue
			}
			t.Run(fmt.Sprintf("%s/damaged %v", c.name, damaged), func(t *testing.T) {
				h := c.build(t)
				whole, was := map[core.LBA][]byte{}, map[core.LBA][]byte{}
				heal := func() {
					for lba := range was {
						h.disk.Put(lba, whole[lba])
					}
				}
				if !damaged {
					heal = h.failReads(c.bad...)
				} else {
					h.onWrite = func(a core.Action) { delete(was, a.LBA) }
					for _, lba := range c.bad {
						whole[lba] = bytes.Clone(h.read(lba, 1))
						disklogtest.RotHeader(h.disk, lba, 60, 1)
						was[lba] = bytes.Clone(h.read(lba, 1))
					}
				}
				h.crashLanding()
				held := bytes.Clone(h.read(c.bad[0], 1))
				res := h.reopen()
				if !slices.Equal(lsnsOf(res.lostRecords), c.lost) || res.durable != c.last {
					t.Fatalf("start 1: lost %v, durable %d; want %v and %d", lsnsOf(res.lostRecords), res.durable, c.lost, c.last)
				}
				if damaged && res.lostRecords[0].Entries != nil && !bytes.Equal(h.read(c.bad[0], 1), held) {
					t.Error("the bad blob block under a sound header is not left as it was read")
				}
				if c.name == "one" {
					b, parity := h.read(c.bad[0], 1), core.BlockSize-sim.SectorSize
					if rotted := bytes.Clone(whole[c.bad[0]]); damaged {
						if rotted[60] ^= 1; !bytes.Equal(b[56:parity], rotted[56:parity]) {
							t.Error("the overwritten header does not keep the bytes past its fields")
						}
					} else if !damaged && !bytes.Equal(b[56:parity], make([]byte, parity-56)) {
						t.Error("the header written over an unreadable block is not zeros past its fields")
					}
				}
				h.crashLanding()
				heal()
				h.wantLost(c.last, c.lost...)
			})
		}
	}
}

// A planted recovery that leaves the lost record's place as it is replays the record once it reads well.
func TestLostReturnsBringsALostRecordBack(t *testing.T) {
	h := rotLog(t)
	h.cfg.Plants.LostReturns = true
	heal := h.failReads(9)
	h.crashLanding()
	if res := h.reopen(); res.lost != 2 {
		t.Fatalf("lost %d, want 2", res.lost)
	}
	h.crashLanding()
	heal()
	if res := h.reopen(); res.lost != 0 {
		t.Fatal("the planted bug kept LSN 2 lost")
	}
}

// The power goes before each write and flush of the start that finds records lost, landing all that was written or none
// of it, and the blocks read well from then on or fail still. Nobody was told of a loss yet, so the next start may find
// each record or lose it; whichever it says, every later start says too.
func TestAPowerCutWhileRecordsAreMadeLostForGoodLeavesOneAnswer(t *testing.T) {
	for _, c := range lostCases() {
		for mode := range 4 {
			landing, healed := mode&1 != 0, mode&2 != 0
			for cut, done := 1, false; !done; cut++ {
				h := c.build(t)
				heal := h.failReads(c.bad...)
				h.crashLanding()
				n := 0
				res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
					if n >= cut || a.Settle || a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync {
						return false
					}
					if n++; n < cut {
						return false
					}
					h.disk.Crash(func(int, core.LBA) bool { return landing })
					if healed {
						heal()
					}
					return true
				})
				done = n < cut
				if c.maybe && !healed && res.err != nil {
					// The lane that held the record reads well again and the other's end does not: nothing is lost, and the
					// start fails on the block that may hide something.
					heal()
					res = h.reopen()
				}
				if res.err != nil {
					t.Fatalf("%s, power cut %d, landing %v, healed %v: %v", c.name, cut, landing, healed, res.err)
				}
				heal()
				h.crashLanding()
				h.wantLost(res.durable, lsnsOf(res.lostRecords)...)
			}
		}
	}
}

// An owner that refuses a log past a lost record leaves the disk as it was, so a start whose reads succeed still opens it.
func TestARefusedLogPastALostRecordIsLeftAsItWas(t *testing.T) {
	for _, c := range lostCases() {
		h := c.build(t)
		heal := h.failReads(c.bad...)
		h.crashLanding()
		h.refuseLost = true
		if res := h.recover(disklog.ModeOpen); res.err == nil {
			t.Fatalf("%s: the log opened", c.name)
		}
		if h.writes != 0 {
			t.Errorf("%s: a refused start wrote %d times", c.name, h.writes)
		}
		heal()
		if res := h.reopen(); res.lost != 0 || res.durable != c.last {
			t.Errorf("%s: the next start lost %d, durable %d; want none lost and %d", c.name, res.lost, res.durable, c.last)
		}
	}
}

// The index replays from LSN 3 on and a shard from LSN 1: record 2 is lost to the shard alone. Its header stays as it is,
// as the index's reads of its blocks go by it.
func TestALostRecordTheIndexHoldsKeepsItsHeader(t *testing.T) {
	h := rotLog(t)
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 3}, {Owner: runOwner, ReplayLSN: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	for i := range uint32(4) {
		h.put(disklog.Hot, h.chunkWrite(20+i, 0, 1, uint64(20+i)))
	}
	was := bytes.Clone(h.read(9, 1))
	h.failReads(9)
	h.crashLanding()
	if res := h.reopen(); res.replayLSN != 3 || res.lost != 2 {
		t.Fatalf("the index replays from %d and LSN %d is lost; want 3 and 2", res.replayLSN, res.lost)
	}
	if !bytes.Equal(h.read(9, 1), was) {
		t.Fatal("recovery wrote over the header of a record the index holds")
	}
}

// Neighbouring blocks that fail every read share one wait of about 2 s, and each is read four times at most, three
// once a failed read takes the drive a second.
func TestAStartWaitsOnceForAllItsBadBlocks(t *testing.T) {
	const second = core.Tick(1000 * 1000)
	for _, n := range []int{1, 8, 128} {
		for _, slow := range []core.Tick{0, second} {
			h := slotHarness(t, 1024, 16, testConfig(0))
			for i, blocks := range []uint16{1, 200, 1, 1} {
				h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, blocks, uint64(i+1)))
			}
			var bad []core.LBA
			for i := range n {
				bad = append(bad, h.eventsOf(disklog.Durable)[1].LBA+core.LBA(i))
			}
			h.failReads(bad...)
			fails, failed, from := h.failWhen, 0, h.ctx.Now
			h.failWhen = func(a core.Action) core.DiskError {
				err := fails(a)
				if err != core.DiskOK {
					failed++
					h.ctx.Now += slow
				}
				return err
			}
			h.crashLanding()
			res := h.reopen()
			reads, waited := 4*n+12, h.ctx.Now-from-core.Tick(failed)*slow
			if slow > 0 {
				reads = 3*n + 9
			}
			if res.lost != 2 || waited > 5*second/2 || failed > reads {
				t.Errorf("%d bad blocks, %d us a failed read: lost %d after waits of %d us and %d failed reads; want 2, at most %d us and %d", n, slow, res.lost, waited, failed, 5*second/2, reads)
			}
		}
	}
}

// The log may end before a lost record at a later start, when neither its dead header nor any header past it reads, and
// go on with the record's LSN. The new record is replayed though the dead header, read again, still names that LSN: so
// replay cannot take a dead header as proof that a sound record elsewhere is the lost one.
// Only a disk of an older release ends its log so: a start's first record proves every record before it.
func TestANewRecordIsReplayedBesideADeadHeaderOfItsLSN(t *testing.T) {
	h := slotHarness(t, 1024, 16, older(testConfig(0)))
	for i := range uint32(5) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	at := map[uint64]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[ev.LSN] = ev.LBA
	}
	h.failReads(at[2], at[4])
	h.crashLanding()
	if res := h.reopen(); !slices.Equal(lsnsOf(res.lostRecords), []uint64{2, 4}) || res.durable != 5 {
		t.Fatalf("start 1: lost %v, durable %d", lsnsOf(res.lostRecords), res.durable)
	}
	h.failReads(at[4], at[5])
	h.crashLanding()
	if res := h.reopen(); !slices.Equal(lsnsOf(res.lostRecords), []uint64{2}) || res.durable != 3 {
		t.Fatalf("start 2: lost %v, durable %d", lsnsOf(res.lostRecords), res.durable)
	}
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	h.put(disklog.Hot, h.chunkWrite(91, 0, 1, 91))
	h.failReads(at[5])
	h.crashLanding()
	res := h.reopen()
	h.wantLSNs(res, []uint64{1, 3, 4, 5})
	if !slices.Equal(lsnsOf(res.lostRecords), []uint64{2}) {
		t.Errorf("start 3: lost %v, want 2 alone", lsnsOf(res.lostRecords))
	}
}

// The same with the new record in the other lane: the start that ended the log before 4 wrote over the places of 4 and 5, so neither names
// an LSN given out since, and the starts after it lose LSN 2 alone.
func TestANewRecordIsReplayedBesideADeadHeaderOfItsLSNInAnotherLane(t *testing.T) {
	h := slotHarness(t, 1024, 16, older(testConfig(0)))
	for i := range uint32(5) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	at := map[uint64]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[ev.LSN] = ev.LBA
	}
	h.failReads(at[2], at[4])
	h.crashLanding()
	if res := h.reopen(); !slices.Equal(lsnsOf(res.lostRecords), []uint64{2, 4}) || res.durable != 5 {
		t.Fatalf("start 1: lost %v, durable %d", lsnsOf(res.lostRecords), res.durable)
	}
	h.failReads(at[4], at[5])
	h.crashLanding()
	if res := h.reopen(); !slices.Equal(lsnsOf(res.lostRecords), []uint64{2}) || res.durable != 3 {
		t.Fatalf("start 2: lost %v, durable %d", lsnsOf(res.lostRecords), res.durable)
	}
	h.put(disklog.Cold, h.chunkWrite(90, 0, 1, 90))
	h.put(disklog.Cold, h.chunkWrite(91, 0, 1, 91))
	h.failReads(at[5])
	h.crashLanding()
	res := h.reopen()
	if !slices.Equal(res.lsns(), []uint64{1, 3, 4, 5}) || !slices.Equal(lsnsOf(res.lostRecords), []uint64{2}) {
		t.Fatalf("start 3: %v; want 4 and 5 replayed, and 2 alone lost", res)
	}
	h.crashLanding()
	h.wantLost(5, 2)
}

// A read that fails for a second and a half, as while a link resets or a drive is busy, loses nothing. One that fails for
// good is given up after about 2 s, and a start with no failed read waits for none.
func TestAHeaderIsReadAgainForTwoSecondsBeforeItIsGivenUp(t *testing.T) {
	const second = core.Tick(1000 * 1000)
	for _, c := range lostCases() {
		for _, lasts := range []core.Tick{0, 3 * second / 2, 60 * second} {
			h := c.build(t)
			heal := h.failReads(c.bad...)
			fails, from := h.failWhen, h.ctx.Now
			h.failWhen = func(a core.Action) core.DiskError {
				if h.ctx.Now-from >= lasts {
					heal()
				}
				return fails(a)
			}
			h.crashLanding()
			res := h.reopen()
			took := h.ctx.Now - from
			switch {
			case lasts == 0 && (took > second/10 || res.lost != 0), lasts == 3*second/2 && res.lost != 0,
				lasts == 60*second && (res.lost == 0 || took < 2*second || took > 5*second):
				t.Errorf("%s, reads failing for %d us: lost %d after %d us", c.name, lasts, res.lost, took)
			}
		}
	}
}

// A block that reads as other bytes every time ends the wait as one that fails does.
func TestABlockThatNeverReadsTheSameEndsTheWait(t *testing.T) {
	const second = core.Tick(1000 * 1000)
	for _, n := range []int{1, 16} {
		h := slotHarness(t, 1024, 16, testConfig(0))
		for i, blocks := range []uint16{1, 40, 1, 1} {
			h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, blocks, uint64(i+1)))
		}
		first, reads, bit := h.eventsOf(disklog.Durable)[1].LBA, 0, 0
		h.crashLanding()
		h.failWhen = func(a core.Action) core.DiskError {
			for l := first; l < first+core.LBA(n); l++ {
				if a.Kind == core.ActDiskRead && l >= a.LBA && l < a.LBA+core.LBA(a.Len/core.BlockSize) {
					reads++
					bit++
					disklogtest.RotHeader(h.disk, l, 24+bit%16, 1<<(bit%7))
				}
			}
			return core.DiskOK
		}
		from := h.ctx.Now
		res := h.reopen()
		took := h.ctx.Now - from
		if res.err != nil || res.lost != 2 || took > 3*second {
			t.Errorf("%d blocks: lost %d after %d us and %d reads, err %v", n, res.lost, took, reads, res.err)
		}
	}
}

// A record of blobs alone whose header is sound and whose block fails is not written over: its owner halts for as long as it is
// lost, and a later start that reads the block well has the blob again.
func TestALostRecordOfBlobsAloneIsLeftAsItWas(t *testing.T) {
	h := slotHarness(t, 1024, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
	h.run()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
	at := h.eventsOf(disklog.Durable)[1].LBA
	heal := h.failReads(at + 1)
	h.crashLanding()
	res := h.reopen()
	if len(res.lostRecords) != 1 || !res.lostRecords[0].OnlyBlobs() {
		t.Fatalf("lost %+v; want one record of blobs alone", res.lostRecords)
	}
	h.crashLanding()
	heal()
	if res := h.reopen(); res.lost != 0 {
		t.Errorf("LSN %d is lost for good, though no PG was told of it", res.lost)
	}
}

// A block that gave other bytes at its first two reads and reads well from then on loses nothing.
func TestABlockThatSettlesLosesNothing(t *testing.T) {
	h := rotLog(t)
	h.crashLanding()
	whole, reads := h.read(9, 1), 0
	whole = append([]byte(nil), whole...)
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= 9 && 9 < a.LBA+core.LBA(a.Len/core.BlockSize) {
			reads++
			h.disk.Put(9, whole)
			if reads <= 3 {
				disklogtest.RotHeader(h.disk, 9, 24+reads, 1)
			}
		}
		return core.DiskOK
	}
	if res := h.reopen(); res.lost != 0 || res.err != nil {
		t.Errorf("lost %d after %d reads, err %v", res.lost, reads, res.err)
	}
}

// A record that may have lain in either of two places is given up at both, and every later start names both again, though it
// writes over neither; a start that found the disk whole names none.
func TestEveryStartNamesTheRecordsGivenUp(t *testing.T) {
	for _, c := range lostCases() {
		h := c.build(t)
		h.failReads(c.bad...)
		h.crashLanding()
		var rec *disklog.Recovery
		h.plant = func(r *disklog.Recovery) { rec = r }
		if res := h.reopen(); res.err != nil {
			t.Fatal(res.err)
		}
		first := rec.Overwritten()
		var lsns []uint64
		var at []core.LBA
		for _, g := range first {
			lsns, at = append(lsns, g.LSN), append(at, g.LBA)
		}
		slices.Sort(at)
		if !slices.Equal(slices.Compact(lsns), c.lost) || !slices.Equal(at, c.bad) {
			t.Errorf("%s: gave up %+v; want records %v at blocks %v", c.name, first, c.lost, c.bad)
		}
		for range 2 {
			h.crashLanding()
			if res := h.reopen(); res.err != nil {
				t.Fatal(res.err)
			}
			if got := rec.GivenUp(); !sameLost(got, first) {
				t.Errorf("%s: a later start names %+v as given up; want %+v", c.name, got, first)
			}
		}
	}
	h := rotLog(t)
	h.crashLanding()
	var rec *disklog.Recovery
	h.plant = func(r *disklog.Recovery) { rec = r }
	if h.reopen(); len(rec.GivenUp()) != 0 {
		t.Errorf("a whole log names %+v as given up", rec.GivenUp())
	}
}

func sameLost(a, b []disklog.LostAt) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(x disklog.LostAt) bool { return !slices.Contains(b, x) })
}

// Two lanes wait to read a block again, one 0.3 s after the other, and the first reads well at its time: the start still goes
// on at the second's.
func TestAStartReadsAgainForEachLaneThatWaits(t *testing.T) {
	c := lostCases()[2]
	h := c.build(t)
	h.crashLanding()
	fails := map[core.LBA]int{c.bad[0]: 1, c.bad[1]: 2}
	h.failWhen = func(a core.Action) core.DiskError {
		for i, l := range c.bad {
			if a.Kind == core.ActDiskRead && l >= a.LBA && l < a.LBA+core.LBA(a.Len/core.BlockSize) && fails[l] > 0 {
				fails[l]--
				h.ctx.Now += core.Tick(i) * 300 * 1000
				return core.DiskIO
			}
		}
		return core.DiskOK
	}
	if res := h.reopen(); res.err != nil || res.lost != 0 || res.durable != c.last {
		t.Errorf("lost %d, durable %d, err %v; want none lost and %d", res.lost, res.durable, res.err, c.last)
	}
}
