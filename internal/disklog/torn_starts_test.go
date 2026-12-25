package disklog_test

import (
	"errors"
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

// tornDisk is a log of three acknowledged rounds, up to three more in flight when the power goes, and damage. A kind is
// d for a write of a chunk's block, w for one whose header spans two sectors, s for a slot write, b for Raft entries.
type tornDisk struct {
	depth    int
	acked    string // the kinds of the acknowledged rounds
	together bool   // the last two of them went out together
	flight   string
	lanes    string     // of the acknowledged rounds and those in flight: hh, hc, or x for lanes taken in turn
	land     []int      // of each round in flight, bit 0 its data, bits 1 and 2 its header's first sector and the rest
	rot      [3]rotKind // of each acknowledged round
	// proven is the newest LSN that what is left of the headers names durable.
	proven uint64
}

type rotKind string

const (
	rotNone   rotKind = ""
	rotSector rotKind = "first sector" // of the header, which still names its place
	rotLSN    rotKind = "LSN"
	rotFirst  rotKind = "first sector gone"
	rotLater  rotKind = "a later sector" // of the header
	rotTwo    rotKind = "two later sectors"
	rotUnread rotKind = "header unread"
	rotData   rotKind = "data"
)

func (d tornDisk) String() string {
	return fmt.Sprintf("commit_depth %d, acknowledged %s (together %v) up to LSN %d proven, in flight %s landing %v, lanes %s, rot %q", d.depth, d.acked, d.together, d.proven, d.flight, d.land, d.lanes, d.rot)
}

func drawTornDisk(r *core.Rand) tornDisk {
	d := tornDisk{depth: []int{1, 2, 2, 4}[r.Below(4)], lanes: []string{"hh", "hc", "x"}[r.Below(3)]}
	d.acked = []string{"ddd", "ddb", "dbd", "dbd", "dbd", "bdd", "bdd", "dbb", "dwb", "dsd"}[r.Below(10)]
	d.together = d.depth > 1 && r.Chance(3, 4)
	for range r.Below(uint64(min(d.depth, 3)) + 1) {
		k := "ddbbws"[r.Below(6)]
		land := []int{0, 1, 0, 1, 4, 5, 6, 6, 6, 7}[r.Below(10)]
		if k == 'w' {
			land = int(r.Below(8))
		}
		d.flight, d.land = d.flight+string(k), append(d.land, land)
	}
	for range []int{0, 1, 1, 1, 2, 2, 2, 3}[r.Below(8)] {
		i := []int{0, 0, 1, 1, 1, 2, 2, 2}[r.Below(8)]
		kinds := []rotKind{rotData, rotData, rotUnread, rotUnread, rotSector, rotLSN, rotFirst, rotLater, rotTwo}
		if d.acked[i] == 'b' {
			kinds = []rotKind{rotData, rotData, rotData, rotUnread, rotSector, rotFirst}
		}
		d.rot[i] = kinds[r.Below(uint64(len(kinds)))]
	}
	if i := strings.IndexByte(d.acked, 'b'); i >= 0 && i < 2 && r.Chance(1, 4) {
		// A rotted Raft round, and behind it a record that is whole or hidden, at times with nothing in flight that would prove either.
		d.rot[i], d.rot[2] = rotData, []rotKind{rotNone, rotUnread}[r.Below(2)]
		if r.Chance(1, 2) {
			d.flight, d.land = "", nil
		}
	}
	for i, how := range d.rot {
		switch {
		case how == rotSector && (d.acked[i] == 'w' || d.acked[i] == 's'):
			d.rot[i] = rotTwo // with the parity gone too, the header reads as one torn past its first sector
		case (how == rotLater || how == rotTwo) && d.acked[i] == 'd':
			d.acked = d.acked[:i] + "w" + d.acked[i+1:]
		}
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
func (d *tornDisk) build(t *testing.T) (*harness, diskImage, bool) {
	cfg := testConfig(0)
	cfg.CommitDepth = d.depth
	segment := uint32(512)
	if strings.Contains(d.acked+d.flight, "s") {
		segment = 2048
	}
	h := slotHarness(t, segment, 8, cfg)
	h.poolBytes = 12 << 20
	slots := map[int]core.LBA{}
	for i := range d.acked {
		n, stream := len(h.pending), d.stream(i)
		if d.acked[i] == 's' {
			stream = disklog.Hot
		}
		h.submit(stream, d.item(h, d.acked[i], uint32(i)))
		for _, p := range h.pending[n:] {
			if p.act.Kind == core.ActDiskWrite && isSlotWrite(p.act) {
				slots[i] = p.act.LBA
			}
		}
		if !d.together || i != 1 {
			h.run()
		}
	}
	at := make([]core.LBA, len(d.acked))
	for _, ev := range h.eventsOf(disklog.Durable) {
		rec := h.record(ev).Record
		i := int(ev.LSN) - 1
		if at[i] = h.geo.LBA(ev.Segment, rec.Offset); d.rot[i].headerReads() {
			d.prove(rec)
		}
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
	for i, s := range spans {
		// A header without its first sector is rebuilt, and of one within a sector that sector is all there is. A slot write's
		// header takes two blocks, the second of which lands as data does, and past a damaged header a start does not find one rebuilt.
		if hdr, err := h.headerAt(s.head); err != nil {
			t.Fatal(err)
		} else if d.land[i]&4 != 0 && (d.flight[i] != 's' || d.land[i] == 7) || d.land[i]&2 != 0 && (d.flight[i] == 'd' || d.flight[i] == 'b') {
			d.prove(hdr.Record)
		}
	}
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
	for i, how := range d.rot {
		l := at[i]
		switch how {
		case rotSector:
			rotHeader(h, l)
		case rotLSN:
			disklogtest.RotHeader(h.disk, l, lsnByte+1, 0xa8)
		case rotFirst:
			h.damageSector(core.NewRand(1), l, 0, sectorDamage["zeros"])
		case rotLater:
			h.disk.FlipBit(l, 600, 1)
		case rotTwo:
			disklogtest.RotHeader(h.disk, l, 600, 1)
		case rotUnread:
			bad = append(bad, l)
		case rotData:
			if d.acked[i] == 's' {
				l = slots[i] - 1
			}
			h.disk.FlipBit(l+1, 7, 1)
		}
	}
	return h, h.image(bad), true
}

// headerReads reports a header a start reads, as it is or set right.
func (k rotKind) headerReads() bool {
	return k == rotNone || k == rotData || k == rotFirst || k == rotLater
}

// prove takes the word of the header of rec, which a start reads, that an LSN was durable: a round goes out only once the one
// commit_depth before it is.
func (d *tornDisk) prove(rec disklog.Record) {
	d.proven = max(d.proven, rec.Durable, rec.LSN-min(rec.LSN, uint64(d.depth)))
}

// excused reports that start res may leave out acknowledged round i without a word (docs/design/disk-recovery.md). Nothing proves the
// round durable, and it or one before it that nothing proves either looks as a round in flight does that the power cut tore: its
// header has two damaged sectors, or the log ends before it and round i, whose own header does not read or which holds Raft
// entries, can't be in doubt. Or the header of either does not read, and the start calls another record lost that may have named any chunk,
// so that its owner takes the disk's word for no chunk.
func (d *tornDisk) excused(i int, res *recovered) bool {
	unknown, hidden := !d.rot[i].headerReads(), false
	for k := int(d.proven); k <= i; k++ {
		hidden = hidden || !d.rot[k].headerReads()
		if how := d.rot[k]; how == rotTwo || (how == rotFirst || how == rotData) && (d.acked[i] == 'b' || unknown) {
			return true
		}
	}
	return hidden && slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return !l.OnlyBlobs() })
}

// judge is what start res of the disk breaks, before being the first start since the last cut one, nil for that one itself. Every
// acknowledged round is replayed, lost or, a chunk's write, in doubt, unless excused; none but a damaged one is lost, and none that
// was in flight; no round in flight is kept whose data never landed; only an unreadable block fails a start, and none of a disk that opened.
// What one start said of a round, each later one says too.
func (d *tornDisk) judge(res, before *recovered, opened bool) error {
	if res.err != nil {
		var unread *disklog.UnreadError
		switch {
		case opened || before != nil:
			return fmt.Errorf("a disk that opened once is refused later: %w", res.err)
		case !errors.As(res.err, &unread) || !slices.Contains(d.rot[min(d.proven, 3):], rotUnread):
			return fmt.Errorf("a disk that could open is refused: %w", res.err)
		}
		return nil
	}
	for i := range d.flight {
		switch idx := uint32(len(d.acked) + i); {
		case d.land[i]&1 == 0 && res.holds(idx):
			return fmt.Errorf("round %d in flight is kept, whose data never landed", i+1)
		case before != nil && res.holds(idx) != before.holds(idx):
			return fmt.Errorf("round %d in flight is kept at one start and not at another", i+1)
		}
	}
	for _, l := range lostLSNs(res) {
		if l > uint64(len(d.acked)) || d.rot[l-1] == rotNone || d.rot[l-1] == rotLater {
			return fmt.Errorf("LSN %d is called lost, which never was durable or is whole", l)
		}
	}
	for i := range d.acked {
		said := res.says(d.acked[i], uint32(i))
		if said == "" && !d.excused(i, res) {
			return fmt.Errorf("acknowledged LSN %d is gone without a word", i+1)
		}
		if before != nil && said != before.says(d.acked[i], uint32(i)) {
			return fmt.Errorf("acknowledged LSN %d: a start said %q, and a later one %q", i+1, before.says(d.acked[i], uint32(i)), said)
		}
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

// holdsRaft reports that r replays Raft entries at lsn, which a later round may have been given.
func (r *recovered) holdsRaft(lsn uint64) bool {
	return slices.ContainsFunc(r.replayed, func(ev disklog.Event) bool {
		return ev.LSN == lsn && slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Kind == disklog.EntryBlob })
	})
}

// says is what start r says of the acknowledged round of chunk idx, LSN idx+1, "" for nothing.
func (r *recovered) says(kind byte, idx uint32) string {
	lsn := uint64(idx + 1)
	switch {
	case slices.Contains(lostLSNs(r), lsn):
		return "lost"
	case kind != 'b' && r.holds(idx), kind == 'b' && r.holdsRaft(lsn):
		return "replayed"
	case slices.ContainsFunc(r.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) }):
		return "in doubt"
	}
	return ""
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

// recoveryWrite is 1 for a write or a flush of recovery's own, not the flush it begins with.
func recoveryWrite(a core.Action) int {
	if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
		return 0
	}
	return 1
}

type startsSeen struct{ opened, refused, lost, cuts int }

// startTornDisk damages one drawn disk and starts it three times, a round written before the third; then again with the first
// start cut at each of its writes and flushes in turn, and at times the second too, any of what it had written landing.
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
	opened := false
	starts := func(how string) (first *recovered, err error) {
		said := ""
		for start := 1; start <= 3; start++ {
			if start == 3 {
				h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
				h.crashLanding()
			}
			res := h.recover(disklog.ModeOpen)
			said += fmt.Sprintf("\nstart %d: %v", start, res)
			if err := d.judge(res, first, opened); err != nil {
				return nil, fmt.Errorf("%v, %s: %w%s", d, how, err, said)
			}
			if first == nil {
				first = res
			}
			if res.err != nil {
				break
			}
			h.crashLanding()
		}
		return first, nil
	}
	h.load(im)
	first, err := starts("no start cut")
	if err != nil {
		return err
	}
	if first.err != nil {
		seen.refused++
		return nil
	}
	opened = true
	seen.opened++
	seen.lost += len(first.lostRecords)
	writes := 0
	h.load(im)
	h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool { writes += recoveryWrite(a); return false })
	for at := 1; at <= min(writes, 4) && writes > 1; at++ {
		h.load(im)
		how := ""
		for cut := range r.Range(1, 2) {
			stop := at
			if cut > 0 {
				stop = int(r.Range(1, uint64(writes)))
			}
			landed, n := r.Uint64(), 0
			_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if n += recoveryWrite(a); n < stop {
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
		if _, err := starts(how); err != nil {
			return err
		}
	}
	return nil
}

// A disk that lost power with rounds in flight, and up to three of whose acknowledged records then rotted or failed their reads, each
// its own way, says the same at every start, whichever of them a power cut ends (judge).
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

// The run finds each planted bug within the seeds of scripts/seeds.sh.
func TestTheTornDiskRunFindsPlantedBugs(t *testing.T) {
	for _, p := range []struct {
		name, want string
		plant      func(*harness)
	}{
		{"a round behind a lost record is taken for whole", "whose data never landed", func(h *harness) { h.plant = disklog.TrustTorn }},
		{"a loss at the log's end takes no mark's word", "a disk that opened once is refused later", func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"a doubt is kept in memory alone", "gone without a word", func(h *harness) { h.cfg.Plants.DoubtInMemory = true }},
		{"headers are erased before the marks are flushed", "gone without a word", func(h *harness) { h.plant = disklog.ErasesAtOnce }},
		{"one LSN's word has all missing behind it lost", "a disk that could open is refused", func(h *harness) { h.plant = disklog.OneWordForAll }},
		{"an unreadable block behind a lost Raft round is passed", "gone without a word", func(h *harness) { h.plant = disklog.PassUnread }},
		{"the header that alone proves a kept record is erased", "a start said", func(h *harness) { h.plant = disklog.ForgetKept }},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			for seed := uint64(1); seed <= 500; seed++ {
				if err := startTornDisk(t, seed, p.plant, &startsSeen{}); err != nil {
					if !strings.Contains(err.Error(), p.want) {
						t.Fatalf("seed %d: %v; want %q", seed, err, p.want)
					}
					t.Logf("seed %d: %v", seed, err)
					return
				}
			}
			t.Fatal("500 seeds found nothing")
		})
	}
}
