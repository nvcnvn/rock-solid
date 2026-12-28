package disklog_test

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func rvEnv(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

type rvStatus uint8

const (
	rvUnknown rvStatus = iota
	rvHeld
	rvGone
	rvSaid // lost with entries of blobs alone: its owner is halted, it may be replayed again
)

type rvRec struct {
	lsn          uint64
	idx          uint32 // chunk, 0 for none
	chunk        core.ChunkID
	raft         bool
	head         core.LBA
	hdr          int
	last         core.LBA
	ents         int
	acked, inUse bool
	torn         bool
	st           rvStatus
	erased       bool // by a start that was excused
	hurt         bool // damaged for good since it was last seen
	img          []byte
}

type rvDisk struct {
	*harness
	r        *core.Rand
	recs     []rvRec
	next     uint32
	said     string
	at       uint64 // the store's replay LSN
	floor    uint64 // the lowest of the manifest
	fail     map[core.LBA]bool
	faults   int
	rot      bool
	limit    bool // a header reads as zeros, or fails to read behind something that does not read: the page's limit
	served   bool
	refused  bool
	first    bool
	healed   func()
	cold     map[uint32]bool
	wasWrong map[core.LBA]bool
	stats    map[string]int
	seenEv   int
	writes   []rvWrite
	manifest map[uint64]bool
}

type rvWrite struct {
	at  core.LBA
	img []byte
}

func (d *rvDisk) sayf(f string, a ...any) { d.said += fmt.Sprintf("\n"+f, a...) }

func (d *rvDisk) lane() disklog.Stream {
	return []disklog.Stream{disklog.Hot, disklog.Hot, disklog.Cold, disklog.Cold, disklog.Meta}[d.r.Below(5)]
}

// submitOne submits a random record's items.
func (d *rvDisk) submitOne() {
	d.next++
	v := uint64(d.next)
	switch k := d.r.Below(12); {
	case k == 0 && !d.noRaft():
		d.submit(disklog.Hot, d.blob(disklog.BlobRaftEntries, 9, 600+int(d.next-1000), v))
	case k == 1 && d.geo.SegmentBlocks >= 2048:
		d.submit(disklog.Hot, d.whole(d.next, v, chunkData(d.next, v)))
	case k == 2:
		s := []disklog.Stream{disklog.Hot, disklog.Cold}[d.r.Below(2)]
		d.cold[d.next] = s == disklog.Cold
		for i := range uint16(180) {
			d.submit(s, d.chunkWrite(d.next, i, 1, v))
		}
	default:
		s := []disklog.Stream{disklog.Hot, disklog.Cold}[d.r.Below(2)]
		d.cold[d.next] = s == disklog.Cold
		d.submit(s, d.chunkWrite(d.next, 0, []uint16{1, 1, 1, 2, 3, 40, 120}[d.r.Below(7)], v))
	}
}

func (d *rvDisk) noRaft() bool { return rvEnv("RV_NORAFT", 0) == 1 }

// note takes in the acknowledged records since.
func (d *rvDisk) note() {
	if d.seenEv > len(d.events) {
		d.seenEv = 0
	}
	evs := d.events[d.seenEv:]
	d.seenEv = len(d.events)
	for _, ev := range evs {
		if ev.Kind != disklog.Durable || ev.LBA == 0 || slices.ContainsFunc(d.recs, func(x rvRec) bool { return x.lsn == ev.LSN && x.acked && x.head == ev.LBA && x.st != rvGone }) {
			continue
		}
		n := uint32(ev.HeaderBlocks)
		x := rvRec{lsn: ev.LSN, head: ev.LBA, hdr: int(ev.HeaderBlocks), ents: len(ev.Entries), acked: true, st: rvHeld}
		var blocks uint32
		for _, e := range ev.Entries {
			switch e.Kind {
			case disklog.EntryWrite:
				x.idx, x.chunk = max(1, e.Chunk.Index), e.Chunk
				blocks += uint32(e.Count)
			case disklog.EntrySlot:
				x.idx, x.chunk = max(1, e.Chunk.Index), e.Chunk
			case disklog.EntryBlob:
				x.raft = x.raft || e.IsRaft()
				blocks += uint32((e.Length + core.BlockSize - 1) / core.BlockSize)
			}
		}
		x.last = ev.LBA + core.LBA(n+blocks) - 1
		if i := slices.IndexFunc(d.recs, func(y rvRec) bool { return y.head == x.head }); i >= 0 {
			d.recs = slices.Delete(d.recs, i, i+1)
		}
		d.recs = append(d.recs, x)
	}
	d.dropOver()
}

// dropOver forgets what later records were written over.
func (d *rvDisk) dropOver() {
	d.recs = slices.DeleteFunc(d.recs, func(x rvRec) bool {
		return slices.ContainsFunc(d.recs, func(y rvRec) bool { return y.acked && y.lsn > x.lsn && y.head <= x.last && x.head <= y.last })
	})
}

func (d *rvDisk) inFlight() {
	d.resetSeen()
	land := map[core.LBA]int{}
	for range d.r.Below(uint64(d.cfg.CommitDepth) + 1) {
		n := len(d.pending)
		d.submitOne()
		idx := d.next
		for _, p := range d.pending[n:] {
			if p.act.Kind != core.ActDiskWrite || isSlotWrite(p.act) {
				continue
			}
			x := rvRec{idx: idx, chunk: chunkOf(idx), head: p.act.LBA, last: p.act.LBA + core.LBA(p.act.Len/core.BlockSize) - 1, hdr: 1}
			if uint64(x.head)%uint64(d.geo.SegmentBlocks) == 0 {
				x.head++
			}
			img := d.writeImage(p.act)
			if off := (int(x.head-p.act.LBA) + 0) * core.BlockSize; off+core.BlockSize <= len(img) {
				if h, err := d.lsnIn(img[off:]); err == nil {
					x.lsn = h
				}
			}
			land[x.head] = []int{3, 3, 3, 1, 2, 0, 4}[d.r.Below(7)]
			x.torn = land[x.head] != 3
			d.recs = slices.DeleteFunc(d.recs, func(y rvRec) bool { return y.head == x.head })
			d.recs = append(d.recs, x)
		}
	}
	d.stepWrites()
	d.disk.CrashSectors(func(_ int, l core.LBA, sector int) bool {
		for _, x := range d.recs {
			how, ok := land[x.head]
			switch {
			case !ok || l < x.head-1 || l > x.last:
			case how == 4:
				return d.r.Chance(1, 2)
			case l == x.head:
				return how == 3 || how == 1 || how == 2 && sector < 1
			case l < x.head:
				return how != 0
			default:
				return how == 3
			}
		}
		return d.r.Chance(1, 2)
	})
}

func (d *rvDisk) resetSeen() {}

func (d *rvDisk) lsnIn(b []byte) (uint64, error) {
	if !bytes.HasPrefix(b, []byte("RSR")) {
		return 0, fmt.Errorf("no header")
	}
	return uint64(b[lsnByte]) | uint64(b[lsnByte+1])<<8, nil
}

func (d *rvDisk) build(t *testing.T) {
	for range d.r.Range(1, 5) {
		d.submitOne()
		if d.r.Chance(4, 5) {
			d.run()
		}
	}
	d.run()
	d.note()
	if d.r.Chance(3, 4) {
		d.checkpoint(t)
		for range d.r.Below(4) {
			d.submitOne()
			d.run()
		}
	}
	d.note()
	d.inFlight()
	d.snap()
}

func (d *rvDisk) checkpoint(t *testing.T) {
	acked := d.log.DurableLSN()
	at := acked - d.r.Below(min(acked-d.at, 3)+1)
	if at <= d.at {
		return
	}
	d.at, d.floor = at, at
	var more []disklog.CheckpointIndex
	if !d.noRaft() && d.r.Chance(1, 3) {
		low := at - d.r.Below(min(at, 3))
		d.floor = low
		more = append(more, disklog.CheckpointIndex{Owner: 9, ReplayLSN: low})
	}
	d.sayf("checkpoint: the store's replay LSN %d, floor %d", at, d.floor)
	checkpointAt(t, d.harness, at, more...)
	d.note()
	d.inUse = nil
	for i := range d.recs {
		x := &d.recs[i]
		if x.inUse = x.acked && !x.raft && x.idx != 0 && x.lsn <= at && x.st == rvHeld && d.r.Chance(2, 3); x.inUse {
			for l := x.head; l <= x.last; l++ {
				d.inUse = append(d.inUse, l)
			}
		}
	}
}

// snap keeps what each record's blocks hold.
func (d *rvDisk) snap() {
	for i := range d.recs {
		x := &d.recs[i]
		if x.img == nil {
			x.img = bytes.Clone(d.disk.Read(x.head, uint64(x.last-x.head)+1))
		}
	}
}

func (d *rvDisk) seg(l core.LBA) core.LBA { return l / core.LBA(d.geo.SegmentBlocks) }

func (d *rvDisk) hurtSome(max uint64) {
	d.wrong = map[core.LBA][]byte{}
	var fail []core.LBA
	n := d.r.Below(max + 1)
	var rot []string
	for range n {
		m := min(len(d.recs), 7)
		if m == 0 {
			break
		}
		x := &d.recs[len(d.recs)-1-int(d.r.Below(uint64(m)))]
		seg := x.head - x.head%core.LBA(d.geo.SegmentBlocks)
		d.faults++
		k := d.r.Below(16)
		if rvEnv("RV_NOLIE", 0) == 1 && (k == 5 || k == 11) {
			k = 0
		}
		switch {
		case k < 5:
			fail = append(fail, x.head)
		case k == 5:
			d.wrong[x.head] = make([]byte, core.BlockSize)
			rot = append(rot, fmt.Sprintf("%d reads as zeros", x.head))
			d.limit = true
		case k == 6:
			fail = append(fail, x.head+core.LBA(d.r.Below(uint64(x.last-x.head)+1)))
		case k == 7 && d.disk.Durable(x.head) != nil:
			d.wrong[x.head] = d.damaged(x.head)
		case k == 8:
			fail = append(fail, x.last+1)
		case k == 9:
			fail = append(fail, seg)
			if d.r.Chance(1, 2) {
				fail = append(fail, seg+1)
			}
		case k == 10 && x.hdr > 1:
			fail = append(fail, x.head+1)
		case k == 11 && d.disk.Durable(x.head) != nil: // other bytes that decode: an older header of the lane
			if o := d.recs[d.r.Below(uint64(len(d.recs)))]; d.disk.Durable(o.head) != nil {
				d.wrong[x.head] = bytes.Clone(d.disk.Durable(o.head))
				rot = append(rot, fmt.Sprintf("%d reads as the header at %d", x.head, o.head))
				d.limit = true
			}
		case k >= 12 && rvEnv("RV_NOROT", 0) == 0:
			l := x.head + core.LBA(d.r.Below(2))*core.LBA(d.r.Below(uint64(x.last-x.head)+1))
			if d.disk.Durable(l) == nil {
				continue
			}
			for range d.r.Range(1, 3) {
				off := int(d.r.Below(core.BlockSize))
				d.disk.FlipBit(l, off, 1<<d.r.Below(8))
				rot = append(rot, fmt.Sprintf("%d+%d", l, off))
			}
			x.hurt = true
			d.rot = true
		}
	}
	if len(d.wrong) > 0 {
		d.stats["wrong"]++
	}
	var w []core.LBA
	for l := range d.wrong {
		w = append(w, l)
	}
	slices.Sort(w)
	d.sayf("reads of %v fail, %v read as other bytes, rot at %v", fail, w, rot)
	d.fail = map[core.LBA]bool{}
	for _, l := range fail {
		d.fail[l] = true
	}
	d.wasWrong = map[core.LBA]bool{}
	for l := range d.wrong {
		d.wasWrong[l] = true
	}
	heal := d.failReads(fail...)
	d.healed = func() { heal(); clear(d.wrong); d.fail, d.wasWrong = nil, nil }
}

func (d *rvDisk) needed(x *rvRec, floor uint64) bool { return x.acked && (x.lsn > floor || x.inUse) }

// excused is a record past the end a start put the log at for a reason no start can see through: it reads as torn or never written, or a lost record covers it.
func (d *rvDisk) excused(x *rvRec, durable uint64, lost []disklog.LostRecord) bool {
	if x.erased {
		return true
	}
	if x.lsn <= durable {
		return false
	}
	covered := d.cold[x.idx] || slices.ContainsFunc(lost, func(l disklog.LostRecord) bool { return l.LSN > d.at && !l.OnlyBlobs() })
	for l := x.head; l <= x.last; l++ {
		if d.wasWrong[l] || covered && d.fail[l] || covered && d.fail[l-l%core.LBA(d.geo.SegmentBlocks)] {
			return true
		}
	}
	return x.hurt || covered && len(d.fail) > 0 || len(d.wasWrong) > 0
}

func (d *rvDisk) lookWrites(durable uint64, lost []disklog.LostRecord, doubt []disklog.Entry) error {
	for j := range d.recs {
		if x := &d.recs[j]; len(d.writes) > 0 && x.acked && d.excused(x, durable, lost) {
			x.erased = true
		}
	}
	for _, w := range d.writes {
		for i := 0; i < len(w.img); i += core.BlockSize {
			l, b := w.at+core.LBA(i/core.BlockSize), w.img[i:i+core.BlockSize]
			if uint64(l) >= d.disk.Blocks() || l < core.LBA(d.geo.SegmentBlocks) {
				return fmt.Errorf("block %d written over, outside the segments", l)
			}
			if uint64(l)%uint64(d.geo.SegmentBlocks) == 0 && !bytes.HasPrefix(b, []byte("RSSG")) && !bytes.Equal(b, d.disk.Durable(l)) {
				if old := d.disk.Durable(l); old != nil && !isZeroBlock(old) {
					d.stats["segment header written"]++
				}
			}
			for j := range d.recs {
				x := &d.recs[j]
				if l < x.head || l > x.last || !d.needed(x, d.at) && !(x.acked && x.raft && x.lsn > d.floor) {
					continue
				}
				if x.st == rvGone || x.st == rvSaid || x.hurt {
					continue
				}
				if d.excused(x, durable, lost) {
					x.erased = true
					continue
				}
				if off := int(l-x.head) * core.BlockSize; bytes.Equal(x.img[off:off+core.BlockSize], b) {
					continue
				}
				if slices.ContainsFunc(lost, func(r disklog.LostRecord) bool { return r.LSN == x.lsn }) || slices.ContainsFunc(doubt, func(e disklog.Entry) bool { return e.Chunk == x.chunk && x.idx != 0 }) {
					continue
				}
				// A header set right, or a mark: still names the record.
				if l == x.head {
					if h, err := d.lsnIn(b); err == nil && h == x.lsn && x.lsn > durable && d.rec != nil {
						d.stats["mark of a cut start"]++
						continue
					}
				}
				return fmt.Errorf("LIVE: block %d of live LSN %d (head %d, in use %v) written over with %x, durable %d, lost %v", l, x.lsn, x.head, x.inUse, b[:64], durable, lost)
			}
		}
	}
	return nil
}

func (d *rvDisk) replays(res *recovered, x *rvRec) bool {
	return slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool {
		if x.lsn != 0 && ev.LSN != x.lsn || ev.LBA != x.head {
			return false
		}
		if x.idx == 0 || x.raft || x.ents == 0 && x.lsn != 0 {
			return x.idx == 0 || x.raft || slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == x.chunk }) || len(ev.Entries) > 0 && ev.Entries[0].Kind == disklog.EntryBlob
		}
		return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == x.chunk })
	})
}

// startOnce starts the disk, cut at the stop-th write or flush when stop > 0.
func (d *rvDisk) startOnce(stop int) (*recovered, bool) {
	d.writes, d.seenEv = d.writes[:0], 0
	n := 0
	res, cut := d.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		n += recoveryWrite(a)
		if stop > 0 && n >= stop {
			if a.Kind == core.ActDiskWrite {
				d.writes = append(d.writes, rvWrite{a.LBA, d.writeImage(a)})
			}
			d.disk.CrashSectors(func(int, core.LBA, int) bool { return d.r.Chance(1, 2) })
			return true
		}
		if a.Kind == core.ActDiskWrite {
			d.writes = append(d.writes, rvWrite{a.LBA, d.writeImage(a)})
		}
		return false
	})
	return res, cut
}

func rvRun(t *testing.T, seed uint64, stats map[string]int) (err error) {
	r := core.NewRand(seed*7919 + 13)
	cfg := testConfig(0)
	cfg.CommitDepth = []int{1, 1, 2, 2, 4}[r.Below(5)]
	d := &rvDisk{harness: slotHarness(t, []uint32{256, 256, 1024, 2048}[r.Below(4)], 16, cfg), r: r, stats: stats, next: 1000, cold: map[uint32]bool{}}
	d.poolBytes = 24 << 20
	d.build(t)
	if len(d.recs) == 0 {
		return nil
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w%s", err, d.said)
		}
	}()
	for _, x := range d.recs[max(0, len(d.recs)-9):] {
		d.sayf("  LSN %d chunk %d raft %v head %d hdr %d last %d acked %v in use %v torn %v", x.lsn, x.idx, x.raft, x.head, x.hdr, x.last, x.acked, x.inUse, x.torn)
	}
	d.sayf("commit_depth %d, segments of %d", cfg.CommitDepth, d.geo.SegmentBlocks)
	maxFaults := uint64(rvEnv("RV_FAULTS", 4))
	d.hurtSome(maxFaults)
	starts := rvEnv("RV_STARTS", 6)
	first := true
	for n := 1; n <= starts; n++ {
		if rvEnv("RV_NOCUT", 0) == 0 && d.r.Chance(1, 3) {
			stop := int(d.r.Range(1, 7))
			res, cut := d.startOnce(stop)
			if cut {
				d.stats["cut"]++
				d.sayf("start %d cut at write or flush %d: %v", n, stop, d.last[len(d.last)-1])
				if os.Getenv("RV_DEBUG") != "" {
					d.sayf("  forgets %v, unread by %v", d.rec.Forgets(false), d.fail)
					for _, x := range d.recs[max(0, len(d.recs)-9):] {
						d.sayf("    LSN %d chunk %d head %d hdr %d last %d acked %v cold %v torn %v", x.lsn, x.idx, x.head, x.hdr, x.last, x.acked, d.cold[x.idx], x.torn)
					}
				}
				if err := d.lookWrites(d.rec.DurableLSN(), d.rec.LostRecords(), d.rec.Doubted()); err != nil {
					return err
				}
				if d.r.Chance(1, 4) {
					d.hurtSome(2)
				} else if d.r.Chance(1, 2) {
					d.healed()
				}
				d.first = false
				continue
			}
			if err := d.judge(res, n, first); err != nil {
				return err
			}
		} else {
			res, _ := d.startOnce(0)
			if err := d.judge(res, n, first); err != nil {
				return err
			}
		}
		first = false
		if d.log == nil || d.refused {
			if d.r.Chance(1, 2) {
				d.healed()
			} else if d.r.Chance(1, 3) {
				d.healed()
				d.hurtSome(2)
			}
			continue
		}
		if d.r.Chance(1, 5) {
			d.checkpoint(t)
		}
		for range d.r.Below(4) {
			d.submitOne()
			d.run()
		}
		d.note()
		d.snap()
		if d.r.Chance(1, 3) {
			d.inFlight()
			d.snap()
		} else {
			d.crashLanding()
		}
		switch k := d.r.Below(6); {
		case k < 3:
			d.healed()
		case k == 3:
			d.healed()
			d.hurtSome(2)
		}
	}
	return nil
}

func (d *rvDisk) judge(res *recovered, n int, first bool) error {
	d.sayf("start %d: %v", n, res)
	if os.Getenv("RV_LIST") != "" {
		for l := range core.LBA(d.geo.DiskBlocks()) {
			if b := d.disk.Durable(l); b != nil && bytes.HasPrefix(b, []byte("RSR")) {
				_, err := d.headerAt(l)
				d.sayf("    header at %d: %s LSN %d, first sector zero %v, decodes %v", l, b[:4], b[lsnByte], isZeroBlock(b[:512]), err)
			}
		}
	}
	d.refused = res.err != nil
	kind := fmt.Sprintf("faults %d rot %v", min(d.faults, 4), d.rot)
	if first {
		switch {
		case d.refused:
			d.stats["first refused, "+kind]++
		case len(res.lostRecords) > 0:
			d.stats["first opened lost, "+kind]++
		default:
			d.stats["first opened, "+kind]++
		}
	}
	if d.refused {
		d.stats["refused"]++
		if len(d.writes) > 0 {
			return fmt.Errorf("REFUSEDWROTE: a refused start wrote %d times", len(d.writes))
		}
		if d.served && !d.newHurt() {
			return fmt.Errorf("REFUSED: the disk that served is refused: %w", res.err)
		}
		return nil
	}
	d.stats["opened"]++
	if err := d.lookWrites(res.durable, res.lostRecords, res.doubted); err != nil {
		return err
	}
	for i := range d.recs {
		x := &d.recs[i]
		floor := d.at
		if x.raft {
			floor = d.floor
		}
		if x.acked && x.lsn <= floor {
			continue
		}
		lost := slices.IndexFunc(res.lostRecords, func(l disklog.LostRecord) bool { return l.LSN == x.lsn })
		has := d.replays(res, x)
		doubt := x.idx != 0 && !x.raft && slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == x.chunk })
		switch {
		case has && x.st == rvGone:
			return fmt.Errorf("BACK: LSN %d, chunk %d is back, which an earlier start opened without", x.lsn, x.idx)
		case has:
			x.st = rvHeld
			if !x.acked {
				x.acked = true
			}
		case x.st == rvHeld && lost < 0 && !doubt && d.excused(x, res.durable, res.lostRecords):
			d.stats["newest dropped"]++
			x.st = rvGone
		case x.st == rvHeld && (lost < 0 || !x.acked) && !doubt:
			return fmt.Errorf("SILENT: LSN %d, chunk %d is gone without a word (known lost %v)", x.lsn, x.idx, lostLSNs(res))
		case lost >= 0 && x.acked && res.lostRecords[lost].OnlyBlobs():
			x.st = rvSaid
		case x.st != rvSaid:
			x.st = rvGone
		}
		x.hurt = false
	}
	d.served = true
	return nil
}

func (d *rvDisk) newHurt() bool {
	return len(d.fail) > 0 || len(d.wrong) > 0 || slices.ContainsFunc(d.recs, func(x rvRec) bool { return x.hurt })
}

func TestRv11Walk(t *testing.T) {
	first, n, show := rvEnv("RV_FIRST", 1), rvEnv("RV_SEEDS", 200), rvEnv("RV_SHOW", 3)
	stats, shown := map[string]int{}, map[string]int{}
	for s := first; s < first+n; s++ {
		err := rvRun(t, uint64(s), stats)
		if err == nil {
			continue
		}
		kind, _, _ := strings.Cut(err.Error(), ":")
		stats["ERR "+kind]++
		if shown[kind]++; shown[kind] <= show {
			t.Logf("RVERR seed %d: %v", s, err)
		} else {
			t.Logf("RVERR %s seed %d", kind, s)
		}
	}
	var keys []string
	for k := range stats {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		t.Logf("RVSTAT %s = %d", k, stats[k])
	}
}
