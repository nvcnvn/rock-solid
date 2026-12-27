package disklog_test

import (
	"bytes"
	"fmt"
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
	// live is what the blocks the index sends reads to held before the first start.
	live map[core.LBA][]byte
	next uint32
	said string
}

// goneRec is a record of one chunk's write: its header's block, and those of its data.
type goneRec struct {
	idx         uint32
	head        core.LBA
	first, last core.LBA
	inUse, torn bool
}

type goneSeen struct{ opened, refused, unread, zeros, cut int }

func (d *goneDisk) sayf(f string, a ...any) { d.said += fmt.Sprintf("\n"+f, a...) }

// item is the write of a new chunk, at times with a header of two sectors.
func (d *goneDisk) item() (uint32, disklog.Item) {
	d.next++
	return d.next, d.chunkWrite(d.next, 0, []uint16{1, 1, 1, 2, 3, 120}[d.r.Below(6)], uint64(d.next))
}

func (d *goneDisk) lane() disklog.Stream {
	return []disklog.Stream{disklog.Hot, disklog.Cold}[d.r.Below(2)]
}

// note keeps the record a durable or replayed event names.
func (d *goneDisk) note() {
	for _, ev := range d.eventsOf(disklog.Durable) {
		if len(ev.Entries) != 1 || ev.Entries[0].Kind != disklog.EntryWrite || ev.Entries[0].Chunk.Index < 1000 || slices.ContainsFunc(d.recs, func(x goneRec) bool { return x.head == ev.LBA }) {
			continue
		}
		first := ev.LBA + core.LBA(ev.HeaderBlocks)
		d.recs = append(d.recs, goneRec{idx: ev.Entries[0].Chunk.Index, head: ev.LBA, first: first, last: first + core.LBA(ev.Entries[0].Count) - 1})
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
	zeroed := false
	for range d.r.Range(1, 4) {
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
			d.wrong[x.head] = d.damaged(x.head)
		case k == 7:
			d.disk.FlipBit(x.first, 7, 1)
		case k == 8:
			fail = append(fail, seg)
			if d.r.Chance(1, 2) {
				fail = append(fail, x.head)
			}
		}
	}
	if zeroed {
		// A header the drive returns zeros for behind one that does not read in its segment is the end of what a start can know.
		for z, b := range d.wrong {
			seg := func(l core.LBA) core.LBA { return l / core.LBA(d.geo.SegmentBlocks) }
			behind := func(l core.LBA) bool { return seg(l) == seg(z) && l < z }
			if isZeroBlock(b) && (slices.ContainsFunc(fail, behind) || slices.ContainsFunc(d.recs, func(x goneRec) bool {
				return behind(x.head) && (d.wrong[x.head] != nil || x.torn)
			})) {
				delete(d.wrong, z)
			}
		}
	}
	d.sayf("reads of %v fail, %d blocks read as other bytes", fail, len(d.wrong))
	h := d.failReads(fail...)
	return func() { h(); clear(d.wrong) }
}

// start opens the disk and holds it to what the starts before said.
func (d *goneDisk) start(n int, opened bool) (*recovered, error) {
	res := d.recover(disklog.ModeOpen)
	d.sayf("start %d: %v", n, res)
	if res.err != nil {
		if opened {
			return res, fmt.Errorf("the disk that served is refused: %w", res.err)
		}
		return res, nil
	}
	for l, b := range d.live {
		if _, err := d.headerAt(l); err != nil && !bytes.Equal(d.disk.Durable(l), b) { // a header may be set right
			return res, fmt.Errorf("block %d, which the index sends reads to, was written over", l)
		}
	}
	for idx := range d.gone {
		if res.holds(idx) {
			return res, fmt.Errorf("chunk %d is back, which an earlier start opened without", idx)
		}
	}
	for idx := range d.held {
		if !res.holds(idx) {
			return res, fmt.Errorf("chunk %d is gone, which was acknowledged since or replayed before", idx)
		}
	}
	return res, nil
}

func runGone(t *testing.T, seed uint64, seen *goneSeen) error {
	r := core.NewRand(sim.Salted(seed))
	cfg := testConfig(0)
	cfg.CommitDepth = []int{1, 2, 2, 4}[r.Below(4)]
	d := &goneDisk{harness: slotHarness(t, []uint32{256, 1024}[r.Below(2)], 16, cfg), r: r, held: map[uint32]bool{}, gone: map[uint32]bool{}, live: map[core.LBA][]byte{}, next: 1000}
	d.poolBytes = 12 << 20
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
		d.sayf("a start cut at its write or flush %d", stop)
	}
	opened := false
	for n := 1; n <= 4; n++ {
		res, err := d.start(n, opened)
		if err != nil {
			return fmt.Errorf("%w%s", err, d.said)
		}
		if res.err != nil {
			seen.refused++
			return nil
		}
		if !opened {
			seen.opened++
			for _, x := range d.recs {
				if res.holds(x.idx) {
					d.held[x.idx] = true
				} else if !x.inUse {
					d.gone[x.idx] = true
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
		d.crashLanding()
		if n == 1 || r.Chance(1, 2) {
			heal()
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
		return seen.opened > 0 && seen.refused > 0 && seen.unread > 0 && seen.zeros > 0 && seen.cut > 0
	}
	if !seeds.Meet(t, 101, seeds.For(9, 100), met, run) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}
