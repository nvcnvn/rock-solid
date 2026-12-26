package disklog_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// placesLog is a log of acknowledged writes of one block, LSN i+1 in lane lanes[i], of which those of bad fail the
// reads of their headers for a while, and one, unless 0, rotted in its data.
type placesLog struct {
	depth  int
	lanes  string
	paired bool // LSNs 2 and 3 went out together, and 4 and 5
	full   bool // commit_depth rounds went out together each time
	bad    []uint64
	rotted uint64
	raft   uint64
	at     map[uint64]core.LBA
	was    map[core.LBA][]byte
}

func (p *placesLog) String() string {
	return fmt.Sprintf("commit_depth %d, lanes %s (paired %v), headers of LSNs %v unreadable, data of %d rotted, %d a Raft round", p.depth, p.lanes, p.paired, p.bad, p.rotted, p.raft)
}

func (p *placesLog) build(t *testing.T) (*harness, diskImage) {
	cfg := testConfig(8)
	cfg.CommitDepth, cfg.ReadDepth = p.depth, 4
	h := slotHarness(t, 64, 12, cfg)
	h.poolBytes = 5 << 20
	for i, l := range p.lanes {
		s := disklog.Hot
		if l == 'c' {
			s = disklog.Cold
		}
		if it := h.chunkWrite(uint32(i), 0, 1, uint64(i+1)); uint64(i+1) == p.raft {
			h.submit(s, h.blob(disklog.BlobRaftEntries, 9, 100, 1))
		} else {
			h.submit(s, it)
		}
		if full := i%p.depth == p.depth-1; p.full && full || !p.full && (!p.paired || i%2 == 0) {
			h.run()
		}
	}
	h.run()
	p.at, p.was = map[uint64]core.LBA{}, map[core.LBA][]byte{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		p.at[ev.LSN] = ev.LBA
	}
	if p.rotted != 0 {
		h.disk.FlipBit(p.at[p.rotted]+1, 7, 1)
	}
	h.crashLanding()
	for _, l := range p.bad {
		p.was[p.at[l]] = bytes.Clone(h.disk.Durable(p.at[l]))
	}
	return h, h.image(nil)
}

// failing has the headers of bad fail their reads, but for those a write landed over.
func (p *placesLog) failing(h *harness) {
	h.failWhen = func(a core.Action) core.DiskError {
		for _, l := range p.bad {
			if b := p.at[l]; a.Kind == core.ActDiskRead && b >= a.LBA && b < a.LBA+core.LBA(a.Len/core.BlockSize) && bytes.Equal(h.disk.Durable(b), p.was[b]) {
				return core.DiskIO
			}
		}
		return core.DiskOK
	}
}

// said is what of the acknowledged writes start res drops with no word.
func (p *placesLog) said(res *recovered) error {
	if slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return !l.OnlyBlobs() }) {
		return nil
	}
	for i := range p.lanes {
		names := func(e disklog.Entry) bool { return e.Kind == disklog.EntryWrite && e.Chunk == chunkOf(uint32(i)) }
		if uint64(i+1) != p.raft && !slices.ContainsFunc(res.doubted, names) &&
			!slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return slices.ContainsFunc(ev.Entries, names) }) {
			return fmt.Errorf("acknowledged LSN %d is gone with no word: %v", i+1, res)
		}
	}
	return nil
}

// powerCut is the write or flush of a start the power goes at, and which of the writes since the last flush land.
type powerCut struct{ at, landing int }

// startCut starts the disk with the power going at c. It is false when the start ends before that.
func (h *harness) startCut(c powerCut) (res *recovered, cut bool, pending int) {
	n := 0
	res, cut = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		if n++; n < c.at {
			if pending++; a.Kind == core.ActDiskFsync {
				pending = 0
			}
			return false
		}
		h.disk.Crash(func(i int, _ core.LBA) bool { return c.landing>>i&1 != 0 })
		return true
	})
	return res, cut, pending
}

// sum names what im holds.
func (im diskImage) sum() [sha256.Size]byte {
	h := sha256.New()
	for i, l := range im.at {
		fmt.Fprint(h, l)
		h.Write(im.blocks[i])
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// walkCuts runs then after a start of the disk im for every power cut in it, and after one that ends.
func (h *harness) walkCuts(im diskImage, before func(), then func(res *recovered, how string)) {
	for c := (powerCut{at: 1}); ; {
		h.load(im)
		before()
		res, cut, pending := h.startCut(c)
		if !cut {
			h.crashLanding()
			then(res, "ends")
			return
		}
		then(nil, fmt.Sprintf("is cut at its write or flush %d, landing %b", c.at, c.landing))
		if c.landing++; c.landing >= 1<<pending {
			c = powerCut{at: c.at + 1}
		}
	}
}

// places is what the header of each LSN's place names now.
func (p *placesLog) places(h *harness) (s string) {
	for i := range p.lanes {
		b := h.read(p.at[uint64(i+1)], 1)
		s += fmt.Sprintf(" %q:%d", b[:4], b[lsnByte])
	}
	return s
}

// check starts the disk to the end and once more after a write to each lane, and wants a word of every acknowledged write
// and no loss taken back.
func (p *placesLog) check(h *harness) error {
	first := h.recover(disklog.ModeOpen)
	switch {
	case first.err != nil && p.rotted != 0:
		// A header read again names durable a record the cut start marked in doubt or erased: refused, but not silent.
		return nil
	case first.err != nil:
		return first.err
	}
	if err := p.said(first); err != nil {
		return err
	}
	h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
	h.put(disklog.Cold, h.chunkWrite(201, 0, 1, 201))
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	want := append(slices.Clone(first.lsns()), first.durable+1, first.durable+2)
	if res.err != nil || !slices.Equal(res.lsns(), want) || !slices.Equal(lostLSNs(res), lostLSNs(first)) {
		return fmt.Errorf("%v, and the start after two more writes: %v", first, res)
	}
	return nil
}

// walk starts the log, its bad headers unreadable, with the power going in every way, then reading well, with the power
// going in every way again, and checks each disk that leaves.
func (p *placesLog) walk(t *testing.T) (starts int) {
	h, im := p.build(t)
	h.load(im)
	p.failing(h)
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.lostRecords) == 0 {
		return 0
	}
	fails, reads := func() { p.failing(h) }, func() { h.failWhen = nil }
	seen, checked := map[[sha256.Size]byte]bool{}, map[[sha256.Size]byte]bool{}
	h.walkCuts(im, fails, func(_ *recovered, how1 string) {
		reads()
		after := h.image(nil)
		if sum := after.sum(); seen[sum] {
			return
		} else {
			seen[sum] = true
		}
		h.walkCuts(after, reads, func(res *recovered, how2 string) {
			starts++
			var err error
			if res != nil && res.err == nil {
				err = p.said(res)
			}
			left := p.places(h)
			if sum := h.image(nil).sum(); err == nil && !checked[sum] {
				checked[sum] = true
				err = p.check(h)
			}
			if err != nil {
				t.Fatalf("%v: the first start %s, the second %s, which leaves the headers%s: %v", p, how1, how2, left, err)
			}
		})
	})
	return starts
}

// A start finds headers of two or three acknowledged writes unreadable, calls one lost and writes over every place that may
// have held it. The power goes at any of its writes and flushes, any of them landing; the blocks it did not write over read
// well again, and the next start is cut in each way too. No start drops an acknowledged write without a word: it replays it,
// has it in doubt, or calls a record lost, with which the disk's word on what it lacks is void. No disk is refused, but where
// the data of a further record rotted too. All 16 layouts of two lanes pass; these are the ones that differ most.
func TestAStartCutAsItWritesOverTheLostDropsNoAcknowledgedWrite(t *testing.T) {
	for _, lanes := range []string{"hhhhh", "hhhch", "hcchc"} {
		for _, depth := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/%d", lanes, depth), func(t *testing.T) {
				t.Parallel()
				starts := 0
				for set := range 1 << 5 {
					var bad []uint64
					for i := range uint64(5) {
						if set>>i&1 != 0 {
							bad = append(bad, i+1)
						}
					}
					if len(bad) < 2 || len(bad) > 3 {
						continue
					}
					p := placesLog{depth: depth, lanes: lanes, paired: depth > 1, bad: bad}
					starts += p.walk(t)
					for p.rotted = 1; p.rotted <= 5; p.rotted++ {
						if slices.Contains(bad, p.rotted) {
							continue
						}
						p.raft = 0
						starts += p.walk(t)
						p.raft = p.rotted
						starts += p.walk(t)
					}
				}
				if starts == 0 {
					t.Fatal("no start lost a record")
				}
			})
		}
	}
}

// commit_depth 2. LSN 1 to 3 are acknowledged, 1 and 3 in the hot lane, 2 in the cold one, 2 and 3 having gone out together.
// The headers of 1 and 3 fail their reads at one start, which calls 1 lost and writes over both places, as either may have
// held it. The power goes with one of the two writes landed, and then every block reads well. The next start does not
// open without a word of LSN 3: it replays it, has it in doubt or calls a record lost.
func TestAWriteOverTwoPlacesCutShortDropsNoAcknowledgedWrite(t *testing.T) {
	for _, landed := range []uint64{1, 3} {
		p := placesLog{depth: 2, lanes: "hch", paired: true, bad: []uint64{1, 3}}
		h, im := p.build(t)
		h.load(im)
		p.failing(h)
		_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if a.Kind != core.ActDiskFsync || a.Settle {
				return false
			}
			h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == p.at[landed] })
			return true
		})
		if !crashed {
			t.Fatal("the first start wrote nothing")
		}
		h.failWhen = nil
		if err := p.said(h.reopen()); err != nil {
			t.Errorf("the write to LSN %d's place landed: %v", landed, err)
		}
	}
}
