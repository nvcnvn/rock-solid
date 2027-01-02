package chunkstore

import (
	"maps"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// relogIOBit marks the reads of a held item logged again, among the cleaner's IO IDs.
const relogIOBit = 1 << 61

// relog is the held item the store logs again, one at a time: its entry and LSN, which find it
// among the pending ops, the reads that fetch its record's header and its blocks, the slot it pins
// while a slot write's header goes out, and once sent, its ticket. An lsn of 0 is none. bytes is
// what relogs have made durable since the log opened. The store looks for the next only once
// writtenBytes reaches next, a quarter window after it last looked or a relog failed, at once after one landed, or
// once the cleaner, short of room, finds no victim: the look scans every op. unreadable is the LSN of the held record whose blocks or header last failed to
// read or decode, and fails how many times in a row (relogFailed).
type relog struct {
	entry      disklog.Entry
	lsn        uint64
	hdr, data  core.IOBuf
	reads      int
	failed     bool
	slot       core.LBA
	ticket     disklog.Ticket
	sent       bool
	next       uint64
	bytes      uint64
	unreadable uint64
	fails      uint
}

// writtenBytes is the bytes the log has made durable since it opened but for relogs and the
// cleaner's copies, checkpoints and merges: an item's lag counts only what the store's own
// writes logged after it, so neither a relog nor the cleaning it causes makes an item lag.
func (s *Store) writtenBytes() uint64 {
	d := s.log.DurableBytes()
	return d - min(d, s.cl.relog.bytes+s.log.BackgroundBlocks()*core.BlockSize)
}

// relogHeld begins logging again the oldest durable item of a gated write or punch not yet mapped
// nor dropped once it lags the log by a replay window of written bytes, so the replay floor it
// holds can pass its first record. Each held byte is logged again at most once per window of
// written bytes, and only while the blocks held add up to less than a window, so relogs write
// less than the other writes do; held blocks past a window leave the floor held, as ReplayFloor
// reports. Replay holds the new record as it held the first, keeps only the newer of the two
// (hold), and leaves out one whose version the index it started from maps (unindexed). A decision the store logged after the first record settles the item at replay
// before the new one would be read, so none is logged once the index holds a decision past the
// item's interval, or while a persist is in flight: the new record must come before any decision
// that settles it, and the hot lanes decisions share, which take items in submit order, keep that order.
//
// With short set, the disk is short of room and the cleaner has no victim: the held floor may be what keeps
// every dead block from it, and a full disk writes no more bytes to pace a look. The item then need lag only by
// a quarter segment, since writes that come together leave it no more before they stall, and by the blocks held, so relogs
// write about as many blocks as the other writes at most, headers aside. One whose record
// last failed to read keeps its own pace (relogFailed).
func (s *Store) relogHeld(ctx *core.Context, short bool) {
	rl, written := &s.cl.relog, s.writtenBytes()
	due := written >= rl.next
	if rl.lsn != 0 || rl.reads > 0 || s.phase != serving || len(s.persists) > 0 || !due && !short {
		return
	}
	if due {
		rl.next = written + s.cfg.Log.MaxReplayBytes/4
	}
	it, held := s.oldestHeld()
	lag := s.cfg.Log.MaxReplayBytes
	if short && it != nil && it.lsn != rl.unreadable {
		due, lag = true, min(lag, max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize/4))
	}
	if !due || it == nil || held >= s.cfg.Log.MaxReplayBytes || written-min(it.pos, written) < lag || !s.gates(&it.entry) {
		return
	}
	*rl = relog{entry: it.entry, lsn: it.lsn, next: rl.next, bytes: rl.bytes, unreadable: rl.unreadable, fails: rl.fails}
	switch it.entry.Kind {
	case disklog.EntryWrite:
		s.relogRead(ctx, &rl.data, it.lba+core.LBA(it.headerBlocks)+core.LBA(it.payload/core.BlockSize), uint32(it.entry.Count), 0)
	case disklog.EntrySlot:
		rl.slot = s.ix.slotLBA(&it.entry)
		s.pinned[rl.slot]++
	default:
		s.sendRelog(ctx)
		return
	}
	s.relogRead(ctx, &rl.hdr, it.lba, it.headerBlocks, 1)
	if rl.reads == 0 {
		s.endRelog(ctx)
	}
}

// oldestHeld is the durable item with the oldest LSN of a gated op neither mapped nor dropped
// whose entries replay all holds, nil for none, and the bytes of the blocks such items log. A
// recovery's op also logs its recovered and resend entries, and a write's a freeze, which replay
// applies where it reads them rather than holding them: logged again, they would apply twice or
// out of place, so their ops keep the floor.
func (s *Store) oldestHeld() (*item, uint64) {
	var oldest *item
	var bytes uint64
	for i := range s.ops {
		o := &s.ops[i]
		if o.kind == opRead || o.kind == 0 || !o.req.Gated || o.dropped || slices.ContainsFunc(o.items, func(it item) bool { return !heldKind(it.entry.Kind) }) {
			continue
		}
		for j := range o.items {
			it := &o.items[j]
			if it.state != itemDurable {
				continue
			}
			bytes += loggedBlocks(&it.entry) * core.BlockSize
			if oldest == nil || it.lsn < oldest.lsn {
				oldest = it
			}
		}
	}
	return oldest, bytes
}

// loggedBlocks is the blocks a record holds for entry e: a slot write's lie in its slot.
func loggedBlocks(e *disklog.Entry) uint64 {
	if e.Kind == disklog.EntryWrite {
		return uint64(e.Count)
	}
	return 0
}

// heldItem is the held item relog names, nil once it is mapped, dropped or failed.
func (s *Store) heldItem() *item {
	rl := &s.cl.relog
	for i := range s.ops {
		o := &s.ops[i]
		if o.kind == opRead || o.kind == 0 || !o.req.Gated || o.dropped {
			continue
		}
		if j := slices.IndexFunc(o.items, func(it item) bool { return it.state == itemDurable && it.lsn == rl.lsn && it.entry == rl.entry }); j >= 0 {
			return &o.items[j]
		}
	}
	return nil
}

// relogFailed notes that held record lsn failed to read or decode, and puts the next look off a
// quarter window doubled per failure of the record in a row, up to 8 windows: a transient error
// delays the floor by half a window, and a bad sector or a damaged header is read once per 8
// windows rather than every quarter. The look comes no later than half the free segments outside
// the reserve, nor sooner than a segment: written bytes, which pace it, stop once the held floor
// fills the disk, so a later look would never come after the error cleared. The floor holds at the
// record meanwhile, as ReplayFloor says; once its PG decides it, read repair fetches its mapped
// blocks from another member.
func (s *Store) relogFailed(lsn uint64) {
	rl := &s.cl.relog
	if rl.unreadable != lsn {
		rl.unreadable, rl.fails = lsn, 0
	}
	rl.fails++
	segment := uint64(s.sb.SegmentBlocks) * core.BlockSize
	room := uint64(max(s.log.FreeOutsideReserve(), 0)) * segment
	rl.next = s.writtenBytes() + min(s.cfg.Log.MaxReplayBytes/4<<min(rl.fails, 5), max(room/2, segment))
}

// relogRead reads the given number of blocks at lba into a new buffer at *buf, as read number
// part of the relog (0 the blocks, 1 the header); with no buffer the relog fails.
func (s *Store) relogRead(ctx *core.Context, buf *core.IOBuf, lba core.LBA, blocks uint32, part uint64) {
	b, err := ctx.Pool.Alloc(int(blocks) * core.BlockSize)
	if err != nil {
		s.cl.relog.failed = true
		return
	}
	*buf = b
	s.cl.relog.reads++
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActDiskRead, IO: core.IOID(cleanIOBit | relogIOBit | part), LBA: lba, Buf: b, Len: uint64(blocks) * core.BlockSize})
}

// relogReadDone takes a completed read of the relog; once both are in, it sends the new record.
func (s *Store) relogReadDone(ctx *core.Context, derr core.DiskError) {
	rl := &s.cl.relog
	rl.reads--
	if derr != core.DiskOK {
		s.ioErrs.add(ctx.Now)
		rl.failed = true
		s.relogFailed(rl.lsn)
	}
	if rl.reads > 0 {
		return
	}
	if rl.failed || rl.lsn == 0 || s.phase != serving {
		s.endRelog(ctx)
		return
	}
	s.sendRelog(ctx)
}

// sendRelog logs the held item again, with the checksums its first record holds, if it is still
// held and no decision has come since.
func (s *Store) sendRelog(ctx *core.Context) {
	rl := &s.cl.relog
	it := s.heldItem()
	if it == nil || len(s.persists) > 0 || !s.gates(&it.entry) {
		s.endRelog(ctx)
		return
	}
	var crcs []uint32
	if rl.hdr != core.NoBuf {
		hdr := ctx.Pool.Bytes(rl.hdr)[:it.headerBlocks*core.BlockSize]
		offset := uint32(uint64(it.lba) % uint64(s.sb.SegmentBlocks))
		sums, _, err := disklog.BlocksCRCs(hdr, s.sb.LogID, offset, &it.entry, it.headerBlocks+uint32(it.payload/core.BlockSize))
		if err != nil {
			s.relogFailed(it.lsn)
			s.endRelog(ctx)
			return
		}
		crcs = make([]uint32, it.entry.Count)
		for k := range crcs {
			crcs[k] = core.GetCRC32C(sums[k*core.CRC32CSize:])
		}
	}
	t, err := s.log.Relog(ctx, disklog.Item{Entry: it.entry, Buf: rl.data, CRCs: crcs}, &s.lout)
	if err != nil {
		s.endRelog(ctx)
		return
	}
	rl.data, rl.ticket, rl.sent = core.NoBuf, t, true
	s.freeRelogBufs(ctx)
}

// relogResolved takes the relog's record once the log resolves it, reporting whether ticket t was
// it: durable as entry i of ev, its header and blocks count in bytes, and the item, if still held,
// is held there from now on, its blocks out of the live count as the first record's are; one no
// longer held leaves the new record's blocks uncounted, as no map will refer to them, though a
// slot dropped in memory alone waits on this record too, as replay holds it. A record shared with other entries counts its whole header, so no relog byte counts as written.
func (s *Store) relogResolved(t disklog.Ticket, ev *disklog.Event, i int) bool {
	rl := &s.cl.relog
	if !rl.sent || t != rl.ticket {
		return false
	}
	if i >= 0 {
		moved := item{entry: ev.Entries[i], lba: ev.LBA}
		rl.bytes += (uint64(ev.HeaderBlocks) + loggedBlocks(&moved.entry)) * core.BlockSize
		if it := s.heldItem(); it != nil {
			it.lba, it.headerBlocks, it.payload, it.lsn, it.pos = ev.LBA, ev.HeaderBlocks, ev.Payloads[i], ev.LSN, s.writtenBytes()
		} else if rl.slot != 0 {
			s.holdSlot(rl.slot, ev.LSN)
		}
		s.unmappedLive(&moved, -1)
		rl.next = 0
	}
	s.endRelog(nil)
	return true
}

// endRelog ends the relog, unpinning its slot, and frees its buffers once no read of them is out.
func (s *Store) endRelog(ctx *core.Context) {
	rl := &s.cl.relog
	if rl.slot != 0 {
		s.unpin(rl.slot)
	}
	rl.slot, rl.lsn, rl.sent = 0, 0, false
	if ctx != nil && rl.reads == 0 {
		s.freeRelogBufs(ctx)
	}
}

func (s *Store) freeRelogBufs(ctx *core.Context) {
	rl := &s.cl.relog
	for _, b := range []*core.IOBuf{&rl.hdr, &rl.data} {
		if *b != core.NoBuf {
			ctx.Pool.Free(*b)
			*b = core.NoBuf
		}
	}
}

// hold holds a replayed write, punch or writer back for a decision, keeping each chunk's held
// items in version order, which settleHeld and gateHeld take as the order the versions were
// written in: a copy logged again lies past newer versions of its chunk. One read twice keeps the
// later copy in the earlier one's place, and a writer comes before the rest of its version, which
// the index takes as the version's last entries.
func (s *Store) hold(it item) {
	c := PoolChunk{it.entry.Pool, it.entry.Chunk}
	at := s.heldOf(c)
	k := len(at)
	for j := len(at) - 1; j >= 0; j-- {
		h := &s.held[at[j]]
		s.heldSteps++
		if h.entry == it.entry {
			*h = it
			return
		}
		if h.entry.Version < it.entry.Version {
			break
		}
		if h.entry.Version > it.entry.Version || it.entry.Kind == disklog.EntryWriter {
			k = j
		}
	}
	at = append(at, int32(len(s.held)))
	s.heldAt[c] = at
	s.held = append(s.held, it)
	for j := len(at) - 1; j > k; j-- {
		s.held[at[j]] = s.held[at[j-1]]
	}
	s.held[at[k]] = it
}

// heldOf is where held keeps chunk c's items, in version order.
func (s *Store) heldOf(c PoolChunk) []int32 {
	if s.heldAt == nil {
		s.heldAt = map[PoolChunk][]int32{}
		s.heldSteps += uint64(len(s.held))
		for i := range s.held {
			e := &s.held[i].entry
			h := PoolChunk{e.Pool, e.Chunk}
			s.heldAt[h] = append(s.heldAt[h], int32(i))
		}
	}
	return s.heldAt[c]
}

// releaseHeld takes the held items release accepts out of held.
func (s *Store) releaseHeld(release func(it item) bool) {
	n := len(s.held)
	if s.held = slices.DeleteFunc(s.held, release); len(s.held) != n {
		s.heldAt = nil
	}
}

// dropHeldAbove drops the held versions of drop e's chunk above e's.
func (s *Store) dropHeldAbove(e *disklog.Entry) {
	if len(s.heldOf(PoolChunk{e.Pool, e.Chunk})) == 0 {
		return
	}
	s.releaseHeld(func(it item) bool {
		if it.entry.Pool != e.Pool || it.entry.Chunk != e.Chunk || it.entry.Version <= e.Version {
			return false
		}
		s.dropSlot(&it)
		return true
	})
}

// replay applies a replayed record's entries in order, holding back each write and punch of an interval at or past its
// PG's newest persisted decision: that decision's peering, or a later one, may drop it, and only the next marker says
// which. A decision marker settles the held versions of its PG, and a drop drops those of its chunk. A part of a version whose end
// it has not read waits for it (waitsForEnd), and is never mapped if the log ends first.
func (s *Store) replay(ev *disklog.Event) error {
	s.noteLost(ev)
	for i := range ev.Entries {
		e := &ev.Entries[i]
		if s.waitsForEnd(e) {
			if s.parts == nil {
				s.parts = map[PoolChunk][]item{}
			}
			c := PoolChunk{e.Pool, e.Chunk}
			s.parts[c] = append(s.parts[c], item{entry: *e, state: itemDurable, lba: ev.LBA, headerBlocks: ev.HeaderBlocks, payload: ev.Payloads[i], lsn: ev.LSN})
			continue
		}
		if s.readEntry(e) {
			if e.Kind == disklog.EntryWriter {
				s.ix.trim(e, s.ix.watermark(e.Pool, e.Chunk, uint32(e.Length), e.Session, e.Incarnation))
			}
			s.hold(item{entry: *e, state: itemDurable, lba: ev.LBA, headerBlocks: ev.HeaderBlocks, payload: ev.Payloads[i], lsn: ev.LSN})
			continue
		}
		if e.Kind == disklog.EntryRecovered || heldKind(e.Kind) && e.Last {
			s.endParts(e)
		}
		if e.Kind == disklog.EntryRecovered {
			s.recoveredHeld(e)
		}
		if e.Kind == disklog.EntryDropped {
			s.dropHeldAbove(e)
		}
		s.apply = disklog.Event{Kind: ev.Kind, LSN: ev.LSN, LBA: ev.LBA, HeaderBlocks: ev.HeaderBlocks, Entries: ev.Entries[i : i+1], Payloads: ev.Payloads[i : i+1]}
		if err := s.ix.Apply(&s.apply); err != nil {
			return err
		}
		if e.Kind == disklog.EntryDecision {
			s.settleHeld(e)
		}
	}
	return nil
}

// waitsForEnd reports whether replay leaves e for the end of its version: no decision is to settle it, though its PG has one, and
// it is not the version's last entry. The record alone says so. The index may come from a checkpoint newer than the record, so
// neither what it lists nor what it holds of the chunk says anything of it.
func (s *Store) waitsForEnd(e *disklog.Entry) bool {
	if !heldKind(e.Kind) || e.Last || s.plant.mapOnReplay || s.plant.mapTornRefill {
		return false
	}
	if ch, _ := s.ix.Chunk(e.Pool, e.Chunk); s.plant.partByListing && (ch.Listed == 0 || e.Version < ch.Listed) {
		return false
	}
	marked := s.markedBelow(e.Pool, e.Chunk)
	return marked != math.MaxUint32 && intervalOf(e.Version) < marked
}

// endParts maps what replay read of the version that entry e ends. Parts of a refill of it cut short before are among them: they are
// the same version's blocks, so the same bytes, and the refill that ended lies over them.
func (s *Store) endParts(e *disklog.Entry) {
	c := PoolChunk{e.Pool, e.Chunk}
	if len(s.parts[c]) == 0 {
		return
	}
	left := slices.DeleteFunc(s.parts[c], func(it item) bool {
		s.heldSteps++
		if it.entry.Version != e.Version {
			return false
		}
		n := len(s.ix.freed)
		s.mapItem(&it)
		s.holdEmptied(n, it.lsn, true)
		return true
	})
	if s.parts[c] = left; len(left) == 0 {
		delete(s.parts, c)
	}
}

// readEntry notes what replay is about to do with entry e and reports whether it holds e back. It
// keeps in s.indexed, for each chunk replay holds entries of, the newest version the index replay
// started from maps whole, every one below it mapped or dropped for good, taken before a recovered
// entry replay applies raises it above versions still held. An entry replay applies over the index
// takes the chunk back to that entry, so its version and those after it are to be mapped again: a recovery under the version of a write the index maps is one such.
func (s *Store) readEntry(e *disklog.Entry) bool {
	held := s.gates(e)
	if !heldKind(e.Kind) && e.Kind != disklog.EntryRecovered {
		return false
	}
	c := PoolChunk{e.Pool, e.Chunk}
	v, ok := s.indexed[c]
	if !ok {
		if !held && heldKind(e.Kind) {
			return false
		}
		ch, _ := s.ix.Chunk(e.Pool, e.Chunk)
		v = ch.Whole
	}
	if !held {
		v = min(v, max(e.Version, 1)-1)
	}
	if s.indexed == nil {
		s.indexed = map[PoolChunk]uint64{}
	}
	s.indexed[c] = v
	return held
}

// unindexed is the held items its without those of versions the index replay started from already
// maps. Replay may find only some of such a version's records, when the store had logged part of it
// again and the replay point lies between: alone they look like a write a crash tore, and whole,
// mapped again, they would cover the newer versions whose records lie before the replay point.
func (s *Store) unindexed(its []item) []item {
	return slices.DeleteFunc(its, func(it item) bool {
		return it.entry.Version <= s.indexed[PoolChunk{it.entry.Pool, it.entry.Chunk}]
	})
}

// unindexedBy is unindexed for decision marker d's PG, whose notes go: d settles all replay holds of it, so what the
// index then maps is what it maps when replay next holds an entry.
func (s *Store) unindexedBy(d *disklog.Entry, its []item) []item {
	its = s.unindexed(its)
	maps.DeleteFunc(s.indexed, func(c PoolChunk, _ uint64) bool {
		return c.Pool == d.Pool && core.PGIndexOf(c.Chunk.Hash(), uint32(d.Length)) == d.Owner
	})
	return its
}

func heldKind(k disklog.EntryKind) bool {
	return k == disklog.EntryWrite || k == disklog.EntryPunch || k == disklog.EntrySlot || k == disklog.EntryWriter
}

// leaveUnmapped readies the index for the writes replay ends holding: a recovered entry made their chunk whole at
// versions still among them, and a checkpoint of that before the next decision would have a later replay leave them
// out. A chunk whole below all it holds is so in truth, by a recovery replay applied with its blocks, say.
func (s *Store) leaveUnmapped() {
	s.held, s.heldAt = s.unindexed(s.held), nil
	for k := range s.held {
		e := &s.held[k].entry
		if ch, ok := s.ix.Chunk(e.Pool, e.Chunk); ok && ch.Whole >= e.Version {
			ch.Whole = s.indexed[PoolChunk{e.Pool, e.Chunk}]
			s.ix.putChunk(e.Pool, e.Chunk, ch)
		}
	}
}

// settleHeld settles decision marker d's PG's held versions as Settle does, by the version its list or image entry names for the chunk, else by the newest held whole: those kept are mapped, the others dropped.
func (s *Store) settleHeld(d *disklog.Entry) {
	pgs := uint32(d.Length)
	var pg []item
	s.releaseHeld(func(it item) bool {
		if it.entry.Pool != d.Pool || core.PGIndexOf(it.entry.Chunk.Hash(), pgs) != d.Owner {
			return false
		}
		pg = append(pg, it)
		return true
	})
	pg = s.unindexedBy(d, pg)
	slices.SortStableFunc(pg, func(a, b item) int { return compareChunk(a.entry.Chunk, b.entry.Chunk) })
	for len(pg) > 0 {
		c := pg[0].entry.Chunk
		n := 1 + slices.IndexFunc(pg[1:], func(it item) bool { return it.entry.Chunk != c })
		if n == 0 {
			n = len(pg)
		}
		run := pg[:n]
		pg = pg[n:]
		keep := uint64(0)
		if ch, _ := s.ix.Chunk(d.Pool, c); ch.ListedIn == d.Interval {
			keep = ch.Listed
		} else if j := slices.IndexFunc(s.ix.imaged, func(cv ChunkVersion) bool { return cv.Chunk == c }); j >= 0 && !s.plant.ignoreImageFlag {
			keep = s.ix.imaged[j].Version
		} else {
			keep = wholeHeld(run, s.plant.settleTorn)
			for k := range run {
				run[k].remaps = true
			}
		}
		top := keep
		if !s.plant.settleByNumber {
			top = 0
			for _, it := range run {
				if v := it.entry.Version; v <= keep && intervalOf(v) == intervalOf(keep) {
					top = max(top, v)
				}
			}
		}
		for k := range run {
			if v := run[k].entry.Version; v <= top && (!s.mapsNoTorn() || slices.ContainsFunc(run, func(it item) bool { return it.entry.Version == v && it.entry.Last })) || s.plant.replayForgetsDrops {
				s.mapItem(&run[k])
			} else {
				s.dropSlot(&run[k])
				s.ix.recoveryDropped(d.Pool, c, run[k].entry.Version)
			}
		}
	}
	for _, c := range s.ix.ahead {
		s.ix.caughtDown(d.Pool, c)
	}
}

// settleListed settles what the store holds of the chunks persist o's list names, once o is durable, and marks the rest of what it
// holds of the decision's PG: a replay maps those at o's marker, whatever a later decision does with them.
func (s *Store) settleListed(ctx *core.Context, o *op, out *Output) {
	last := o.items[len(o.items)-1].entry
	for j := range o.items[:len(o.items)-1] {
		e := &o.items[j].entry
		// No chunk is unresolved here: PeerState answered only once the PG's were, and nothing of
		// the PG is ordered again before activation.
		_, _ = s.settle(ctx, e.Pool, e.Chunk, e.Version, false, out)
	}
	if last.Kind != disklog.EntryDecision {
		return
	}
	for i := range s.ops {
		if h := &s.ops[i]; h.kind != 0 && h.req.Gated && !h.dropped {
			for j := range h.items {
				if it := &h.items[j]; ofPG(&it.entry, last.Pool, last.Owner, uint32(last.Length)) {
					it.remaps = true
				}
			}
		}
	}
}
