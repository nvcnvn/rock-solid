package disklog_test

import (
	"bufio"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// lifeRound is a round the lives test wrote: a chunk write (d, w), a slot write (s) or Raft entries (b) of a shard of its own.
type lifeRound struct {
	kind  byte
	lsn   uint64
	idx   uint32 // its chunk, or its shard
	head  core.LBA
	acked bool
	whole bool   // its data is on the disk, unless damaged since
	how   string // its damage
}

type lives struct {
	h      *harness
	r      *core.Rand
	depth  int
	slots  bool
	next   uint32
	rounds []*lifeRound
	bad    map[core.LBA][]byte
	log    []string
	// top is the newest LSN that was durable, by the log's word or a start's.
	top uint64
	// checkpoints has the disk also checkpoint and be formatted again between starts.
	checkpoints bool
	formats     uint64
}

func (l *lives) say(f string, a ...any) { l.log = append(l.log, fmt.Sprintf(f, a...)) }

func (l *lives) submit(kind byte) *lifeRound {
	h := l.h
	l.next++
	rd := &lifeRound{kind: kind, idx: l.next}
	stream := disklog.Hot
	if kind != 's' && l.r.Chance(1, 3) {
		stream = disklog.Cold
	}
	var it disklog.Item
	switch kind {
	case 's':
		it = h.whole(rd.idx, uint64(rd.idx), chunkData(rd.idx, uint64(rd.idx)))
	case 'b':
		it = h.blob(disklog.BlobRaftEntries, rd.idx, 600, uint64(rd.idx))
	case 'w':
		it = h.chunkWrite(rd.idx, 0, 200, uint64(rd.idx))
	default:
		it = h.chunkWrite(rd.idx, 0, 1, uint64(rd.idx))
	}
	n := len(h.pending)
	h.submit(stream, it)
	for _, p := range h.pending[n:] {
		if p.act.Kind == core.ActDiskWrite && !(kind == 's' && p.act.Len == core.ChunkSize) {
			rd.head = p.act.LBA
			if uint64(rd.head)%uint64(h.geo.SegmentBlocks) == 0 {
				rd.head++
			}
		}
	}
	l.rounds = append(l.rounds, rd)
	return rd
}

func (l *lives) kind() byte {
	if l.slots {
		return "ddbws"[l.r.Below(5)]
	}
	return "ddbbw"[l.r.Below(5)]
}

// group writes n rounds that go out together and are acknowledged.
func (l *lives) group(n int) {
	first := len(l.rounds)
	for range n {
		l.submit(l.kind())
	}
	l.h.run()
	seen := map[uint32]uint64{}
	for _, ev := range l.h.eventsOf(disklog.Durable) {
		for _, e := range ev.Entries {
			if e.Kind == disklog.EntryBlob {
				seen[e.Owner] = ev.LSN
			} else {
				seen[e.Chunk.Index] = ev.LSN
			}
		}
		l.top = max(l.top, ev.LSN)
	}
	for _, rd := range l.rounds[first:] {
		rd.lsn, rd.acked, rd.whole = seen[rd.idx], seen[rd.idx] != 0, true
		l.say("acked %c%d as LSN %d at %d", rd.kind, rd.idx, rd.lsn, rd.head)
	}
}

// cutFlight submits n rounds and cuts the power, each block's sectors landing by chance.
func (l *lives) cutFlight(n int) {
	first := len(l.rounds)
	for range n {
		l.submit(l.kind())
	}
	l.h.stepWrites()
	land := l.r.Uint64()
	flight := l.rounds[first:]
	l.h.disk.CrashSectors(func(i int, lba core.LBA, s int) bool {
		for k, rd := range flight {
			if rd.head == 0 {
				continue
			}
			switch {
			case lba == rd.head && s == 0:
				return land>>(4*k)&1 != 0
			case lba == rd.head:
				return land>>(4*k)&3 == 3
			case lba == rd.head-1 && uint64(lba)%uint64(l.h.geo.SegmentBlocks) == 0:
				return land>>(4*k)&8 == 0
			}
		}
		return land>>(20+lbaRound(flight, lba))&1 != 0
	})
	l.restick()
	for k, rd := range flight {
		rd.whole = false
		l.say("in flight %c%d at %d, header sectors %b", rd.kind, rd.idx, rd.head, land>>(4*k)&3)
	}
}

func lbaRound(flight []*lifeRound, lba core.LBA) int {
	best, at := core.LBA(0), 0
	for k, rd := range flight {
		if rd.head <= lba && rd.head > best {
			best, at = rd.head, k
		}
	}
	return at
}

func (l *lives) restick() {
	for lba, was := range l.bad {
		if slices.Equal(l.h.disk.Durable(lba), was) {
			l.h.disk.StickyBad(lba, lba, sim.FailIO)
		} else {
			delete(l.bad, lba)
		}
	}
}

func (l *lives) damage(rd *lifeRound) {
	h := l.h
	rd.how = []string{"sector", "lsn", "second", "unread", "data", "dataunread"}[l.r.Below(6)]
	const hdr = 1
	unread := func(at core.LBA) {
		l.bad[at] = h.disk.Durable(at)
		h.disk.StickyBad(at, at, sim.FailIO)
	}
	switch rd.how {
	case "sector":
		rotHeader(h, rd.head)
	case "lsn":
		h.disk.FlipBit(rd.head, lsnByte+1, 0xa8)
	case "second":
		h.disk.FlipBit(rd.head, 600, 1)
	case "unread":
		unread(rd.head)
	case "data":
		if rd.kind == 's' {
			rd.how = ""
			return
		}
		h.disk.FlipBit(rd.head+hdr, 7, 1)
	case "dataunread":
		if rd.kind == 's' {
			rd.how = ""
			return
		}
		unread(rd.head + hdr)
	}
	l.say("damage %s of %c%d, LSN %d", rd.how, rd.kind, rd.idx, rd.lsn)
}

func newLives(t *testing.T, r *core.Rand) *lives {
	cfg := testConfig(0)
	cfg.CommitDepth = []int{1, 2, 2, 4, 4}[r.Below(5)]
	l := &lives{r: r, next: 1000, depth: cfg.CommitDepth, slots: r.Chance(1, 4), bad: map[core.LBA][]byte{}}
	seg := uint32(512)
	if l.slots {
		seg = 2048
	}
	l.h = slotHarness(t, seg, 16, cfg)
	l.h.poolBytes = 32 << 20
	l.say("commit_depth %d, slots %v", l.depth, l.slots)
	return l
}

func onlyBlobs(l disklog.LostRecord) bool {
	return l.Entries != nil && !slices.ContainsFunc(l.Entries, func(e disklog.Entry) bool { return e.Kind != disklog.EntryBlob })
}

// view is what start res says of each acknowledged round: held, in doubt, lost, or gone.
type view struct {
	refused          string
	said             []string
	gone, raftGone   []string
	tornKept, untrue []string
	lost             []uint64
	wholeLost        bool
}

func (l *lives) view(res *recovered) (v view) {
	if res.err != nil {
		v.refused = res.err.Error()
		return v
	}
	held, doubt := map[string]bool{}, map[uint32]bool{}
	for _, ev := range res.replayed {
		for _, e := range ev.Entries {
			if e.Kind == disklog.EntryBlob {
				held[fmt.Sprint("b", e.Owner)] = true
			} else {
				held[fmt.Sprint("c", e.Chunk.Index)] = true
			}
		}
	}
	for _, e := range res.doubted {
		doubt[e.Chunk.Index] = true
	}
	headless := false
	lostShard := map[uint32]bool{}
	for _, lr := range res.lostRecords {
		v.lost = append(v.lost, lr.LSN)
		if !onlyBlobs(lr) {
			v.wholeLost = true
		}
		headless = headless || lr.Entries == nil
		for _, e := range lr.Entries {
			lostShard[e.Owner] = true
		}
		if lr.LSN > l.top {
			v.untrue = append(v.untrue, fmt.Sprintf("LSN %d is called lost and never was durable", lr.LSN))
		}
	}
	for _, rd := range l.rounds {
		name := fmt.Sprintf("%c%d", rd.kind, rd.idx)
		k := fmt.Sprint("c", rd.idx)
		if rd.kind == 'b' {
			k = fmt.Sprint("b", rd.idx)
		}
		switch {
		case !rd.acked:
			if held[k] && !rd.whole && rd.head != 0 {
				v.tornKept = append(v.tornKept, name)
			}
		case held[k]:
			v.said = append(v.said, name+" held")
		case rd.kind == 'b' && lostShard[rd.idx]:
			v.said = append(v.said, name+" lost")
		case rd.kind == 'b' && headless:
			v.said = append(v.said, name+" may be lost")
		case rd.kind == 'b':
			v.raftGone = append(v.raftGone, name)
		case doubt[rd.idx]:
			v.said = append(v.said, name+" in doubt")
		case v.wholeLost:
			v.said = append(v.said, name+" may be lost")
		default:
			v.gone = append(v.gone, name)
		}
	}
	return v
}

func (v view) String() string {
	if v.refused != "" {
		return "refused: " + v.refused
	}
	return fmt.Sprintf("%v; lost %v; gone %v; raft gone %v; torn kept %v; %v", v.said, v.lost, v.gone, v.raftGone, v.tornKept, v.untrue)
}

// noteWhole reads which rounds in flight have all of their data on the disk.
func (l *lives) noteWhole() {
	for _, rd := range l.rounds {
		if rd.acked || rd.head == 0 {
			continue
		}
		n := core.LBA(1)
		if rd.kind == 'w' {
			n = 200
		}
		rd.whole = true
		if rd.kind == 's' || rd.kind == 'b' {
			continue // neither is looked at
		}
		for i := range n {
			if !slices.Equal(l.h.disk.Durable(rd.head+1+i), blockData(chunkOf(rd.idx), uint64(rd.idx), uint16(i))) {
				rd.whole = false
			}
		}
	}
}

func (l *lives) first() {
	l.group(1)
	if l.r.Chance(1, 2) {
		l.group(1)
	}
	l.group(int(l.r.Range(1, uint64(l.depth))))
	if l.r.Chance(1, 3) {
		l.group(int(l.r.Range(1, uint64(l.depth))))
	}
	if l.r.Chance(1, 2) {
		l.cutFlight(int(l.r.Range(1, uint64(l.depth))))
	} else {
		l.h.crashLanding()
	}
	l.noteWhole()
}

// TestReviewDisksOfManyDamages writes to LIVES_OUT what two starts of each damaged disk say, to compare two trees: any of the
// acknowledged rounds damaged, each its own way, with rounds in flight behind them or none.
func TestReviewDisksOfManyDamages(t *testing.T) {
	out := os.Getenv("LIVES_OUT")
	if out == "" {
		t.Skip("LIVES_OUT names the file the outcomes go to")
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	seeds.Run(t, 1, 100, func(seed uint64) {
		l := newLives(t, core.NewRand(seed))
		l.first()
		for i, rd := range l.rounds {
			if i > 0 && rd.acked && rd.head != 0 && l.r.Chance(1, 3) {
				l.damage(rd)
			}
		}
		one := l.view(l.h.recover(disklog.ModeOpen))
		two := view{}
		if one.refused == "" {
			l.h.crashLanding()
			l.restick()
			two = l.view(l.h.recover(disklog.ModeOpen))
		}
		fmt.Fprintf(w, "%d | %v | %v | %s\n", seed, one, two, strings.Join(l.log, "; "))
	})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// A disk is damaged once, then lives on: starts cut at any write or flush, rounds written, acknowledged or torn by a power cut.
// Once it opened, no later start refuses it, forgets an acknowledged write, keeps a torn round or calls an LSN lost that never
// was durable.
func TestReviewADamagedDiskLivesOnThroughCuts(t *testing.T) { damagedDisksLiveOn(t, false) }

// The same with checkpoints between the starts, or the disk formatted again with the old log's marks still on it.
func TestReviewADamagedDiskLivesOnThroughCheckpointsAndFormats(t *testing.T) {
	damagedDisksLiveOn(t, true)
}

func damagedDisksLiveOn(t *testing.T, checkpoints bool) {
	opened, cuts, lost, marks := 0, 0, 0, 0
	var found []string
	seeds.Run(t, 1, 200, func(seed uint64) {
		l := newLives(t, core.NewRand(seed))
		l.checkpoints = checkpoints
		l.first()
		blind, damages := false, 0 // what one bad sector alone hides from the first start, as the design says
		for i, rd := range l.rounds {
			if i > 0 && rd.acked && rd.head != 0 && l.r.Chance(1, 4) {
				l.damage(rd)
				damages++
				blind = blind || damages > 1 || rd.how == "second" || rd.kind == 'b' || rd.kind == 'w' || rd.kind == 's'
			}
		}
		var before *view
		for life := range 6 {
			if l.r.Chance(1, 2) {
				stop, landed, n := int(l.r.Range(1, 6)), l.r.Uint64(), 0
				if _, crashed := l.h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
					if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
						return false
					}
					if n++; n < stop {
						return false
					}
					l.h.disk.Crash(func(i int, _ core.LBA) bool { return landed>>i&1 != 0 })
					return true
				}); crashed {
					cuts++
					l.say("a start cut at its write or flush %d, landing %b", stop, landed&0xff)
				} else {
					l.h.crashLanding()
					l.say("a start")
				}
				l.restick()
			}
			res := l.h.recover(disklog.ModeOpen)
			v := l.view(res)
			l.say("start %d says: %v", life, v)
			bad := ""
			switch {
			case v.refused != "" && before != nil:
				bad = "refused after it opened"
			case v.refused != "":
				return
			case len(v.tornKept) > 0:
				bad = "a torn round kept"
			case len(v.untrue) > 0:
				bad = v.untrue[0]
			}
			for _, g := range v.gone {
				if before == nil && blind || before != nil && slices.Contains(before.gone, g) {
					continue
				}
				bad = g + " gone without a word"
			}
			for _, g := range v.raftGone {
				if before == nil || !slices.Contains(before.said, g+" held") && !slices.Contains(before.said, g+" lost") {
					continue
				}
				bad = g + ", Raft entries, gone without a word"
			}
			if bad != "" {
				found = append(found, fmt.Sprintf("seed %d: %s\n%s", seed, bad, strings.Join(l.log, "\n")))
				return
			}
			if before == nil {
				opened++
				lost += len(v.lost)
			}
			marks += len(res.doubted)
			before = &v
			l.top = max(l.top, res.durable)
			next := l.r.Below(4)
			if l.checkpoints && l.r.Chance(1, 3) {
				next = 4 + l.r.Below(3)
			}
			switch next {
			case 0:
				l.h.crashLanding()
			case 4, 5:
				b := l.h.checkpointRuns(nil, 1)
				if next == 5 {
					l.h.nameManifest()
				}
				// The owner's index holds what the starts said of the rounds up to the base.
				// Past a record that may have named chunks, it holds that the disk is lost, which covers every round before.
				l.rounds = slices.DeleteFunc(l.rounds, func(rd *lifeRound) bool { return rd.acked && (rd.lsn <= b.base || v.wholeLost) })
				l.top = l.h.log.DurableLSN()
				l.say("a checkpoint of base %d, named %v", b.base, next == 5)
				if l.r.Chance(1, 2) {
					l.cutFlight(int(l.r.Range(1, uint64(l.depth))))
				} else {
					l.h.crashLanding()
				}
			case 6:
				l.h.crashLanding()
				l.formats++
				healed := sim.NewDiskWith(l.h.geo.DiskBlocks(), tearing()) // a bad sector left refuses a start of the new log on any tree
				for lba := range core.LBA(l.h.geo.DiskBlocks()) {
					if b := l.h.disk.Durable(lba); b != nil {
						healed.Put(lba, b)
					}
				}
				l.h.disk = healed
				clear(l.bad)
				l.h.reformat(testLogID + l.formats)
				l.rounds, l.top = nil, 0
				l.say("formatted again")
				l.first()
			case 1:
				l.group(int(l.r.Range(1, uint64(l.depth))))
				l.h.crashLanding()
			case 2:
				l.group(1)
				l.cutFlight(int(l.r.Range(1, uint64(l.depth))))
			case 3:
				l.cutFlight(int(l.r.Range(1, uint64(l.depth))))
			}
			l.restick()
			l.noteWhole()
		}
	})
	for _, f := range found {
		t.Error(f)
	}
	t.Logf("%d disks opened, %d starts cut, %d records lost, %d writes in doubt", opened, cuts, lost, marks)
}
