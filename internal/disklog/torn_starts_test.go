package disklog_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// tornDisk is a log of three acknowledged rounds, one to three more in flight when the power goes, and damage. A kind is
// d for a write of a chunk's block, w for one whose header spans two sectors, s for a slot write, b for Raft entries.
type tornDisk struct {
	depth    int
	acked    string // the kinds of the acknowledged rounds
	together bool   // the last two of them went out together
	flight   string
	lanes    string // of the acknowledged rounds and those in flight: hh, hc, or x for lanes taken in turn
	land     []int  // of each round in flight, bit 0 its data, bits 1 and 2 its header's first sector and the rest
	rot      string // the acknowledged LSNs damaged
	how      string // the header's first sector, its LSN, past its first sector, or unread; or a block of data
}

func (d tornDisk) String() string {
	return fmt.Sprintf("commit_depth %d, acknowledged %s (together %v), in flight %s landing %v, lanes %s, rot %q %s", d.depth, d.acked, d.together, d.flight, d.land, d.lanes, d.rot, d.how)
}

func drawTornDisk(r *core.Rand) tornDisk {
	d := tornDisk{depth: []int{1, 2, 4}[r.Below(3)], lanes: []string{"hh", "hc", "x"}[r.Below(3)]}
	d.acked = []string{"ddd", "ddd", "ddb", "dbd"}[r.Below(4)]
	d.together = d.depth > 1 && r.Chance(1, 2)
	for range r.Range(1, uint64(min(d.depth, 3))) {
		k := "dsbw"[r.Below(4)]
		land := []int{0, 1, 6, 7}[r.Below(4)]
		if k == 'w' {
			land = int(r.Below(8))
		}
		d.flight, d.land = d.flight+string(k), append(d.land, land)
	}
	if d.how = []string{"none", "sector", "lsn", "second", "unread", "unread", "data", "data"}[r.Below(8)]; d.how != "none" {
		d.rot = []string{"1", "2", "3", "3", "3", "23"}[r.Below(6)]
	}
	return d
}

func (d tornDisk) item(h *harness, kind byte, idx uint32) disklog.Item {
	v := uint64(idx + 1)
	switch kind {
	case 'w':
		return h.chunkWrite(idx, 0, 200, v)
	case 's':
		return h.whole(idx, v, chunkData(idx, v))
	case 'b':
		return h.blob(disklog.BlobRaftEntries, 9, 600, v)
	}
	if idx < uint32(len(d.acked)) && d.how == "second" {
		return h.chunkWrite(idx, 0, 200, v)
	}
	return h.chunkWrite(idx, 0, 1, v)
}

func (d tornDisk) stream(i int) disklog.Stream {
	if d.lanes == "x" && i%2 == 1 || d.lanes == "hc" && i >= len(d.acked) {
		return disklog.Cold
	}
	return disklog.Hot
}

// diskImage is what a disk holds, so that each start of one damaged disk begins from the same blocks.
type diskImage struct {
	at     []core.LBA
	blocks [][]byte
	bad    []core.LBA
}

func (h *harness) image(bad []core.LBA) diskImage {
	im := diskImage{bad: bad}
	for l := range core.LBA(h.geo.DiskBlocks()) {
		if b := h.disk.Durable(l); b != nil && !isZeroBlock(b) {
			im.at, im.blocks = append(im.at, l), append(im.blocks, b)
		}
	}
	return im
}

func (h *harness) load(im diskImage) {
	h.disk = sim.NewDiskWith(h.geo.DiskBlocks(), tearing())
	for i, l := range im.at {
		h.disk.Put(l, im.blocks[i])
	}
	for _, l := range im.bad {
		h.disk.StickyBad(l, l, sim.FailIO)
	}
}

// build writes the disk, false when its rounds do not all go in flight together.
func (d tornDisk) build(t *testing.T) (*harness, diskImage, bool) {
	cfg := testConfig(0)
	cfg.CommitDepth = d.depth
	segment := uint32(512)
	if strings.Contains(d.flight, "s") {
		segment = 2048
	}
	h := slotHarness(t, segment, 8, cfg)
	h.poolBytes = 12 << 20
	for i := range d.acked {
		h.submit(d.stream(i), d.item(h, d.acked[i], uint32(i)))
		if !d.together || i != 1 {
			h.run()
		}
	}
	at := map[int]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[int(ev.LSN)] = h.geo.LBA(ev.Segment, h.record(ev).Record.Offset)
	}
	type span struct{ head, end, slot core.LBA }
	var spans []span
	for i := range d.flight {
		n, stream := len(h.pending), d.stream(len(d.acked)+i)
		if d.flight[i] == 's' {
			stream = disklog.Hot
		}
		h.submit(stream, d.item(h, d.flight[i], uint32(len(d.acked)+i)))
		var s span
		for _, p := range h.pending[n:] {
			switch {
			case p.act.Kind != core.ActDiskWrite:
			case d.flight[i] == 's' && p.act.Len == core.ChunkSize:
				s.slot = p.act.LBA
			default:
				s.head, s.end = p.act.LBA, p.act.LBA+core.LBA(p.act.Len/core.BlockSize)
				if uint64(s.head)%uint64(h.geo.SegmentBlocks) == 0 {
					s.head++
				}
			}
		}
		if s.head == 0 {
			return nil, diskImage{}, false
		}
		spans = append(spans, s)
	}
	h.stepWrites()
	h.disk.CrashSectors(func(_ int, lba core.LBA, sector int) bool {
		for i, s := range spans {
			switch {
			case lba == s.head && sector == 0:
				return d.land[i]&2 != 0
			case lba == s.head:
				return d.land[i]&4 != 0
			case lba > s.head && lba < s.end, s.slot != 0 && lba >= s.slot && lba < s.slot+core.BlocksPerChunk:
				return d.land[i]&1 != 0
			}
		}
		return true
	})
	var bad []core.LBA
	for _, r := range d.rot {
		l := at[int(r-'0')]
		switch d.how {
		case "sector":
			rotHeader(h, l)
		case "lsn":
			disklogtest.RotHeader(h.disk, l, lsnByte+1, 0xa8)
		case "second":
			disklogtest.RotHeader(h.disk, l, 600, 1)
		case "data":
			h.disk.FlipBit(l+1, 7, 1)
		case "unread":
			bad = append(bad, l)
		}
	}
	return h, h.image(bad), true
}

// judge is what start res of the disk breaks: it kept a round whose data never landed, or dropped an acknowledged chunk
// write with neither a doubt nor a loss. before is the disk's first start, nil for that one itself. A header rotted past its
// first sector reads as a torn one, so its write may go at the first start, and is judged only at the later ones.
func (d tornDisk) judge(res, before *recovered) error {
	if res.err != nil {
		if before != nil {
			return fmt.Errorf("a disk that opened once is refused later: %w", res.err)
		}
		return nil
	}
	for i := range d.flight {
		if d.land[i]&1 == 0 && res.holds(uint32(len(d.acked)+i)) {
			return fmt.Errorf("round %d in flight is kept, whose data never landed", i+1)
		}
	}
	for i := range d.acked {
		idx := uint32(i)
		if d.acked[i] == 'b' || res.accounts(idx) {
			continue
		}
		if d.how == "second" && (before == nil || !before.accounts(idx)) {
			continue
		}
		return fmt.Errorf("acknowledged LSN %d is gone without a doubt", i+1)
	}
	return nil
}

func (r *recovered) holds(idx uint32) bool {
	return slices.ContainsFunc(r.replayed, func(ev disklog.Event) bool {
		return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool {
			return (e.Kind == disklog.EntryWrite || e.Kind == disklog.EntrySlot) && e.Chunk == chunkOf(idx)
		})
	})
}

// accounts reports that r holds the write of chunk idx, LSN idx+1, has it in doubt or says its record is lost.
func (r *recovered) accounts(idx uint32) bool {
	return r.holds(idx) || slices.Contains(lostLSNs(r), uint64(idx+1)) ||
		slices.ContainsFunc(r.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
}

func (r *recovered) String() string {
	if r.err != nil {
		return "refused: " + r.err.Error()
	}
	var doubt []uint32
	for _, e := range r.doubted {
		doubt = append(doubt, e.Chunk.Index)
	}
	return fmt.Sprintf("replayed %v up to %d, lost %v, chunks %v in doubt", r.lsns(), r.durable, lostLSNs(r), doubt)
}

type startsSeen struct{ opened, refused, lost, cuts int }

// startTornDisk damages one drawn disk and starts it three times, a round written before the third; then again with the first
// start cut, and at times the second too, at one of its writes or flushes, any of what it had written landing.
func startTornDisk(t *testing.T, seed uint64, plant func(*harness), seen *startsSeen) error {
	r := core.NewRand(seed)
	d := drawTornDisk(r)
	h, im, ok := d.build(t)
	if !ok {
		return nil
	}
	if plant != nil {
		plant(h)
	}
	var first *recovered
	starts := func(how string) error {
		said := ""
		for start := 1; start <= 3; start++ {
			if start == 3 {
				h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
				h.crashLanding()
			}
			res := h.recover(disklog.ModeOpen)
			said += fmt.Sprintf("\nstart %d: %v", start, res)
			if err := d.judge(res, first); err != nil {
				return fmt.Errorf("%v, %s: %w%s", d, how, err, said)
			}
			if first == nil {
				first = res
			}
			if res.err != nil {
				return nil
			}
			h.crashLanding()
		}
		return nil
	}
	h.load(im)
	if err := starts("no start cut"); err != nil {
		return err
	}
	if first.err != nil {
		seen.refused++
		return nil
	}
	seen.opened++
	seen.lost += len(first.lostRecords)
	for range 2 {
		h.load(im)
		how := ""
		for cut := range r.Range(1, 2) {
			stop, landed := int(r.Range(1, 5)), r.Uint64()
			n := 0
			_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < stop {
					return false
				}
				h.disk.Crash(func(i int, _ core.LBA) bool { return landed>>i&1 != 0 })
				return true
			})
			if !crashed {
				h.crashLanding()
				break
			}
			seen.cuts++
			how += fmt.Sprintf("start %d cut at its write or flush %d, landing %b; ", cut+1, stop, landed&0xff)
			for _, l := range im.bad {
				if slices.Equal(h.disk.Durable(l), im.blocks[slices.Index(im.at, l)]) {
					h.disk.StickyBad(l, l, sim.FailIO) // a write that did not land leaves the block bad
				}
			}
		}
		if err := starts(how); err != nil {
			return err
		}
	}
	return nil
}

// A disk that lost power with rounds in flight, and whose acknowledged records then rotted or failed their reads, says the
// same at every start, whichever of them a power cut ends: it keeps no round whose data never landed, drops no
// acknowledged write without a doubt or a loss, and is never refused once it opened.
func TestATornAndRottedDiskOpensAtEveryStart(t *testing.T) {
	t.Parallel()
	var seen startsSeen
	seeds.Run(t, 1, 100, func(seed uint64) {
		if err := startTornDisk(t, seed, nil, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	if seeds.Default() && (seen.opened == 0 || seen.refused == 0 || seen.lost == 0 || seen.cuts == 0) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}

// The run finds a planted bug of each of its three kinds.
func TestTheTornDiskRunFindsPlantedBugs(t *testing.T) {
	for _, p := range []struct {
		name, want string
		plant      func(*harness)
	}{
		{"a round behind a lost record is taken for whole", "whose data never landed", func(h *harness) { h.plant = disklog.TrustTorn }},
		{"a loss at the log's end takes no mark's word", "refused later", func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"a doubt is kept in memory alone", "gone without a doubt", func(h *harness) { h.cfg.Plants.DoubtInMemory = true }},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			for seed := uint64(1); seed <= 400; seed++ {
				if err := startTornDisk(t, seed, p.plant, &startsSeen{}); err != nil {
					if !strings.Contains(err.Error(), p.want) {
						t.Fatalf("seed %d: %v; want %q", seed, err, p.want)
					}
					t.Logf("seed %d: %v", seed, err)
					return
				}
			}
			t.Fatal("400 seeds found nothing")
		})
	}
}
