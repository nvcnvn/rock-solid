package disklog_test

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// damageRun is one log under random rounds, power cuts, damaged segment headers and recoveries cut short,
// and what it acknowledged. Every chunk written whole holds one of four contents, so headers share bytes.
type damageRun struct {
	*harness
	seed   uint64
	r      *core.Rand
	data   [4][]byte
	next   uint64
	issued map[uint64]bool
	// acked is each acknowledged version's LSN, dropped the versions an open left out, slots each slot in use
	// by an acknowledged write and its version, and freed the versions whose slot was freed.
	acked          map[uint64]uint64
	dropped, freed map[uint64]bool
	slots          map[core.LBA]uint64
	// before is each segment's first block as it was when a round wrote a header over it last.
	before map[uint32][]byte
	// recs is where each acknowledged record of a segment in use lies, sent the header blocks the log wrote at each place last, and
	// wrote what recovery wrote, began what the log wrote before the start was done.
	recs         map[core.LBA]placed
	sent         map[core.LBA][]byte
	wrote, began []core.Action
	starting     bool
	// opening is set while a round that opens a segment may be in flight, hurt once a header was damaged.
	opening, hurt bool
	misreads      int
}

// placed is a record's LSN and its blocks in its segment.
type placed struct {
	lsn    uint64
	blocks core.LBA
}

// [property] Among random power cuts and recoveries cut short, damage to headers never loses an acknowledged round
// unseen: the log refuses to open, or keeps every one, or drops at most commit_depth of them off its end and says
// so, or names one further back as lost. The damage is to up to 3 of the newest segment headers (zeros, an earlier
// content of the block, chunk data or one bit), to one record's header behind the last rounds, or to one read of a
// header. Undamaged, the log always opens with all of them, after one bad read at the second start at the latest. No
// dropped round comes back, and no write lands on an acknowledged record, but for recovery's that sets its header right. A quarter of the seeds are a log that never
// writes a chunk slot, a control-plane voter's.
//
// With the bug planted back, 2,000 seeds find a lane going on over a lost header, a record header believed after one
// read, #237's refusal after a plain power cut and its silent drop, and #242's skipped doubt mark. They miss #243,
// #245, #246 and #242's other two cases, a damaged header taken for a power cut's (#237), a lost header that a
// dropped round behind it hides, and a segment header believed after one read: scripted tests hold those.
func TestDamagedSegmentHeadersNeverLoseARoundUnseen(t *testing.T) {
	t.Parallel()
	data := [4][]byte{chunkData(0, 1), chunkData(1, 1), chunkData(2, 1), chunkData(3, 1)}
	var opened, refused, reported, cut int
	run := func(seed uint64) {
		r := core.NewRand(sim.Salted(seed))
		cfg := testConfig(128)
		cfg.CommitDepth = int(r.Range(1, 4))
		cfg.NoTrim, cfg.NoSlots = r.Chance(1, 2), r.Chance(1, 4)
		d := &damageRun{harness: slotHarness(t, core.BlocksPerChunk, 24, cfg), seed: seed, r: r, data: data, issued: map[uint64]bool{},
			acked: map[uint64]uint64{}, dropped: map[uint64]bool{}, freed: map[uint64]bool{}, slots: map[core.LBA]uint64{}, before: map[uint32][]byte{}, recs: map[core.LBA]placed{}, sent: map[core.LBA][]byte{}}
		d.onEvent, d.onWrite, d.byLog = d.durable, d.noteHeader, true
		d.holds = func(after uint64) []core.LBA { return d.records(func(p placed) bool { return p.lsn <= after }) }
		defer d.sayStarts()
		for range 6 {
			d.rounds()
			acked := d.log.DurableLSN()
			d.crashRandom(r)
			d.damageHeaders()
			misreads := d.misreads
			d.starting, d.began = true, d.began[:0]
			res, short := d.recoverShort()
			if res.err != nil && d.misreads > misreads {
				// The log may refuse over one bad read, as of the manifest, and opens at the next start.
				res = d.recover(disklog.ModeOpen)
			}
			if short {
				cut++
			}
			if res.err != nil {
				if !d.hurt {
					t.Fatalf("seed %d: an undamaged log acknowledged to LSN %d did not open: %v", seed, acked, res.err)
				}
				refused++
				return
			}
			opened++
			if res.durable < acked {
				if !d.hurt || res.headerless == 0 || acked-res.durable > uint64(cfg.CommitDepth) {
					t.Fatalf("seed %d: opened at LSN %d of %d acknowledged at commit_depth %d, a header damaged %v, recovery cut short %v, reporting LSN %d dropped under no header",
						seed, res.durable, acked, cfg.CommitDepth, d.hurt, short, res.headerless)
				}
				reported++
			}
			d.check(res)
			d.starting = false
		}
	}
	seeds.Run(t, 1, 200, run)
	if !seeds.Meet(t, 201, seeds.For(51, 1500), func() bool { return opened != 0 && refused != 0 && reported != 0 && cut != 0 }, run) {
		t.Fatalf("seeds missed a case: %d opens, %d refused, %d reporting a dropped round, %d recoveries cut short", opened, refused, reported, cut)
	}
	t.Logf("%d opens, %d refused, %d reporting a dropped round, %d recoveries cut short", opened, refused, reported, cut)
}

func (d *damageRun) durable(ev disklog.Event) {
	if ev.Kind != disklog.Durable {
		return
	}
	d.place(ev)
	for _, e := range ev.Entries {
		if e.Kind == disklog.EntrySlot {
			d.slots[d.geo.SlotLBA(e.Segment, e.Slot)] = e.Version
		}
		if e.Kind == disklog.EntrySlot || e.Kind == disklog.EntryWrite {
			d.acked[e.Version] = ev.LSN
			delete(d.issued, e.Version)
		}
	}
}

func (d *damageRun) place(ev disklog.Event) {
	p := placed{ev.LSN, core.LBA(ev.HeaderBlocks)}
	for _, e := range ev.Entries {
		if e.Kind == disklog.EntryWrite {
			p.blocks += core.LBA(e.Count)
		}
	}
	d.recs[ev.LBA] = p
}

// noteSent keeps the header blocks of the record a round writes; the zeros behind a TRIM are no round's.
func (d *damageRun) noteSent(a core.Action) {
	var b []byte
	for _, v := range a.Vec {
		b = append(b, d.pool.Bytes(v.Buf)[:v.Len]...)
	}
	at := a.LBA
	if len(b) == 0 {
		return
	}
	if uint64(at)%core.BlocksPerChunk == 0 {
		at, b = at+1, b[core.BlockSize:]
	}
	d.sent[at] = b[:int(binary.LittleEndian.Uint16(b[6:]))*core.BlockSize]
}

// intact fails the run if the write a lands on an acknowledged record of a segment nobody freed, but for one of recovery's that leaves
// the record's header as the log sent it: a sector of it that a power cut kept from landing, or that was damaged, is written back.
func (d *damageRun) intact(a core.Action, recovery bool) {
	end := a.LBA + core.LBA(a.Len/core.BlockSize)
	for lba, p := range d.recs {
		if a.LBA >= lba+p.blocks || lba >= end {
			continue
		}
		sent := d.sent[lba]
		if n := core.LBA(len(sent) / core.BlockSize); recovery && a.LBA >= lba && end <= lba+n && bytes.Equal(d.read(lba, uint64(n)), sent) {
			continue
		}
		d.t.Fatalf("seed %d: a write of %d bytes at block %d lands on the acknowledged record of LSN %d, at %d+%d", d.seed, a.Len, a.LBA, p.lsn, lba, p.blocks)
	}
}

func (d *damageRun) noteHeader(a core.Action) {
	switch {
	case d.rec != nil:
		d.wrote = append(d.wrote, a)
	case d.log != nil:
		if d.starting {
			d.began = append(d.began, a)
		} else {
			d.intact(a, false)
		}
		if !isSlotWrite(a) {
			d.noteSent(a)
		}
	}
	if d.log == nil || d.rec != nil || uint64(a.LBA)%core.BlocksPerChunk != 0 || isSlotWrite(a) {
		return
	}
	d.before[uint32(uint64(a.LBA)/core.BlocksPerChunk)] = bytes.Clone(d.read(a.LBA, 1))
	d.opening = true
}

func (d *damageRun) version() uint64 {
	d.next++
	d.issued[d.next] = true
	return d.next
}

// rounds writes, frees and checkpoints at random, and leaves some rounds in flight: often one that opens a
// segment, its writes done and no flush.
func (d *damageRun) rounds() {
	r, big := d.r, d.r.Chance(1, 2)
	for range r.Range(20, 200) {
		if d.opening && r.Chance(1, 4) {
			for i := len(d.pending) - 1; i >= 0; i-- {
				if d.pending[i].act.Kind == core.ActDiskWrite {
					d.step(i)
				}
			}
			return
		}
		d.opening = false
		room := d.log.Queued()+d.log.InFlight() < 6 && d.log.FreeSegments() > 4
		switch inUse := d.log.SlotsInUse(nil); {
		case r.Chance(1, 25):
			d.run()
			if d.log.FreeSegments() > 4 {
				d.checkpoint()
			}
		case r.Chance(1, 10):
			d.freeSegments()
		case !d.cfg.NoSlots && r.Chance(1, 6) && room && len(inUse) < 6 && d.slotReady(core.NoBuf):
			v := d.version()
			d.submit(disklog.Hot, d.whole(uint32(r.Below(16)), v, d.data[v%4]))
		case r.Chance(1, 2) && room:
			n := uint16(r.Range(1, 8))
			if big {
				n = uint16(r.Range(40, 120))
			}
			d.submit(disklog.Stream(r.Below(2)), d.write(uint32(r.Below(16)), n, d.version()))
		case r.Chance(1, 3) && len(inUse) > 0:
			lba := inUse[r.Below(uint64(len(inUse)))]
			d.freeSlot(lba)
			d.freed[d.slots[lba]] = true
			delete(d.slots, lba)
		case len(d.pending) > 0:
			var ready []int
			for i := range d.pending {
				if d.eligible(i) {
					ready = append(ready, i)
				}
			}
			d.step(ready[r.Below(uint64(len(ready)))])
		}
	}
}

// checkpoint has an index hold what the log wrote so far, and sends reads to it from then on.
func (d *damageRun) checkpoint() {
	if err := d.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: d.harness.acked()}}); err != nil {
		d.t.Fatalf("seed %d: %v", d.seed, err)
	}
	if err := d.log.EndCheckpoint(&d.ctx, &d.out); err != nil {
		d.t.Fatalf("seed %d: %v", d.seed, err)
	}
	d.absorb()
	d.run()
}

func (d *damageRun) freeSlot(lba core.LBA) {
	if err := d.log.FreeSlot(lba, &d.out); err != nil {
		d.t.Fatalf("seed %d: %v", d.seed, err)
	}
	d.absorb()
}

// freeSegments frees half the segments the cleaner may take, as if it had moved what they hold.
func (d *damageRun) freeSegments() {
	for s := uint32(1); s < d.geo.SegmentCount; s++ {
		u, stream := d.log.Usage(s)
		if stream == disklog.Meta || u.State != disklog.SegmentUsed || !d.log.Cleanable(s) || d.log.HoldsPiece(s) || d.log.HoldsManifestPiece(s) || d.r.Chance(1, 2) {
			continue
		}
		if err := d.log.AddLive(s, -int(u.Live)); err != nil {
			d.t.Fatalf("seed %d: %v", d.seed, err)
		}
		if err := d.log.Free(&d.ctx, s, &d.out); err != nil {
			d.t.Fatalf("seed %d: %v", d.seed, err)
		}
		maps.DeleteFunc(d.recs, func(lba core.LBA, _ placed) bool { return uint32(uint64(lba)/core.BlocksPerChunk) == s })
		d.absorb()
	}
}

// damageHeaders damages, five times in six, the headers of the newest one to three used segments, or flips a bit in
// the header of one of the four newest records that replay may start past and that aren't among the last commit_depth
// rounds, one of which reads as torn then and is dropped with no word.
func (d *damageRun) damageHeaders() {
	fault := d.r.Below(6)
	switch fault {
	case 0:
		return
	case 5:
		behind := d.records(func(p placed) bool {
			return p.lsn <= d.log.ReplayFloor() && p.lsn+uint64(d.cfg.CommitDepth) < d.log.DurableLSN()
		})
		if len(behind) > 0 {
			disklogtest.RotHeader(d.disk, behind[d.r.Below(uint64(min(len(behind), 4)))], int(d.r.Below(56)), 1<<d.r.Below(8))
			d.hurt = true
		}
		return
	}
	seqs := map[uint32]uint64{}
	for s := uint32(1); s < d.geo.SegmentCount; s++ {
		if u, stream := d.log.Usage(s); u.State == disklog.SegmentUsed && stream != disklog.Meta {
			if hd, err := disklog.DecodeSegmentHeader(d.read(d.geo.LBA(s, 0), 1)); err == nil {
				seqs[s] = hd.Seq
			}
		}
	}
	segs := slices.SortedFunc(maps.Keys(seqs), func(a, b uint32) int { return cmp.Compare(seqs[b], seqs[a]) })
	for _, s := range segs[:min(len(segs), int(d.r.Range(1, 3)))] {
		b := make([]byte, core.BlockSize)
		switch fault {
		case 2:
			if b = d.before[s]; b == nil {
				continue
			}
		case 3:
			b = d.data[1][:core.BlockSize]
		case 4:
			b = bytes.Clone(d.read(d.geo.LBA(s, 0), 1))
			b[d.r.Below(52)] ^= 1 << d.r.Below(8)
		}
		d.disk.Put(d.geo.LBA(s, 0), b)
		d.hurt = true
	}
}

// records is the headers of the acknowledged records that match, the newest first.
func (d *damageRun) records(match func(placed) bool) (lbas []core.LBA) {
	for lba, p := range d.recs {
		if match(p) {
			lbas = append(lbas, lba)
		}
	}
	slices.SortFunc(lbas, func(a, b core.LBA) int { return cmp.Compare(d.recs[b].lsn, d.recs[a].lsn) })
	return lbas
}

// recoverShort recovers the log, one time in three cutting the power once on the way, at a write mostly, and one
// time in three, if no header is damaged, with one read of one, of a newest record or of its segment, a bit wrong.
func (d *damageRun) recoverShort() (res *recovered, short bool) {
	at, n, cuts := d.r.Range(1, 60), uint64(0), d.r.Chance(1, 3)
	misread, skip, bad := core.LBA(0), d.r.Below(3), !d.hurt && d.r.Chance(1, 3)
	if newest := d.records(func(placed) bool { return true }); bad && len(newest) > 0 {
		misread = newest[d.r.Below(uint64(min(len(newest), 4)))]
		if d.r.Chance(1, 2) {
			misread -= misread % core.BlocksPerChunk
		}
	}
	byteAt, flipped := int(d.r.Below(52)), false
	d.wrote = d.wrote[:0]
	res = d.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
		if flipped {
			d.disk.FlipBit(misread, byteAt, 1)
			misread, flipped = 0, false
		}
		if misread != 0 && a.Kind == core.ActDiskRead && a.LBA <= misread && misread < a.LBA+core.LBA(a.Len/core.BlockSize) {
			if flipped = skip == 0; flipped {
				disklogtest.RotHeader(d.disk, misread, byteAt, 1)
				d.misreads++
			}
			skip--
		}
		n++
		write := a.Kind == core.ActDiskWrite
		if !cuts || short || n < at && !write || write && d.r.Chance(1, 2) {
			return false
		}
		d.disk.CrashRandom(d.r)
		short = true
		return true
	})
	if flipped {
		d.disk.FlipBit(misread, byteAt, 1)
	}
	return res, short
}

// check holds what replay and the slots gave to what the run acknowledged, then frees each slot of a round
// nobody was told of, as the store's index does.
func (d *damageRun) check(res *recovered) {
	floor, replayed, there := res.durable, map[uint64]bool{}, map[uint64]bool{}
	for _, ix := range res.loaded.Indexes {
		floor = min(floor, ix.ReplayLSN)
	}
	if len(res.loaded.Indexes) == 0 {
		floor = 0
	}
	for _, l := range res.lostRecords {
		if !d.hurt {
			d.t.Fatalf("seed %d: an undamaged log lost LSN %d", d.seed, l.LSN)
		}
		replayed[l.LSN] = true
		for v, lsn := range d.acked {
			if lsn == l.LSN {
				d.dropped[v] = true
				delete(d.acked, v)
			}
		}
	}
	told := func(lsn uint64) bool { return lsn > res.durable || res.headerless != 0 && lsn >= res.headerless }
	maps.DeleteFunc(d.recs, func(_ core.LBA, p placed) bool { return told(p.lsn) || replayed[p.lsn] })
	for _, a := range d.began {
		d.intact(a, false)
	}
	for _, ev := range res.replayed {
		replayed[ev.LSN] = true
		d.place(ev)
		for _, e := range ev.Entries {
			if e.Kind != disklog.EntrySlot && e.Kind != disklog.EntryWrite {
				continue
			}
			there[e.Version] = true
			lsn, acked := d.acked[e.Version]
			if d.dropped[e.Version] || acked && lsn != ev.LSN || !acked && !d.issued[e.Version] {
				d.t.Fatalf("seed %d: LSN %d replays version %d: acknowledged %v at LSN %d, dropped by an earlier open %v", d.seed, ev.LSN, e.Version, acked, lsn, d.dropped[e.Version])
			}
			d.acked[e.Version] = ev.LSN
			delete(d.issued, e.Version)
			if e.Kind == disklog.EntrySlot && !d.freed[e.Version] {
				d.slots[d.geo.SlotLBA(e.Segment, e.Slot)] = e.Version
			}
		}
	}
	for _, a := range d.wrote {
		d.intact(a, true)
	}
	for lsn := floor + 1; lsn <= res.durable; lsn++ {
		if !replayed[lsn] {
			d.t.Fatalf("seed %d: opened at LSN %d without LSN %d, which recovery does not name lost", d.seed, res.durable, lsn)
		}
	}
	for v, lsn := range d.acked {
		// A start's own record may have taken the LSN since, where one before was cut short.
		if lsn > floor && !there[v] && !told(lsn) {
			d.t.Fatalf("seed %d: version %d, acknowledged as LSN %d, is gone with no word", d.seed, v, lsn)
		}
	}
	for v := range d.issued {
		d.dropped[v] = true
	}
	clear(d.issued)
	for v, lsn := range d.acked {
		if told(lsn) && !there[v] {
			d.dropped[v] = true
			delete(d.acked, v)
		}
	}
	inUse := d.log.SlotsInUse(nil)
	for lba, v := range d.slots {
		switch {
		case d.dropped[v]:
			delete(d.slots, lba)
		case !slices.Contains(inUse, lba) || !bytes.Equal(d.read(lba, core.BlocksPerChunk), d.data[v%4]):
			d.t.Fatalf("seed %d: the slot at LBA %d of acknowledged version %d is in use %v, or its data is gone", d.seed, lba, v, slices.Contains(inUse, lba))
		}
	}
	for _, lba := range inUse {
		if _, ok := d.slots[lba]; !ok {
			d.freeSlot(lba)
		}
	}
}
