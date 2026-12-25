package disklog_test

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type walkCase struct {
	depth  int
	kinds  string // d data, s slot, b blob, w wide header, one per round in flight
	lanes  string // of the acknowledged rounds and those in flight: hh, hc, ch, alternating x
	land   []int  // per round: bit 0 data, bits 1 and 2 the header's first sector and the rest
	target string // acknowledged LSNs whose header is damaged
	mode   string // sector, lsn, unread, second, data
}

func (c walkCase) String() string {
	return fmt.Sprintf("depth%d/%s/%s/land%v/rot%s-%s", c.depth, c.kinds, c.lanes, c.land, c.target, c.mode)
}

const walkAcked = 3

var zeroBlock = make([]byte, core.BlockSize)

type diskImage struct {
	at     []core.LBA
	blocks [][]byte
	bad    []core.LBA
}

func (h *harness) image(bad []core.LBA) diskImage {
	im := diskImage{bad: bad}
	for l := range core.LBA(h.geo.DiskBlocks()) {
		if b := h.disk.Durable(l); b != nil && !bytes.Equal(b, zeroBlock) {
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

func walkStreams(lanes string, i int) disklog.Stream {
	switch {
	case lanes == "x":
		return []disklog.Stream{disklog.Hot, disklog.Cold}[i%2]
	case i < walkAcked && lanes[0] == 'h', i >= walkAcked && lanes[1] == 'h':
		return disklog.Hot
	}
	return disklog.Cold
}

func buildWalk(t *testing.T, c walkCase) (*harness, diskImage) {
	cfg := testConfig(0)
	cfg.CommitDepth = c.depth
	segment := uint32(512)
	if strings.Contains(c.kinds, "s") {
		segment = 4096
	}
	h := slotHarness(t, segment, 8, cfg)
	h.poolBytes = 24 << 20
	size := uint16(1)
	if c.mode == "second" {
		size = 200
	}
	for i := range walkAcked {
		h.put(walkStreams(c.lanes, i), h.chunkWrite(uint32(i), 0, size, uint64(i+1)))
	}
	type span struct{ head, lo, hi, slot core.LBA }
	var spans []span
	for i, k := range c.kinds {
		var it disklog.Item
		idx, v := uint32(100+i), uint64(100+i)
		switch k {
		case 'd':
			it = h.chunkWrite(idx, 0, 1, v)
		case 'w':
			it = h.chunkWrite(idx, 0, 200, v)
		case 's':
			it = h.whole(idx, v, chunkData(idx, v))
		case 'b':
			it = h.blob(disklog.BlobRaftEntries, 9, 600, v)
		}
		n, stream := len(h.pending), walkStreams(c.lanes, walkAcked+i)
		if k == 's' {
			stream = disklog.Hot // only its rounds take a slot
		}
		h.submit(stream, it)
		var s span
		for _, p := range h.pending[n:] {
			if p.act.Kind != core.ActDiskWrite {
				continue
			}
			if k == 's' && p.act.Len == core.ChunkSize {
				s.slot = p.act.LBA
				continue
			}
			s.head, s.hi = p.act.LBA, p.act.LBA+core.LBA(p.act.Len/core.BlockSize)
			if uint64(s.head)%uint64(h.geo.SegmentBlocks) == 0 {
				s.head++
			}
			s.lo = s.head + 1
		}
		if s.head == 0 {
			return nil, diskImage{}
		}
		spans = append(spans, s)
	}
	at := map[int]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[int(ev.LSN)] = h.geo.LBA(ev.Segment, h.record(ev).Record.Offset)
	}
	h.stepWrites()
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
		for i, sp := range spans {
			l := c.land[i]
			switch {
			case lba == sp.head && s == 0:
				return l&2 != 0
			case lba == sp.head:
				return l&4 != 0
			case lba >= sp.lo && lba < sp.hi, sp.slot != 0 && lba >= sp.slot && lba < sp.slot+core.BlocksPerChunk:
				return l&1 != 0
			case os.Getenv("WALK_NOHEAD") != "" && lba+1 == sp.head && uint64(lba)%uint64(h.geo.SegmentBlocks) == 0:
				return false // the header of the segment the round opened
			}
		}
		return true
	})
	var bad []core.LBA
	for _, r := range c.target {
		l := at[int(r-'0')]
		switch c.mode {
		case "sector":
			rotHeader(h, l)
		case "lsn":
			h.disk.FlipBit(l, lsnByte+1, 0xa8)
		case "second":
			h.disk.FlipBit(l, 600, 1)
		case "data":
			h.disk.FlipBit(l+1, 7, 1)
		case "unread":
			bad = append(bad, l)
		}
	}
	return h, h.image(bad)
}

type walkSeen struct {
	res     *recovered
	doubted []string
	flaws   []string
}

func (c walkCase) judge(res *recovered) walkSeen {
	s := walkSeen{res: res}
	if res.err != nil {
		s.flaws = append(s.flaws, "REFUSED")
		return s
	}
	held := map[uint32]bool{}
	for _, ev := range res.replayed {
		for _, e := range ev.Entries {
			if e.Kind == disklog.EntryWrite || e.Kind == disklog.EntrySlot {
				held[e.Chunk.Index] = true
			}
		}
	}
	doubt := map[uint32]int{}
	for _, e := range res.doubted {
		doubt[e.Chunk.Index]++
		s.doubted = append(s.doubted, strconv.Itoa(int(e.Chunk.Index)))
	}
	slices.Sort(s.doubted)
	lost := lostLSNs(res)
	for i := range walkAcked {
		if !held[uint32(i)] && doubt[uint32(i)] == 0 && !slices.Contains(lost, uint64(i+1)) {
			s.flaws = append(s.flaws, fmt.Sprintf("ACKGONE%d", i+1))
		}
		if held[uint32(i)] && doubt[uint32(i)] > 0 {
			s.flaws = append(s.flaws, fmt.Sprintf("ACKDOUBTED%d", i+1))
		}
	}
	for _, l := range lost {
		if l > walkAcked {
			s.flaws = append(s.flaws, fmt.Sprintf("FALSELOST%d", l))
		} else if held[uint32(l-1)] || !strings.Contains(c.target, strconv.Itoa(int(l))) {
			s.flaws = append(s.flaws, fmt.Sprintf("WRONGLOST%d", l))
		}
	}
	for i := range c.kinds {
		idx := uint32(100 + i)
		if held[idx] && c.land[i]&1 == 0 {
			s.flaws = append(s.flaws, fmt.Sprintf("TORNKEPT%d", walkAcked+1+i))
		}
	}
	for idx, n := range doubt {
		if n > 1 {
			s.flaws = append(s.flaws, fmt.Sprintf("DOUBTTWICE%d", idx))
		}
	}
	slices.Sort(s.flaws)
	return s
}

func (s walkSeen) String() string {
	if s.res.err != nil {
		return fmt.Sprintf("refused(%v)", s.res.err)
	}
	return fmt.Sprintf("dur%d lost%v kept%v doubt%v %v", s.res.durable, lostLSNs(s.res), s.res.lsns(), s.doubted, s.flaws)
}

// later compares a start with the one before it, nothing written between: what it lost and doubts must be the same.
func (s walkSeen) later(b walkSeen) string {
	switch {
	case s.res.err != nil && b.res.err == nil:
		return " REFUSEDLATER"
	case s.res.err != nil || b.res.err != nil:
		return ""
	}
	out := ""
	if !slices.Equal(lostLSNs(s.res), lostLSNs(b.res)) {
		out += " LOSTCHANGED"
	}
	if !slices.Equal(s.doubted, b.doubted) {
		out += " DOUBTCHANGED"
	}
	return out
}

// walk plays one damaged disk: a whole start, two more after it, then a write and another; and the first start cut
// before each of its writes and flushes, every subset of what it had written landing, then a second start cut the same way.
func (c walkCase) walk(t *testing.T, cuts int, say func(string)) {
	h, im := buildWalk(t, c)
	if h == nil {
		say("not in flight together")
		return
	}
	starts := func(im diskImage, how string, ref *walkSeen) {
		h.load(im)
		one := c.judge(h.recover(disklog.ModeOpen))
		line := how + " 1:" + one.String()
		if ref != nil {
			line += one.later(*ref)
		}
		if one.res.err == nil {
			h.crashLanding()
			two := c.judge(h.recover(disklog.ModeOpen))
			line += " 2:" + two.String() + two.later(one)
			if two.res.err == nil {
				h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
				h.crashLanding()
				three := c.judge(h.recover(disklog.ModeOpen))
				line += " 3:" + three.String() + three.later(two)
			}
		}
		say(line)
	}
	starts(im, "whole", nil)
	h.load(im)
	ref := c.judge(h.recover(disklog.ModeOpen))
	if ref.res.err != nil {
		return
	}
	var cut func(im diskImage, how string, left int)
	cut = func(im diskImage, how string, left int) {
		for stop := 1; ; stop++ {
			subsets := 1
			for sub := 0; sub < subsets; sub++ {
				h.load(im)
				n, hit := 0, false
				_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
					if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
						return false
					}
					if n++; n < stop {
						return false
					}
					hit = true
					subsets = 1 << min(h.disk.Unflushed(), 4)
					h.disk.Crash(func(i int, _ core.LBA) bool { return sub>>i&1 != 0 })
					return true
				})
				if !crashed && !hit {
					return
				}
				if sub == 0 && stop > 1 && subsets > 1 && how != "" {
					continue
				}
				next, name := h.image(im.bad), fmt.Sprintf("%scut%d.%b", how, stop, sub)
				starts(next, name, &ref)
				if left > 1 {
					cut(next, name+",", left-1)
				}
			}
		}
	}
	if cuts > 0 {
		cut(im, "", cuts)
	}
}

func walkCases(rounds int) []walkCase {
	var cs []walkCase
	kinds := []string{""}
	set := "dsbw"
	if rounds > 2 {
		set = "dsb"
	}
	for range rounds {
		var next []string
		for _, k := range kinds {
			for _, x := range set {
				next = append(next, k+string(x))
			}
		}
		kinds = next
	}
	for _, depth := range []int{1, 2, 4} {
		if depth < rounds {
			continue
		}
		for _, k := range kinds {
			lands := [][]int{nil}
			for _, x := range k {
				states := []int{0, 1, 6, 7}
				if x == 'w' {
					states = []int{0, 1, 2, 3, 4, 5, 6, 7}
				}
				var next [][]int
				for _, l := range lands {
					for _, s := range states {
						next = append(next, append(slices.Clone(l), s))
					}
				}
				lands = next
			}
			for _, l := range lands {
				for _, lanes := range []string{"hh", "hc", "x"} {
					cs = append(cs, walkCase{depth, k, lanes, l, "", "none"})
					for _, m := range []string{"sector", "lsn", "unread", "second", "data"} {
						for _, tg := range []string{"1", "2", "3", "23"} {
							cs = append(cs, walkCase{depth, k, lanes, l, tg, m})
						}
					}
				}
			}
		}
	}
	return cs
}

// TestReviewWalk writes to WALK_OUT the outcome of each start of each disk of WALK_ROUNDS rounds in flight, the first
// WALK_CUTS starts cut at each of their writes. WALK_CASE names one disk; WALK_NOHEAD lands no header of a segment a
// round in flight opened.
func TestReviewWalk(t *testing.T) {
	out := os.Getenv("WALK_OUT")
	if out == "" {
		t.Skip("WALK_OUT names the file the outcomes go to")
	}
	num := func(k string, d int) int {
		if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
			return n
		}
		return d
	}
	rounds, shard, shards, stride, cuts := num("WALK_ROUNDS", 1), num("WALK_SHARD", 0), num("WALK_SHARDS", 1), num("WALK_STRIDE", 1), num("WALK_CUTS", 2)
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	n := 0
	for i, c := range walkCases(rounds) {
		if i%stride != 0 || i/stride%shards != shard || os.Getenv("WALK_CASE") != "" && os.Getenv("WALK_CASE") != c.String() {
			continue
		}
		n++
		c.walk(t, cuts, func(s string) { fmt.Fprintf(w, "%v | %s\n", c, s) })
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d cases", n)
}
