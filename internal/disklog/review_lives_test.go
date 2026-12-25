package disklog_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// livesItem is one item of a disk that lives through many power cuts. lsn is 0 until a round of it is known durable; said is what the
// last whole start since the fault said of it.
type livesItem struct {
	id      uint32
	kind    byte
	lsn     uint64
	acked   bool
	said    string
	dropped bool
	// until is the first LSN of the log the start that put it in doubt resumed: its mark counts until the replay floor is there.
	until uint64
}

type livesPlace struct {
	at     core.LBA
	header uint64
	blocks uint64
}

// livesRun is a log that goes through several lives, each of acknowledged rounds, rounds in flight and a power cut landing any sectors,
// and of starts cut at any write; one sector of the disk rots once, at any point between them.
type livesRun struct {
	*harness
	r         *core.Rand
	depth     int
	items     []*livesItem
	places    []livesPlace
	next      uint32
	faults    int
	hit       string
	said      []string
	floor     uint64
	checked   int
	manifests []uint64
}

func (l *livesRun) submitOne() {
	l.next++
	it := &livesItem{id: l.next, kind: "ddddbbwws"[l.r.Below(9)]}
	lane := []disklog.Stream{disklog.Hot, disklog.Hot, disklog.Cold}[l.r.Below(3)]
	v := uint64(it.id)
	l.items = append(l.items, it)
	switch it.kind {
	case 'd':
		l.submit(lane, l.chunkWrite(it.id, 0, 1, v))
	case 'w':
		l.submit(lane, l.chunkWrite(it.id, 0, uint16(l.r.Range(100, 250)), v))
	case 'b':
		l.submit(lane, l.blob(disklog.BlobRaftEntries, 1000+it.id, int(l.r.Range(1, 9000)), v))
	case 's':
		l.submit(disklog.Hot, l.whole(it.id, v, chunkData(it.id, v)))
	}
}

func (it *livesItem) in(es []disklog.Entry) bool {
	return slices.ContainsFunc(es, func(e disklog.Entry) bool {
		if it.kind == 'b' {
			return e.Kind == disklog.EntryBlob && e.Owner == 1000+it.id
		}
		return (e.Kind == disklog.EntryWrite || e.Kind == disklog.EntrySlot) && e.Chunk == chunkOf(it.id) && e.Version == uint64(it.id)
	})
}

// note takes what the log acknowledged.
func (l *livesRun) note() {
	for _, ev := range l.eventsOf(disklog.Durable) {
		for _, it := range l.items {
			if it.lsn == 0 && it.in(ev.Entries) {
				it.lsn, it.acked = ev.LSN, true
			}
		}
		l.place(ev.LBA, uint64(ev.HeaderBlocks), uint64(l.record(ev).Layout.Blocks()))
	}
	l.events = nil
}

func (l *livesRun) place(at core.LBA, header, blocks uint64) {
	p := livesPlace{at, header, blocks}
	l.places = append(slices.DeleteFunc(l.places, func(q livesPlace) bool { return q.at == at }), p)
	if len(l.places) > 9 {
		l.places = l.places[1:]
	}
}

func (l *livesRun) cut() {
	for _, p := range l.pending {
		if p.act.Kind == core.ActDiskWrite {
			n := uint64(p.act.Len / core.BlockSize)
			l.place(p.act.LBA, 1, n)
		}
	}
	for range l.r.Below(uint64(len(l.pending) + 1)) {
		l.step(0)
	}
	l.note()
	how := l.r.Below(4)
	l.disk.CrashSectors(func(i int, _ core.LBA, s int) bool {
		switch how {
		case 0:
			return false
		case 1:
			return l.r.Chance(1, 2)
		case 2:
			return l.r.Chance(7, 8)
		}
		return i%2 == 0
	})
}

func (l *livesRun) rot(f int) {
	if f <= l.faults || len(l.places) == 0 {
		return
	}
	l.faults++
	p := l.places[l.r.Below(uint64(len(l.places)))]
	at, n := p.at, p.blocks
	if l.r.Chance(2, 3) {
		n = p.header
	}
	s := int(l.r.Below(n * 8))
	how := []string{"a bit", "zeros", "other bytes"}[l.r.Below(3)]
	l.damageSector(l.r, at, s, sectorDamage[how])
	l.hit = fmt.Sprintf("sector %d from LBA %d reads %s", s, at, how)
	l.said = append(l.said, "rot: "+l.hit)
	for _, it := range l.items {
		it.said = ""
	}
}

// misread has one start or more, some cut, read a block of the log as damaged, in one sector or whole, and those after read it
// well again but where a start wrote over it.
func (l *livesRun) misread(f int) error {
	if l.faults >= f || len(l.places) == 0 {
		return l.start(f)
	}
	l.faults++
	p := l.places[l.r.Below(uint64(len(l.places)))]
	n := p.blocks
	if l.r.Chance(3, 4) {
		n = p.header
	}
	at := p.at + core.LBA(l.r.Below(n))
	sound := l.read(at, 1)
	how := l.r.Below(2)
	if how == 0 {
		defer l.failReads(at)()
	}
	for range how {
		l.damageSector(l.r, at, int(l.r.Below(8)), sectorDamage[[]string{"a bit", "zeros", "other bytes"}[l.r.Below(3)]])
	}
	wrong := l.read(at, 1)
	l.said = append(l.said, fmt.Sprintf("LBA %d misreads, %d sectors", at, how))
	for _, it := range l.items {
		it.said = ""
	}
	err := l.start(f)
	l.disk.Flush()
	if bytes.Equal(l.read(at, 1), wrong) {
		l.disk.Put(at, sound)
		l.said = append(l.said, "it reads well again")
	}
	if errors.Is(err, core.DiskIO) && how == 0 || errors.Is(err, disklog.ErrCorrupt) && (how == 0 || uint32(at)%l.geo.SegmentBlocks == 0) {
		// It refuses the disk, which costs nothing once the block reads well.
		l.failWhen = nil
		return l.start(f)
	}
	return err
}

// start recovers, cut at some writes first, and judges the start that ends.
func (l *livesRun) start(f int) error {
	for range l.r.Below(3) {
		stop, n := int(l.r.Range(1, 8)), 0
		_, crashed := l.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if n += recoveryWrite(a); n < stop {
				return false
			}
			l.disk.CrashSectors(func(int, core.LBA, int) bool { return l.r.Chance(1, 2) })
			return true
		})
		if crashed {
			l.said = append(l.said, fmt.Sprintf("start cut at write %d", stop))
			if l.r.Chance(1, 4) {
				l.rot(f)
			}
			continue
		}
		l.crashLanding()
	}
	res := l.recover(disklog.ModeOpen)
	l.said = append(l.said, res.String())
	return l.check(res)
}

func (l *livesRun) check(res *recovered) error {
	var corrupt *disklog.CorruptError
	if errors.As(res.err, &corrupt) && slices.Contains(l.manifests, corrupt.LSN) {
		return errManifest
	}
	if res.err != nil {
		return fmt.Errorf("the disk does not open: %w", res.err)
	}
	l.checked++
	for _, ix := range res.loaded.Indexes {
		l.floor = max(l.floor, ix.ReplayLSN)
	}
	lost := lostLSNs(res)
	if len(lost) > 0 && l.faults == 0 {
		return fmt.Errorf("an undamaged log calls %v lost", lost)
	}
	for _, x := range lost {
		if x > l.floor && !slices.ContainsFunc(l.items, func(it *livesItem) bool { return it.lsn == x && !it.dropped }) && x > res.durable {
			return fmt.Errorf("LSN %d lost past the end", x)
		}
	}
	for _, it := range l.items {
		said := ""
		at := slices.IndexFunc(res.replayed, func(ev disklog.Event) bool { return it.in(ev.Entries) })
		switch {
		case at >= 0:
			said = "replayed"
		case it.lsn != 0 && slices.Contains(lost, it.lsn):
			said = "lost"
		case it.kind != 'b' && it.in(res.doubted):
			said = "in doubt"
		}
		if it.dropped {
			if said == "replayed" {
				return fmt.Errorf("item %d (%c), which a start dropped, is back at LSN %d", it.id, it.kind, res.replayed[at].LSN)
			}
			if it.said == "in doubt" && said == "" && l.floor < it.until {
				return fmt.Errorf("item %d (%c), in doubt at a start, is in no doubt at a later one", it.id, it.kind)
			}
			continue
		}
		if it.lsn != 0 && it.lsn <= l.floor {
			continue
		}
		switch {
		case it.kind == 'b' && it.said == "lost" && said == "replayed":
			// Only its halted replica would have needed it.
		case it.said != "" && said != it.said:
			return fmt.Errorf("item %d (%c, LSN %d): a start said %q and a later one %q", it.id, it.kind, it.lsn, it.said, said)
		case said == "" && it.acked && (it.kind != 'b' || l.faults == 0):
			return fmt.Errorf("item %d (%c, LSN %d) was acknowledged and is gone without a word", it.id, it.kind, it.lsn)
		case said == "":
			it.dropped = true
		case said == "in doubt" && !it.acked, said == "in doubt" && it.lsn > res.durable:
			it.dropped, it.until = true, res.durable+1
		}
		if at >= 0 {
			if it.acked && it.lsn != res.replayed[at].LSN {
				return fmt.Errorf("item %d moved from LSN %d to %d", it.id, it.lsn, res.replayed[at].LSN)
			}
			it.lsn, it.acked = res.replayed[at].LSN, true
		}
		it.said = said
	}
	return nil
}

func livesOf(t *testing.T, seed uint64, faults int, misread bool, plant func(*harness)) error {
	r := core.NewRand(seed)
	cfg := testConfig(0)
	cfg.CommitDepth = []int{1, 2, 2, 3, 4}[r.Below(5)]
	l := &livesRun{harness: slotHarness(t, 2048, 16, cfg), r: r, depth: cfg.CommitDepth}
	l.poolMem = make([]byte, 48<<20)
	if plant != nil {
		plant(l.harness)
	}
	fail := func(err error) error {
		if errors.Is(err, errManifest) {
			return nil
		}
		return fmt.Errorf("depth %d: %w\n%s", l.depth, err, strings.Join(l.said, "\n"))
	}
	for life := range int(r.Range(2, 6)) {
		for range r.Below(4) {
			for range r.Range(1, uint64(l.depth)) {
				l.submitOne()
			}
			l.run()
		}
		if r.Chance(1, 8) {
			l.note()
			l.manifests = append(l.manifests, l.log.DurableLSN()+1, l.log.DurableLSN()+2)
			l.checkpointRuns(nil, 1)
			l.manifests = append(l.manifests, l.log.Manifest().LSN)
			if r.Chance(1, 2) {
				l.nameManifest()
			}
			l.said = append(l.said, "checkpoint")
		}
		l.note()
		for range r.Below(uint64(l.depth) + 1) {
			l.submitOne()
		}
		l.said = append(l.said, fmt.Sprintf("life %d: acknowledged up to %d", life, l.log.DurableLSN()))
		l.cut()
		for range r.Range(1, 3) {
			if misread && r.Chance(1, 2) {
				if err := l.misread(faults); err != nil {
					return fail(err)
				}
			} else if !misread && r.Chance(1, 3) {
				l.rot(faults)
			}
			if err := l.start(faults); err != nil {
				return fail(err)
			}
			if r.Chance(1, 2) {
				l.crashLanding()
			} else {
				break
			}
		}
		if l.log == nil || l.disk == nil {
			return nil
		}
		if err := l.start(faults); err != nil {
			return fail(err)
		}
	}
	return nil
}

// A log lives through several power cuts, some of its starts cut short too, and at most one of its sectors rots.
func TestReviewManyLivesWithOneRottedSectorForgetNothing(t *testing.T) {
	seeds.Run(t, 1, 200, func(seed uint64) {
		if err := livesOf(t, seed, int(seed%4+3)/4, false, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The same log, one block of which one start misreads, or cannot read, and later ones read well: what a start said stands at every later one.
func TestReviewManyLivesWithOneMisreadBlockForgetNothing(t *testing.T) {
	seeds.Run(t, 1, 200, func(seed uint64) {
		if err := livesOf(t, seed, 1, true, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// errManifest ends a run whose rot hit the manifest a segment header names, which fails a disk.
var errManifest = errors.New("the manifest rotted")
