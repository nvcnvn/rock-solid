package disklog_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// goneDisk is a random log whose last rounds were in flight as the power went, some of whose newest records no start reads for a while.
type goneDisk struct {
	*harness
	r    *core.Rand
	recs []goneRec
	// held is each chunk a start replayed or one was acknowledged for since, and gone each a start opened without.
	held, gone map[uint32]bool
	noted      map[uint32]bool
	// live is what the blocks the index sends reads to held before the first start.
	live map[core.LBA][]byte
	// wrote is what each block the start writes over held before.
	wrote map[core.LBA][]byte
	next  uint32
	said  string
}

// goneRec is a record of one chunk's write: its header's block, and those of its data.
type goneRec struct {
	idx         uint32
	lsn         uint64 // 0 for a round in flight at the power cut
	head        core.LBA
	first, last core.LBA
	inUse, torn bool
}

type goneSeen struct{ opened, refused, unread, zeros, cut, later, beyond int }

func (d *goneDisk) sayf(f string, a ...any) { d.said += fmt.Sprintf("\n"+f, a...) }

// item is the write of a new chunk, at times with a header of two sectors.
func (d *goneDisk) item() (uint32, disklog.Item) {
	d.next++
	return d.next, d.chunkWrite(d.next, 0, []uint16{1, 1, 1, 2, 3, 120}[d.r.Below(6)], uint64(d.next))
}

func (d *goneDisk) lane() disklog.Stream {
	return []disklog.Stream{disklog.Hot, disklog.Cold}[d.r.Below(2)]
}

// note keeps the record each durable event since the last note names.
func (d *goneDisk) note() {
	for _, ev := range d.eventsOf(disklog.Durable) {
		if len(ev.Entries) != 1 || ev.Entries[0].Kind != disklog.EntryWrite || ev.Entries[0].Chunk.Index < 1000 {
			continue
		}
		if idx := ev.Entries[0].Chunk.Index; d.noted[idx] {
			continue
		} else {
			d.noted[idx] = true
		}
		first := ev.LBA + core.LBA(ev.HeaderBlocks)
		last := first + core.LBA(ev.Entries[0].Count) - 1
		d.recs = slices.DeleteFunc(d.recs, func(x goneRec) bool { return x.head <= last && ev.LBA <= x.last }) // written over since
		d.recs = append(d.recs, goneRec{idx: ev.Entries[0].Chunk.Index, lsn: ev.LSN, head: ev.LBA, first: first, last: last})
	}
}

// build writes the log and cuts the power, some of what was in flight landing.
func (d *goneDisk) build(t *testing.T) {
	for range d.r.Range(1, 4) {
		_, it := d.item()
		d.put(d.lane(), it)
	}
	if d.r.Chance(2, 3) {
		d.note()
		acked := d.log.DurableLSN()
		at := acked - d.r.Below(min(acked, 3))
		live := d.eventsOf(disklog.Durable)
		checkpointAt(t, d.harness, at)
		// The index reads some of what it holds, by the header too.
		for i := range d.recs {
			x := &d.recs[i]
			lsn := live[slices.IndexFunc(live, func(ev disklog.Event) bool { return ev.LBA == x.head })].LSN
			if x.inUse = lsn <= at && d.r.Chance(2, 3); x.inUse {
				d.inUse = append(d.inUse, x.head)
				for l := x.first; l <= x.last; l++ {
					d.inUse = append(d.inUse, l)
				}
			}
		}
		for range d.r.Below(3) {
			_, it := d.item()
			d.put(d.lane(), it)
		}
	}
	d.note()
	land := map[core.LBA]int{}
	for range d.r.Below(uint64(d.cfg.CommitDepth) + 1) {
		n := len(d.pending)
		idx, it := d.item()
		d.submit(d.lane(), it)
		for _, p := range d.pending[n:] {
			if p.act.Kind != core.ActDiskWrite {
				continue
			}
			x := goneRec{idx: idx, head: p.act.LBA, last: p.act.LBA + core.LBA(p.act.Len/core.BlockSize) - 1}
			if uint64(x.head)%uint64(d.geo.SegmentBlocks) == 0 {
				x.head++
			}
			x.first = x.head + 1
			// Whole, its header alone, a header without its last sector, or nothing.
			land[x.head] = []int{3, 3, 3, 1, 2, 0}[d.r.Below(6)]
			x.torn = land[x.head] == 2 || land[x.head] == 0
			d.recs = append(d.recs, x)
		}
	}
	d.stepWrites()
	d.disk.CrashSectors(func(_ int, l core.LBA, sector int) bool {
		for _, x := range d.recs {
			how, ok := land[x.head]
			switch {
			case !ok || l < x.head-1 || l > x.last:
			case l == x.head:
				return how == 3 || how == 1 || how == 2 && sector < 1
			case l < x.head:
				return how != 0
			default:
				return how == 3
			}
		}
		return true
	})
}

// hurt picks what the next starts do not read, until heal: mostly headers among the last records.
func (d *goneDisk) hurt(seen *goneSeen) (heal func()) {
	var fail []core.LBA
	d.wrong = map[core.LBA][]byte{}
	zeroed, some := false, d.r.Range(1, 4)
	if x := d.recs[d.r.Below(uint64(len(d.recs)))]; d.r.Chance(1, 8) && d.disk.Durable(x.head) != nil {
		// Of a segment read in full, a header alone does not read, of a record behind the replay point as well as any.
		d.wrong[x.head], some = d.misreadHeader(x.head), 0
		fail = append(fail, x.head-x.head%core.LBA(d.geo.SegmentBlocks))
	}
	for range some {
		n := min(len(d.recs), 6)
		x := d.recs[len(d.recs)-1-int(d.r.Below(uint64(n)))]
		seg := x.head - x.head%core.LBA(d.geo.SegmentBlocks)
		switch k := d.r.Below(10); {
		case k < 4:
			fail = append(fail, x.head)
			seen.unread++
		case k == 4 && !zeroed && d.wrong[x.head] == nil:
			d.wrong[x.head], zeroed = make([]byte, core.BlockSize), true
			seen.zeros++
		case k == 5:
			fail = append(fail, x.first+core.LBA(d.r.Below(uint64(x.last-x.first)+1)))
		case k == 6 && d.wrong[x.head] == nil && d.disk.Durable(x.head) != nil:
			d.wrong[x.head] = d.misreadHeader(x.head)
		case k == 7:
			d.disk.FlipBit(x.first, 7, 1)
		case k == 8:
			fail = append(fail, seg)
			if d.r.Chance(1, 2) {
				fail = append(fail, x.head)
			}
		}
	}
	for z, b := range d.wrong {
		// A header the drive returns zeros for behind one that does not read in its segment is the end of what a start can know.
		if isZeroBlock(b) && (slices.ContainsFunc(fail, func(l core.LBA) bool { return d.behind(l, z) }) || slices.ContainsFunc(d.recs, func(x goneRec) bool {
			return d.behind(x.head, z) && (d.wrong[x.head] != nil || x.torn)
		})) {
			delete(d.wrong, z)
		}
	}
	zeros, damaged := d.misread()
	d.sayf("reads of %v fail, those of %v read as zeros and of %v as a damaged header", fail, zeros, damaged)
	h := d.failReads(fail...)
	return func() { h(); clear(d.wrong) }
}

// misreadHeader is the record header at l as one read may return it, past what its parity sets right: its fields damaged, or what lies behind its first sector,
// which only a header that long reads as damaged by.
func (d *goneDisk) misreadHeader(l core.LBA) []byte {
	if d.r.Chance(1, 2) {
		return d.damaged(l)
	}
	return rotted(d.disk.Durable(l), 8+int(d.r.Below(56)), 1<<d.r.Below(8))
}

// behind reports that l lies in front of z in its segment.
func (d *goneDisk) behind(l, z core.LBA) bool {
	n := core.LBA(d.geo.SegmentBlocks)
	return l/n == z/n && l < z
}

// beyond reports a header that read as zeros at a start cut as it had erased a round in front of it in its segment, or the first sector of that at least, and the zeros it wrote over that
// header's own place had not landed. The place in front is the end of the lane from then on, however well the header behind it reads.
func (d *goneDisk) beyond() bool {
	blank := func(l core.LBA) bool {
		b := d.disk.Durable(l)
		_, ok := d.headerOf(goneRec{head: l})
		return b == nil || isZeroBlock(b[:512]) && !ok
	}
	zeros, _ := d.misread()
	return slices.ContainsFunc(zeros, func(z core.LBA) bool {
		return !blank(z) && slices.ContainsFunc(d.recs, func(x goneRec) bool { return d.behind(x.head, z) && blank(x.head) })
	})
}

// headerOf is what lies where record x of the log was written: its header, one marked in doubt among them, or nothing that reads.
func (d *goneDisk) headerOf(x goneRec) (h disklog.RecordHeader, ok bool) {
	if _, err := disklog.DecodeSegmentHeader(d.read(x.head-x.head%core.LBA(d.geo.SegmentBlocks), 1)); err != nil {
		return h, false
	}
	h, err := d.headerAt(x.head)
	return h, err == nil
}

// dead is each block of the disk that begins as a record header does and does not read as one, by the LSN it names.
func (d *goneDisk) dead() map[core.LBA]uint64 {
	at := map[core.LBA]uint64{}
	for l := range core.LBA(d.geo.DiskBlocks()) {
		if b := d.disk.Durable(l); bytes.HasPrefix(b, []byte("RSRC")) {
			if _, ok := d.headerOf(goneRec{head: l}); !ok {
				at[l] = binary.LittleEndian.Uint64(b[lsnByte:])
			}
		}
	}
	return at
}

// hurtLater has the next start of a disk that served not read the header of one record, until heal. It reads as zeros only where no place in front of it in
// its segment lacks a header that reads, or where what lies there is the dead header of the record that lay there, the one of a disk with no mark (another would pass for the place of this one),
// and a record acknowledged later shows that this one is missing too: that start has no place for it.
func (d *goneDisk) hurtLater() (heal func()) {
	x := d.recs[len(d.recs)-1-int(d.r.Below(uint64(min(len(d.recs), 6))))]
	var bad []goneRec
	marks := false
	for _, y := range d.recs {
		if h, ok := d.headerOf(y); !ok {
			bad = append(bad, y)
		} else if h.Doubt {
			marks = true
		}
	}
	inFront := slices.ContainsFunc(bad, func(y goneRec) bool { return d.behind(y.head, x.head) })
	known := inFront && !marks && len(bad) == 1 && bad[0].lsn != 0 && maps.Equal(d.dead(), map[core.LBA]uint64{bad[0].head: bad[0].lsn}) &&
		slices.ContainsFunc(d.recs, func(y goneRec) bool { return x.lsn != 0 && y.lsn > x.lsn && y.head != bad[0].head })
	switch k := d.r.Below(4); {
	case k == 0 && d.disk.Durable(x.head) != nil:
		d.wrong[x.head] = d.misreadHeader(x.head)
	case k < 3 && (!inFront || known):
		d.wrong[x.head] = make([]byte, core.BlockSize)
	default:
		h := d.failReads(x.head)
		d.sayf("reads of %d fail", x.head)
		return h
	}
	zeros, damaged := d.misread()
	d.sayf("%v reads as zeros, %v as a damaged header", zeros, damaged)
	return func() { clear(d.wrong) }
}

// misread is the blocks that read as zeros, and those that read as other bytes.
func (d *goneDisk) misread() (zeros, damaged []core.LBA) {
	for _, l := range slices.Sorted(maps.Keys(d.wrong)) {
		if isZeroBlock(d.wrong[l]) {
			zeros = append(zeros, l)
		} else {
			damaged = append(damaged, l)
		}
	}
	return zeros, damaged
}

// start opens the disk and holds it to what the starts before said.
func (d *goneDisk) start(n int, opened, hurt bool) (*recovered, error) {
	d.wrote = map[core.LBA][]byte{}
	res := d.recover(disklog.ModeOpen)
	d.sayf("start %d: %v", n, res)
	if res.err != nil {
		if opened && !hurt {
			return res, fmt.Errorf("the disk that served is refused: %w", res.err)
		}
		return res, nil
	}
	for l, b := range d.live {
		if _, err := d.headerAt(l); err != nil && !bytes.Equal(d.disk.Durable(l), b) { // a header may be set right
			return res, fmt.Errorf("block %d, which the index sends reads to, was written over", l)
		}
	}
	if err := d.untold(res); err != nil {
		return res, err
	}
	for idx := range d.gone {
		if res.holds(idx) {
			return res, fmt.Errorf("chunk %d is back, which an earlier start opened without", idx)
		}
	}
	for idx := range d.held {
		if !res.holds(idx) && !hurt {
			return res, fmt.Errorf("chunk %d is gone, which was acknowledged since or replayed before", idx)
		}
	}
	return res, nil
}

// untold is an acknowledged record a start that opened wrote over and did not report lost, whether the index reads it or not. Not held to it from then on is a
// record the start dropped past the log's end or reported lost, and one it wrote over as another was lost, whose place it may have been, but for one in a
// segment read in full, which no lost record is looked for in.
func (d *goneDisk) untold(res *recovered) error {
	for i := range d.recs {
		x := &d.recs[i]
		head := x.head - x.head%core.LBA(d.geo.SegmentBlocks)
		strict := len(res.lostRecords) == 0 || d.failWhen(core.Action{Kind: core.ActDiskRead, LBA: head, Len: core.BlockSize}) != core.DiskOK
		if _, over := d.wrote[x.head]; x.lsn > res.durable || over && !strict || slices.Contains(lostLSNs(res), x.lsn) {
			x.lsn = 0
		}
		for l := x.head; x.lsn != 0 && strict && l <= x.last; l++ {
			was, wrote := d.wrote[l]
			if !wrote || bytes.Equal(d.disk.Durable(l), was) {
				continue
			}
			if _, err := d.headerAt(x.head); l > x.head || err != nil && !d.isDead(was) {
				return fmt.Errorf("block %d, of acknowledged LSN %d at %d, was written over, and is not reported lost", l, x.lsn, x.head)
			}
		}
	}
	return nil
}

// isDead reports a dead header, which an earlier start left as it reported a loss.
func (d *goneDisk) isDead(b []byte) bool {
	return bytes.HasPrefix(b, []byte("RSRC")) && binary.LittleEndian.Uint32(b[40:]) == 0
}

func runGone(t *testing.T, seed uint64, seen *goneSeen) error {
	r := core.NewRand(sim.Salted(seed))
	cfg := testConfig(0)
	cfg.CommitDepth = []int{1, 2, 2, 4}[r.Below(4)]
	d := &goneDisk{harness: slotHarness(t, []uint32{256, 1024}[r.Below(2)], 16, cfg), r: r, wrote: map[core.LBA][]byte{}, noted: map[uint32]bool{}, held: map[uint32]bool{}, gone: map[uint32]bool{}, live: map[core.LBA][]byte{}, next: 1000}
	d.poolBytes = 12 << 20
	d.onWrite = func(a core.Action) {
		for l := a.LBA; d.rec != nil && l < a.LBA+core.LBA(a.Len/core.BlockSize); l++ {
			d.wrote[l] = bytes.Clone(d.disk.Durable(l))
		}
	}
	d.build(t)
	if len(d.recs) == 0 {
		return nil
	}
	d.sayf("commit_depth %d, records %+v", cfg.CommitDepth, d.recs)
	heal := d.hurt(seen)
	for _, x := range d.recs {
		for l := x.head; x.inUse && l <= x.last; l++ {
			d.live[l] = bytes.Clone(d.disk.Durable(l))
		}
	}
	for range r.Below(3) {
		stop, n := int(r.Range(1, 6)), 0
		if _, cut := d.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if n += recoveryWrite(a); n < stop {
				return false
			}
			d.disk.CrashSectors(func(int, core.LBA, int) bool { return r.Chance(1, 2) })
			return true
		}); !cut {
			d.crashLanding()
			break
		}
		seen.cut++
		d.sayf("a start cut at its write or flush %d: %v", stop, d.last[len(d.last)-1].wrote)
		if d.beyond() {
			seen.beyond++
			return nil
		}
	}
	opened, hurt := false, false
	for n := 1; n <= 5; n++ {
		res, err := d.start(n, opened, hurt)
		if err != nil {
			return fmt.Errorf("%w%s", err, d.said)
		}
		if res.err != nil && !opened {
			seen.refused++
			return nil
		}
		if res.err == nil {
			if !opened {
				seen.opened++
			}
			if !opened || hurt {
				for _, x := range d.recs {
					if res.holds(x.idx) {
						d.held[x.idx] = true
					} else if !x.inUse {
						d.gone[x.idx] = true
						delete(d.held, x.idx)
					}
				}
			}
			opened = true
			for range r.Below(4) {
				idx, it := d.item()
				lane := d.lane()
				d.put(lane, it)
				d.held[idx] = true
				d.sayf("chunk %d acknowledged as LSN %d in lane %d", idx, d.log.DurableLSN(), lane)
			}
			d.note()
			d.crashLanding()
		}
		if n == 1 || hurt || r.Chance(1, 2) {
			heal()
			if hurt = !hurt && r.Chance(1, 2); hurt {
				heal = d.hurtLater()
				seen.later++
			}
		}
	}
	return nil
}

// What a start opened without stays gone at every later one, however many writes came in between and whatever the disk reads by then: no record comes back
// over an acknowledged write or in the place of its LSN, and nothing the index sends reads to is written over.
func TestNoStartBringsBackWhatOneOpenedWithout(t *testing.T) {
	t.Parallel()
	var seen goneSeen
	run := func(seed uint64) {
		if err := runGone(t, seed, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	seeds.Run(t, 1, 100, run)
	met := func() bool {
		return seen.opened > 0 && seen.refused > 0 && seen.unread > 0 && seen.zeros > 0 && seen.cut > 0 && seen.later > 0
	}
	if !seeds.Meet(t, 101, seeds.For(9, 100), met, run) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}
