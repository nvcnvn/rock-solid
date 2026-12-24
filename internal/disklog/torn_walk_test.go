package disklog_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// smallHarness is slotHarness with 5 segments of blocks blocks and the least memory, so that a test can start it thousands of times.
func smallHarness(t testing.TB, blocks uint32, cfg disklog.Config) *harness {
	t.Helper()
	pool := int(disklog.RecoveryBytes(cfg)) + 1<<18
	h := blankHarness(t, gib, pool, cfg)
	h.poolMem = make([]byte, pool&^(core.BlockSize-1))
	h.geo = disklog.Geometry{SegmentBlocks: blocks, SegmentCount: 5}
	h.disk = sim.NewDiskWith(h.geo.DiskBlocks(), tearing())
	var err error
	if h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, h.formatIO(), &h.out); err != nil {
		t.Fatal(err)
	}
	h.own = h.pool.Live()
	h.absorb()
	h.run()
	h.trace, h.trims, h.trimAt = nil, nil, nil
	return h
}

// tornShape is a round whose header a walk tears: entries punches, or one block written for 0, in a segment open before it or not.
type tornShape struct {
	name    string
	entries int
	opens   bool
	// units is the parts of the header, segment header and record header one after the other, that land each on their own: the sectors
	// of one hold the same kind of bytes and stand for each other.
	units [][2]int
	// every has the first cut land each sector on its own.
	every bool
}

var tornShapes = []tornShape{
	{"a header in one sector", 0, false, [][2]int{{0, 1}, {1, 2}, {2, 7}, {7, 8}}, true},
	{"a header in three sectors", 30, false, [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 7}, {7, 8}}, true},
	{"a header in two blocks", 130, false, [][2]int{{0, 1}, {1, 7}, {7, 8}, {8, 10}, {10, 15}, {15, 16}}, false},
	{"a header in three blocks", 250, false, [][2]int{{0, 1}, {1, 8}, {8, 9}, {9, 16}, {16, 23}, {23, 24}}, false},
	{"opening its segment", 0, true, [][2]int{{0, 1}, {1, 7}, {7, 8}, {8, 9}, {9, 15}, {15, 16}}, false},
}

// tornWalk is one shape over one kind of older content. dropped is the versions of the round that a start dropped.
type tornWalk struct {
	*harness
	shape   tornShape
	older   string
	what    string
	lane    disklog.Stream
	version uint64
	dropped map[uint64]bool
	after   []tornCut
}

// tornCut is what the disk holds once a power cut has stopped a start.
type tornCut struct {
	img  []byte
	what string
}

// one has a round of one block durable.
func (w *tornWalk) one(lane disklog.Stream) {
	w.version++
	it := w.write(7, 1, 7)
	it.Entry.Version = w.version
	w.put(lane, it)
}

// fly leaves the shape's round in flight, and returns what it writes, where, and the version that only this round has. A round of many
// entries fills behind another one, which is acknowledged.
func (w *tornWalk) fly() (sent []byte, at core.LBA, v uint64) {
	w.t.Helper()
	w.version += 2
	v = w.version
	before := w.log.DurableLSN()
	if w.shape.entries == 0 {
		it := w.write(5, 1, 3)
		it.Entry.Version = v
		w.submit(w.lane, it)
	} else {
		w.submit(w.lane, disklog.Item{Entry: disklog.PunchEntry(1, chunkOf(9), v-1, 0, 1)})
		for i := range w.shape.entries {
			// Only the first entry, in the first sector, differs from round to round.
			e := disklog.PunchEntry(1, chunkOf(uint32(i)), 1<<40, uint16(i), 1)
			if i == 0 {
				e.Version = v
			}
			w.submit(w.lane, disklog.Item{Entry: e})
		}
		for w.log.DurableLSN() == before {
			w.step(0)
		}
	}
	for _, p := range w.pending {
		if p.act.Kind == core.ActDiskWrite {
			for _, v := range p.act.Vec {
				sent = append(sent, w.pool.Bytes(v.Buf)[:v.Len]...)
			}
			return sent, p.act.LBA, v
		}
	}
	w.t.Fatal("no round is in flight")
	return nil, 0, 0
}

func (w *tornWalk) headerSectors() int { return w.shape.units[len(w.shape.units)-1][1] }

// tear is the disk image img with the sectors of sent landed at at that lands accepts, and its data blocks if data.
func (w *tornWalk) tear(img, sent []byte, at core.LBA, lands uint32, data bool) []byte {
	img = bytes.Clone(img)
	dst := img[int(at)*core.BlockSize:]
	for s := range w.headerSectors() {
		if lands>>s&1 != 0 {
			copy(dst[s*sim.SectorSize:][:sim.SectorSize], sent[s*sim.SectorSize:])
		}
	}
	if head := w.headerSectors() * sim.SectorSize; data {
		copy(dst[head:], sent[head:])
	}
	return img
}

// masks is every way the parts of the header land.
func (w *tornWalk) masks(every bool) (out []uint32) {
	if every {
		for m := range uint32(1) << w.headerSectors() {
			out = append(out, m)
		}
		return out
	}
	for u := range 1 << len(w.shape.units) {
		m := uint32(0)
		for i, r := range w.shape.units {
			if u>>i&1 != 0 {
				m |= (1<<r[1] - 1) &^ (1<<r[0] - 1)
			}
		}
		out = append(out, m)
	}
	return out
}

func (w *tornWalk) restore(img []byte) {
	w.disk.Flush()
	w.disk.Put(0, img)
}

// check holds a start to what the disk had: every round acknowledged up to acked replays, none is lost, and no dropped one comes back.
func (w *tornWalk) check(res *recovered, acked uint64, format string, args ...any) {
	fail := func(what string) {
		w.t.Helper()
		w.t.Fatalf("%s, %s: %s; LSN %d, %v, lost %d, LSN %d under no header, %d in doubt; %d acknowledged", w.what, fmt.Sprintf(format, args...), what, res.durable, res.err, res.lost, res.headerless, len(res.doubted), acked)
	}
	switch {
	case res.err != nil:
		fail("the log does not open")
	case res.lost != 0:
		fail("an undamaged log reports a loss")
	case res.durable < acked || !slices.Equal(res.lsns(), lsnRange(1, res.durable)):
		fail("an acknowledged round is gone")
	case !w.shape.opens && res.headerless != 0:
		fail("a round is reported under no header of its segment")
	}
	for _, ev := range res.replayed {
		for _, e := range ev.Entries {
			if w.dropped[e.Version] {
				fail(fmt.Sprintf("version %d of a dropped round is back at LSN %d", e.Version, ev.LSN))
			}
		}
	}
}

// kept reports whether the round must be kept: its data and all of each header, but one sector at most, landed.
func (w *tornWalk) kept(lands uint32, data bool) bool {
	missing := func(from, to int) (n int) {
		for s := from; s < to; s++ {
			n += int(^lands >> s & 1)
		}
		return n
	}
	from := 0
	if w.shape.opens {
		from = 8
		// Of a segment's header its first sector will do, or the copy in its last one where the first reads as no header.
		if lands&1 == 0 && (lands>>7&1 == 0 || w.older == "another log's") {
			return false
		}
	}
	return data && missing(from, w.headerSectors()) <= 1
}

// cuts starts the log from img once for each write of the start and each part of that write that a power cut may land, with the start's
// other writes landed or not, and calls next with what the disk holds then.
func (w *tornWalk) cuts(img []byte, next func(img []byte, what string)) {
	for i := 0; ; i++ {
		seen := 0
		for _, part := range []uint8{0x01, 0xfe, 0x80, 0x7f} {
			for _, rest := range []uint8{0, 0xff} {
				w.restore(img)
				cut := false
				w.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
					if cut || a.Kind != core.ActDiskFsync || w.writes == 0 {
						return false
					}
					cut, seen = true, w.writes
					n, last := -1, core.LBA(0)
					w.disk.CrashSectors(func(k int, lba core.LBA, s int) bool {
						if k != n {
							n, last = k, lba
						}
						if k == i {
							return part>>s&1 != 0
						}
						return rest>>s&1 != 0 && last == lba
					})
					next(w.read(0, w.disk.Blocks()), fmt.Sprintf("the start's write %d landing sectors %08b, the others %08b", i, part, rest))
					return true
				})
				if !cut {
					return
				}
			}
		}
		if i+1 >= seen {
			return
		}
	}
}

// Two power cuts in a row, each tearing the round in flight at the same place: of the first round's header and then of the second's every
// part lands or not, over zeros, other bytes or another log's header of that size, with another round acknowledged between the two or not.
// Every start opens the log with each acknowledged round, loses none, brings no dropped round back, keeps a round that landed but for a
// sector of its header, and finds the same a second time; and so it does when the first start is cut short at any of its own writes.
func TestEveryWayTwoTornHeadersLandOpensTheLog(t *testing.T) {
	t.Parallel()
	for _, shape := range tornShapes {
		for _, older := range []string{"zeros", "other bytes", "another log's"} {
			t.Run(shape.name+" over "+older, func(t *testing.T) {
				t.Parallel()
				for _, between := range []bool{false, true} {
					walkTorn(t, shape, older, between)
				}
			})
		}
	}
}

func walkTorn(t *testing.T, shape tornShape, older string, between bool) {
	cfg := testConfig(16)
	cfg.ReadDepth = 1
	// Only over a segment's header does it matter to a start whether chunk data may lie there.
	cfg.NoSlots = !shape.opens
	w := &tornWalk{harness: smallHarness(t, 32, cfg), shape: shape, older: older, lane: disklog.Hot, dropped: map[uint64]bool{}}
	w.one(disklog.Hot)
	other := disklog.Cold
	if shape.opens {
		w.lane, other = disklog.Cold, disklog.Hot
	}
	sent, at, first := w.fly()
	acked := w.log.DurableLSN()
	w.disk.Crash(func(int, core.LBA) bool { return false })
	img := w.read(0, w.disk.Blocks())
	old := img[int(at)*core.BlockSize:][:len(sent)]
	switch older {
	case "other bytes":
		core.NewRand(3).Fill(old)
	case "another log's":
		copy(old, sent)
		record := old
		if shape.opens {
			binary.LittleEndian.PutUint64(old[16:], testLogID+1)
			disklog.FixSegmentCRC(old)
			record = old[core.BlockSize:]
		}
		binary.LittleEndian.PutUint64(record[16:], testLogID+1)
		disklogtest.Seal(record[:int(binary.LittleEndian.Uint16(record[6:]))*core.BlockSize])
	}
	units := w.masks(false)
	for _, m := range w.masks(shape.every) {
		for _, data := range []bool{true, false} {
			if !data && !w.kept(m, true) {
				// The data says nothing of a record whose header never reads.
				continue
			}
			w.what = fmt.Sprintf("between %v, the first round's sectors %b landed, its data %v", between, m, data)
			torn := w.tear(img, sent, at, m, data)
			w.cuts(torn, func(cut []byte, what string) {
				w.after = append(w.after, tornCut{bytes.Clone(cut), what})
			})
			for _, c := range w.after {
				w.restore(c.img)
				res := w.recover(disklog.ModeOpen)
				w.check(res, acked, "%s", c.what)
				if w.kept(m, data) && res.durable != acked+1 {
					t.Fatalf("%s, %s: a round that landed but for a sector is dropped", w.what, c.what)
				}
			}
			w.after = w.after[:0]
			w.restore(torn)
			res := w.recover(disklog.ModeOpen)
			w.check(res, acked, "the first start")
			if keep := res.durable > acked; keep || w.kept(m, data) {
				if !keep {
					t.Fatalf("%s: a round that landed but for a sector is dropped", w.what)
				}
				w.disk.Flush()
				if head := w.headerSectors() / 8; !bytes.Equal(w.read(at, uint64(head)), sent[:head*core.BlockSize]) && !shape.opens {
					t.Fatalf("%s: the header is not on the disk as the log wrote it", w.what)
				}
				continue
			}
			if !slices.Contains(units, m) {
				continue
			}
			w.dropped[first] = true
			w.second(other, between, acked)
			clear(w.dropped)
		}
	}
}

// second tears another round at the place of the first, which a start dropped.
func (w *tornWalk) second(other disklog.Stream, between bool, acked uint64) {
	if between {
		w.one(other)
	}
	sent, at, _ := w.fly()
	if w.shape.opens && uint32(at)%w.geo.SegmentBlocks != 0 {
		// The first round's segment header landed, and this one goes on in its segment.
		return
	}
	acked = w.log.DurableLSN()
	w.disk.Crash(func(int, core.LBA) bool { return false })
	img := w.read(0, w.disk.Blocks())
	for _, m := range w.masks(false) {
		for _, data := range []bool{true, false} {
			if !data && !w.kept(m, true) {
				// The data says nothing of a record whose header never reads.
				continue
			}
			w.restore(w.tear(img, sent, at, m, data))
			for start, again := 0, true; again; start++ {
				res := w.recover(disklog.ModeOpen)
				// A start that wrote nothing leaves the next one the same disk.
				again = start == 0 && slices.ContainsFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "write ") })
				w.check(res, acked, "the second round's sectors %b landed at %d, its data %v, start %d", m, at, data, start)
				if w.kept(m, data) && res.durable != acked+1 {
					w.t.Fatalf("%s, the second round's sectors %b landed at %d: dropped, though it landed but for a sector: %+v", w.what, m, at, res.trace)
				}
			}
		}
	}
}
