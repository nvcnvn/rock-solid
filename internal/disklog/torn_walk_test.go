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
	// first is the parts of the header, segment header and record header one after the other, that land each on their own in the first cut,
	// and later those in the ones after it, and in the first where others follow: the sectors of one part hold the same kind of bytes and stand for each other.
	first, later []sectors
}

// sectors is the sectors from lo to before hi of a header.
type sectors struct{ lo, hi int }

var tornShapes = []tornShape{
	{"a header in one sector", 0, false, []sectors{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 5}, {5, 6}, {6, 7}, {7, 8}}, []sectors{{0, 1}, {1, 2}, {2, 7}, {7, 8}}},
	{"a header in three sectors", 30, false, []sectors{{0, 1}, {1, 2}, {2, 3}, {3, 7}, {7, 8}}, []sectors{{0, 1}, {1, 3}, {3, 7}, {7, 8}}},
	{"a header in two blocks", 130, false, []sectors{{0, 1}, {1, 10}, {10, 12}, {12, 15}, {15, 16}}, []sectors{{0, 1}, {1, 10}, {10, 15}, {15, 16}}},
	{"a header in three blocks", 250, false, []sectors{{0, 1}, {1, 9}, {9, 17}, {17, 23}, {23, 24}}, []sectors{{0, 1}, {1, 17}, {17, 23}, {23, 24}}},
	{"opening its segment", 0, true, []sectors{{0, 1}, {1, 7}, {7, 8}, {8, 9}, {9, 10}, {10, 15}, {15, 16}}, []sectors{{0, 8}, {8, 9}, {9, 15}, {15, 16}}},
}

// tornCuts is how many power cuts in a row tear a round at the same place.
const tornCuts = 3

// tornWalk is one shape over one kind of older content. dropped is the versions of the rounds that a start dropped.
type tornWalk struct {
	*harness
	shape   tornShape
	older   string
	what    []string
	lane    disklog.Stream
	between bool
	place   core.LBA
	version uint64
	dropped map[uint64]bool
	starts  int
}

// tornCut is what the disk holds once a power cut has stopped a start.
type tornCut struct {
	img  []byte
	what string
}

// other is the lane that no torn round goes to.
func (w *tornWalk) other() disklog.Stream { return disklog.Hot + disklog.Cold - w.lane }

// one has a round of one block durable.
func (w *tornWalk) one(lane disklog.Stream) {
	w.version++
	it := w.write(7, 1, 7)
	it.Entry.Version = w.version
	w.put(lane, it)
}

// fly leaves the shape's round in flight, and returns what it writes, where, and the version that only this round has. A round of many
// entries fills behind another one, in the other lane, which is acknowledged.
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
		w.submit(w.other(), disklog.Item{Entry: disklog.PunchEntry(1, chunkOf(9), v-1, 0, 1)})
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

func (w *tornWalk) headerSectors() int { return w.shape.first[len(w.shape.first)-1].hi }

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

// landings is every way the parts of a header land, as a bit per sector.
func landings(parts []sectors) (out []uint32) {
	for u := range 1 << len(parts) {
		m := uint32(0)
		for i, p := range parts {
			if u>>i&1 != 0 {
				m |= (1<<p.hi - 1) &^ (1<<p.lo - 1)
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
		w.t.Fatalf("%s, %s: %s; LSN %d, %v, lost %d, LSN %d under no header, %d in doubt; %d acknowledged", strings.Join(w.what, "; "), fmt.Sprintf(format, args...), what, res.durable, res.err, res.lost, res.headerless, len(res.doubted), acked)
	}
	switch {
	case res.err != nil:
		fail("the log does not open")
	case res.lost != 0 || len(res.outranked) > 0:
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

// verdict is what a start must find of a round of which the header's sectors lands landed: kept, when one of the record header is missing
// at most, and in doubt when that is the first. Of a segment's header its first sector will do, or the copy in its last one where
// the first reads as no header. Any other way to land leaves the start free to keep the round or drop it.
func (w *tornWalk) verdict(lands uint32) (kept, doubted bool) {
	record := lands
	if w.shape.opens {
		if lands&1 == 0 && (lands>>7&1 == 0 || w.older == "another log's") {
			return false, false
		}
		record >>= 8
	}
	missing := ^record & (1<<(w.headerSectors()&^7) - 1)
	if w.shape.opens {
		missing = ^record & 0xff
	}
	return missing&1 == 0 && missing&(missing-1) == 0, missing == 1
}

// judge starts the log from what the disk holds, twice where the first start wrote something, and checks each.
func (w *tornWalk) judge(acked, v uint64, lands uint32, data bool, when string) (res *recovered) {
	kept, doubted := w.verdict(lands)
	for start, again := 0, true; again; start++ {
		res = w.recover(disklog.ModeOpen)
		w.starts++
		again = start == 0 && slices.ContainsFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "write ") })
		w.check(res, acked, "%s, start %d", when, start)
		switch {
		case kept && data && res.durable != acked+1:
			w.t.Fatalf("%s; %s, start %d: a round that landed but for a sector is dropped", strings.Join(w.what, "; "), when, start)
		case doubted && (res.durable != acked || !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Version == v })):
			w.t.Fatalf("%s; %s, start %d: LSN %d, %d in doubt: a round that lacks its header's first sector alone is not in doubt", strings.Join(w.what, "; "), when, start, res.durable, len(res.doubted))
		}
	}
	return res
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

// Up to three power cuts in a row, each tearing the round in flight at the same place: every part of each round's header lands or not, over
// zeros, other bytes or another log's header of that size, with another round acknowledged between the cuts or not. Every start opens the log
// with each acknowledged round, loses none, brings no dropped round back, keeps a round that landed but for a sector of its header, or has
// it in doubt if that is the first, and finds the same a second time; and so it does when the first start is cut short at any of its writes.
func TestEveryWayThreeTornHeadersLandOpensTheLog(t *testing.T) {
	t.Parallel()
	for _, shape := range tornShapes {
		for _, older := range []string{"zeros", "other bytes", "another log's"} {
			t.Run(shape.name+" over "+older, func(t *testing.T) {
				t.Parallel()
				starts := 0
				for _, between := range []bool{false, true} {
					if between && shape.entries > 0 {
						// One always goes out ahead of a round of many entries.
						continue
					}
					starts += walkTorn(t, shape, older, between)
				}
				t.Logf("%d starts", starts)
			})
		}
	}
}

func walkTorn(t *testing.T, shape tornShape, older string, between bool) (starts int) {
	cfg := testConfig(16)
	cfg.ReadDepth = 1
	// Only over a segment's header does it matter to a start whether chunk data may lie there.
	cfg.NoSlots = !shape.opens
	w := &tornWalk{harness: smallHarness(t, 32, cfg), shape: shape, older: older, lane: disklog.Hot, between: between, dropped: map[uint64]bool{}}
	w.one(disklog.Hot)
	if shape.opens {
		w.lane = disklog.Cold
	}
	w.tearNext(1)
	return w.starts
}

// lay puts the walk's older content where a round is about to land, sent being what it writes.
func (w *tornWalk) lay(old, sent []byte) {
	switch w.older {
	case "other bytes":
		core.NewRand(3).Fill(old)
	case "another log's":
		copy(old, sent)
		record := old
		if w.shape.opens {
			binary.LittleEndian.PutUint64(old[16:], testLogID+1)
			disklog.FixSegmentCRC(old)
			record = old[core.BlockSize:]
		}
		binary.LittleEndian.PutUint64(record[16:], testLogID+1)
		disklogtest.Seal(record[:int(binary.LittleEndian.Uint16(record[6:]))*core.BlockSize])
	}
}

// tearNext has the cut-th power cut tear the next round every way, and each cut after it the round after that at the same place.
func (w *tornWalk) tearNext(cut int) {
	parts := w.shape.first
	if cut > 1 {
		if parts = w.shape.later; w.between {
			w.one(w.other())
		}
	}
	sent, at, v := w.fly()
	acked := w.acked()
	w.disk.Crash(func(int, core.LBA) bool { return false })
	img := w.read(0, w.disk.Blocks())
	if cut == 1 {
		w.place = at
		w.lay(img[int(at)*core.BlockSize:][:len(sent)], sent)
	} else if at != w.place {
		// The lane went on past a mark, or in a segment that a round before opened.
		return
	}
	version := w.version
	for _, m := range landings(parts) {
		kept, _ := w.verdict(m)
		for _, data := range []bool{true, false} {
			if !data && !kept {
				// The data says nothing of a record whose header never reads.
				continue
			}
			w.what = append(w.what[:cut-1], fmt.Sprintf("another round between %v, sectors %b of round %d landed, its data %v", w.between, m, cut, data))
			w.version = version
			torn := w.tear(img, sent, at, m, data)
			if cut == 1 {
				var after []tornCut
				w.cuts(torn, func(img []byte, what string) { after = append(after, tornCut{img, what}) })
				for _, c := range after {
					w.restore(c.img)
					w.judge(acked, v, m, data, c.what)
				}
			}
			w.restore(torn)
			res := w.judge(acked, v, m, data, "no start cut short")
			if head := w.headerSectors() / 8; res.durable > acked {
				if w.disk.Flush(); !w.shape.opens && !bytes.Equal(w.read(at, uint64(head)), sent[:head*core.BlockSize]) {
					w.t.Fatalf("%s: the header is not on the disk as the log wrote it", strings.Join(w.what, "; "))
				}
				continue
			}
			if cut < tornCuts && slices.Contains(landings(w.shape.later), m) {
				w.dropped[v] = true
				w.tearNext(cut + 1)
				delete(w.dropped, v)
			}
		}
	}
}
