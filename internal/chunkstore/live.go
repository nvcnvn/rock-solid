package chunkstore

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// ErrDiskTooSmall is a disk whose room outside the reserve its log sized by the formula holds no
// more than two replay windows, the ordinary lanes' open segments and clean_free: its log would
// stall with nothing it holds cleanable, and its grant gap would be 0.
var ErrDiskTooSmall = errors.New("chunkstore: disk too small for its log's reserve")

type itemState uint8

const (
	itemQueued itemState = iota
	itemDurable
	itemFailed
)

// item is one entry of an op's record; once durable, at is when it became so and pos the log's
// DurableBytes then, a replayed one's at taken when replay ended and its pos 0.
type item struct {
	entry        disklog.Entry
	buf          core.IOBuf
	ticket       disklog.Ticket
	state        itemState
	lba          core.LBA
	headerBlocks uint32
	payload      uint64
	lsn          uint64
	at           core.Tick
	pos          uint64
	// remaps is set for one that a later replay may map, though the store may drop it: a decision on the log left it
	// held, or replay judges it by the records it read alone.
	remaps bool
}

// ReplayFloor is what holds a store's replay floor and what waits on it: the oldest item durable but
// not yet mapped, as a gated write its PG has not decided is, past which no checkpoint's replay point
// moves; whether it is gated, whether its record failed to read when the store went to log it again, its chunk, when it became durable and the log bytes made durable since
// its newest record (since the store opened, for one replay held), relogs and the cleaner's aside; the segments the
// cleaner last found cleanable but for the floor and the chunk slots emptied past it; whether the
// store is short of clean_free while they wait; and max_replay_bytes, the window replay is paced by.
type ReplayFloor struct {
	Held, Gated     bool
	Unreadable      bool
	Pool            core.PoolID
	Chunk           core.ChunkID
	At              core.Tick
	LagBytes        uint64
	Segments, Slots int
	Short           bool
	WindowBytes     uint64
}

// ReplayFloor reports what holds the store's replay floor and what waits on it.
func (s *Store) ReplayFloor() ReplayFloor {
	f := ReplayFloor{WindowBytes: s.cfg.Log.MaxReplayBytes}
	if s.log == nil {
		return f
	}
	lsn := uint64(0)
	for i := range s.ops {
		o := &s.ops[i]
		if o.kind == opRead || o.kind == 0 {
			continue
		}
		for j := range o.items {
			if it := &o.items[j]; it.state == itemDurable && (!f.Held || it.lsn < lsn) {
				lsn, f.Held, f.Gated, f.Pool, f.Chunk, f.At = it.lsn, true, o.req.Gated, o.req.Pool, o.req.Chunk, it.at
				f.Unreadable = it.lsn == s.cl.relog.unreadable
				f.LagBytes = s.writtenBytes() - min(it.pos, s.writtenBytes())
			}
		}
	}
	for _, seg := range s.cl.floorSegs {
		if s.replayRemaps(seg) {
			f.Segments++
		}
	}
	for _, lba := range s.freed {
		if s.replayRemaps(uint32(uint64(lba) / uint64(s.sb.SegmentBlocks))) {
			f.Slots++
		}
	}
	f.Short = f.Segments+f.Slots > 0 && s.roomShort()
	return f
}

// mapGated maps a gated item, counting its blocks live again, as mapHeld does.
func (s *Store) mapGated(it *item) {
	s.unmappedLive(it, 1)
	if s.plant.gatedUnnoted {
		s.mapItem(it)
		return
	}
	s.mapHeld(it)
}

// mapHeld maps an item replay may hold again, gated or a member's of an interval at or past its
// PG's newest decision, and notes it against each segment whose records it took blocks from and
// each slot segment it emptied a chunk slot of.
func (s *Store) mapHeld(it *item) {
	n := len(s.ix.freed)
	s.mapItem(it)
	for _, c := range s.changes {
		if seg := uint64(c.Header) / uint64(s.sb.SegmentBlocks); c.Delta < 0 {
			s.overwrote[seg] = max(s.overwrote[seg], it.lsn)
		}
	}
	s.holdEmptied(n, it.lsn, true)
}

// holdEmptied notes, against its slot segment, each chunk slot the index freed past its first n freed slots by a record at
// LSN lsn: all of them if a replay may apply that record before the write it emptied the slot of (early), else those a write replay
// holds took blocks of first. A decision may drop that write, and a replay then leaves those blocks in the slot.
func (s *Store) holdEmptied(n int, lsn uint64, early bool) {
	for k, slot := range s.ix.freed[n:] {
		if early || s.replayRemaps(uint32(uint64(s.ix.freedBy[n+k])/uint64(s.sb.SegmentBlocks))) {
			s.holdSlot(slot, lsn)
		}
	}
}

// holdSlot keeps chunk slot slot from the log until the replay floor passes LSN lsn.
func (s *Store) holdSlot(slot core.LBA, lsn uint64) {
	seg := uint64(slot) / uint64(s.ix.segmentBlocks)
	s.overwrote[seg] = max(s.overwrote[seg], lsn)
}

// dropSlot queues for freeSlots the chunk slot of a durable slot write it dropped: no map ever
// refers to it, so the index never frees it. The slot may already wait in s.freed on this very
// write, and TakeFreed keeps out only the duplicates it would add itself, so dropSlot checks. A write
// no decision on the log settles is dropped in memory alone, and replay holds it again. One that remaps waits
// too. Any other drop needs no wait: a record after the write's names the version kept, and every replay that reads the
// write reads that record.
func (s *Store) dropSlot(it *item) {
	if it.entry.Kind != disklog.EntrySlot || it.state != itemDurable {
		return
	}
	lba := s.ix.slotLBA(&it.entry)
	if it.remaps || s.rec == nil && s.gates(&it.entry) {
		s.holdSlot(lba, it.lsn)
	}
	if !slices.Contains(s.freed, lba) {
		s.freed = append(s.freed, lba)
	}
}

// mapUngated maps an item that was not gated, as mapHeld does if replay would hold it. A slot a part of a refill emptied waits for the
// floor too: without the refill's end replay maps the version below there again, and a manifest written since may say the slot is free.
// Blocks outside slots need no such wait, as the read refuses one another chunk has (verify). A slot any other emptied of what a held
// write had left waits as after a repair.
func (s *Store) mapUngated(it *item) {
	if s.gates(&it.entry) && !s.plant.memberUnnoted {
		s.mapHeld(it)
	} else {
		n := len(s.ix.freed)
		s.mapItem(it)
		s.holdEmptied(n, it.lsn, s.waitsForEnd(&it.entry) && !s.plant.memberUnnoted)
	}
}

// floorDue reports whether room the store is short of waits for the replay floor to pass writes
// replay holds, two segments of it or more, the slots it would free and the segments the cleaner
// would take, and a checkpoint begun now would pass the oldest of them. When the newest durable
// manifest already passes it, a segment header is to name that manifest instead, while the log
// has a segment to open for it. Log bytes pace checkpoints and their naming, and a slot write adds
// almost none: whole-chunk overwrites could otherwise hold every slot until the disk is full.
func (s *Store) floorDue() bool {
	if !s.roomShort() {
		return false
	}
	room, oldest := uint64(0), uint64(0)
	hold := func(seg uint32, blocks uint64) {
		if w := s.overwrote[seg]; s.replayRemaps(seg) {
			room, oldest = room+blocks, cmp.Or(min(oldest, w), w)
		}
	}
	for _, seg := range s.cl.floorSegs {
		hold(seg, uint64(s.sb.SegmentBlocks))
	}
	for _, lba := range s.freed {
		hold(uint32(uint64(lba)/uint64(s.sb.SegmentBlocks)), core.BlocksPerChunk)
	}
	switch {
	case room < 2*uint64(s.sb.SegmentBlocks):
		return false
	case oldest <= s.log.NewestReplay():
		s.log.NameNewestIfRoom()
		return false
	}
	return s.replayPoint() >= oldest
}

// stallCured reports whether a stall with no victim waits on a checkpoint that lets the replay
// floor pass segments it holds back that the cleaner would gain from: it begins a due one while
// more segments are free than a cleaner pass takes and the reserve holds a checkpoint at its
// largest, which one set under the formula may not, or once the newest durable manifest passes
// them has a segment header name it, if that gets the log going. A stall whose checkpoint did not
// pass them, held by an unmapped write or another owner, is not cured that way again. Nor does a stall fail
// while the store reads the held item it is to log again, which may move that floor. A stall with a
// checkpoint due begins it if a segment is free: behind one that failed for room every item stalls.
func (s *Store) stallCured(ctx *core.Context, victim bool, out *Output) bool {
	if victim || s.log.CopiesStalled() || s.log.CheckpointStalled() {
		return false
	}
	if s.cl.relog.lsn != 0 && !s.cl.relog.sent {
		return true
	}
	if !s.checkpointing && s.log.CheckpointDue() && s.log.FreeSegments() > 0 {
		s.beginCheckpoint(ctx, true, out)
		return s.checkpointing
	}
	floor, rp, oldest := s.log.ReplayFloor(), s.replayPoint(), uint64(0)
	for seg := uint32(1); seg < s.sb.SegmentCount; seg++ {
		u, _ := s.log.Usage(seg)
		live := uint64(u.Live)
		if u.State == disklog.SegmentUsed && u.Newest > floor && u.Newest <= rp && s.copyCost(live)+moveCost(live)+1 < uint64(s.sb.SegmentBlocks) {
			oldest = cmp.Or(min(oldest, u.Newest), u.Newest)
		}
	}
	switch {
	case oldest == 0:
		return false
	case s.checkpointing:
		return true
	case oldest <= s.log.NewestReplay():
		s.log.NameNewestIfRoom()
		if !s.log.Hold() {
			// Starts the round that opens the naming segment, which no event would start.
			s.log.Release(ctx, &s.lout)
		}
		return !s.log.Stalled()
	case s.stallFor == oldest || s.log.FreeSegments() <= disklog.VictimsPerPass || s.log.Reserve() < s.cfg.formulaReserve(s.sb.SegmentBlocks):
		return false
	}
	s.stallFor = oldest
	s.beginCheckpoint(ctx, true, out)
	return s.checkpointing
}

// replayRemaps reports whether replay would map blocks in segment seg again: a write it holds,
// past the replay floor, took them out, or emptied a chunk slot there.
func (s *Store) replayRemaps(seg uint32) bool { return s.overwrote[seg] > s.log.ReplayFloor() }

// unmappedLive takes a gated item's blocks out of its segment's live count while the index does not map it (sign -1), or puts them back as it does (+1): the log counts a record's blocks live once durable.
func (s *Store) unmappedLive(it *item, sign int) {
	if it.entry.Kind != disklog.EntryWrite && it.entry.Kind != disklog.EntrySlot || it.entry.Count == 0 {
		return
	}
	if err := s.log.AddLive(uint32(uint64(it.lba)/uint64(s.sb.SegmentBlocks)), sign*int(it.entry.Count)); err != nil {
		panic("chunkstore: the usage table refused a gated item's count: " + err.Error())
	}
}

// pinSlot keeps the chunk slot of a durable slot write in a gated op in use until the op ends.
func (s *Store) pinSlot(it *item) {
	if it.entry.Kind == disklog.EntrySlot {
		s.pinned[s.ix.slotLBA(&it.entry)]++
	}
}

// piecesDead hands the log the run pieces the index no longer names, waking a resting cleaner.
func (s *Store) piecesDead(refs []disklog.BlobRef) {
	if len(refs) > 0 {
		s.cl.wakes++
	}
	if err := s.log.PiecesDead(refs); err != nil {
		panic("chunkstore: the log does not hold a piece the index wrote: " + err.Error())
	}
}

// reportLive hands the log's usage table the changes to record counts the index made, waking a
// resting cleaner when a count falls.
func (s *Store) reportLive() {
	s.changes = s.ix.TakeChanges(s.changes[:0])
	for _, c := range s.changes {
		if c.Delta < 0 {
			s.cl.wakes++
		}
		if err := s.log.AddLive(uint32(uint64(c.Header)/uint64(s.sb.SegmentBlocks)), int(c.Delta)); err != nil {
			panic("chunkstore: the usage table refused a record count change: " + err.Error())
		}
	}
}

// CheckUsage verifies that the log's usage table counts every block the index's records refer to.
func (s *Store) CheckUsage() error {
	if !s.Serving() {
		return nil
	}
	want := make([]uint32, s.sb.SegmentCount)
	s.ix.SegmentLive(s.sb.SegmentBlocks, want)
	for seg := uint32(1); seg < s.sb.SegmentCount; seg++ {
		switch u, stream := s.log.Usage(seg); {
		case want[seg] == 0 || u.State == disklog.SegmentSlot:
		case u.State == disklog.SegmentFree || stream == disklog.Meta:
			return fmt.Errorf("chunkstore: segment %d is free or metadata, and the index's records in it refer to %d blocks", seg, want[seg])
		// A chunk segment also counts its Raft blobs and the durable blocks of writes not mapped yet.
		case u.State == disklog.SegmentUsed && u.Live < want[seg]:
			return fmt.Errorf("chunkstore: segment %d counts %d live blocks, the index's records in it %d", seg, u.Live, want[seg])
		}
	}
	return nil
}

// roomForReserve refuses a disk of geometry g that its log, at a reserve sized by the formula,
// leaves too little room: outside the reserve no more segments than two replay windows, the
// ordinary lanes' open segments and clean_free, which the log may fill with nothing cleanable and
// stall, or room for data too small for a write_limit above 10% two points under it, as the disk
// would get no grants. It names the smallest disk the log scaled to it fits. A reserve set
// directly, as tests set it, is taken as it is.
func roomForReserve(cfg Config, g disklog.Geometry) error {
	if logFits(cfg, g) {
		return nil
	}
	room, need := logRoom(cfg, g)
	data, ok := disklog.Room(cfg.Log, g, movedEntryBytes)
	var why []string
	if room <= need {
		why = append(why, fmt.Sprintf("its log leaves %d segments of %d KiB outside the reserve, of which it may fill %d with nothing cleanable", room, g.SegmentBytes()>>10, need))
	}
	if !ok || data*100 < 13*g.DiskBlocks() {
		why = append(why, fmt.Sprintf("its log leaves data %d%% of the disk, under the 13%% a write_limit above 10%% needs", data*100/g.DiskBlocks()))
	}
	return fmt.Errorf("%w: %s; a disk of %d MiB or more fits its log scaled to it", ErrDiskTooSmall, strings.Join(why, ", and "), minDiskMiB(cfg))
}

// logFits reports whether cfg's log leaves a disk of geometry g the room roomForReserve asks for.
func logFits(cfg Config, g disklog.Geometry) bool {
	if cfg.Log.NoReserve || cfg.Log.Reserve != 0 {
		return true
	}
	room, need := logRoom(cfg, g)
	data, ok := disklog.Room(cfg.Log, g, movedEntryBytes)
	return ok && room > need && data*100 >= 13*g.DiskBlocks()
}

// logRoom is the segments outside the reserve cfg's log sizes on g, and the most of them it fills
// with nothing cleanable.
func logRoom(cfg Config, g disklog.Geometry) (room, need uint64) {
	usable := uint64(g.SegmentCount) - 1
	reserve := min(uint64(cfg.formulaReserve(g.SegmentBlocks)), usable)
	return usable - reserve, disklog.RoomSegments(cfg.Log.MaxReplayBytes, g.SegmentBlocks) + uint64(cfg.cleanFree())
}

// formulaReserve is the reserve c's log settings size for segments of segmentBlocks blocks.
func (c *Config) formulaReserve(segmentBlocks uint32) uint32 {
	workers, _ := disklog.MergeWorkers(c.Log.MergeWorkers)
	return disklog.ReserveSegments(c.Log.MaxReplayBytes, c.Log.CompactionStepBytes, workers, segmentBlocks)
}

// minDiskMiB is the smallest disk, in MiB, that cfg's log scaled to it fits.
func minDiskMiB(cfg Config) uint64 {
	lo, hi := uint64(1), uint64(1)<<20
	for lo < hi {
		mid := lo + (hi-lo)/2
		c := cfg
		c.Log = cfg.Log.ScaledTo(mid << 20)
		if g, err := disklog.GeometryFor(mid << 20); err == nil && logFits(c, g) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// CheckSlots verifies that the chunk slots the log holds in use are exactly those the index's maps refer to, those
// waiting for the replay floor to pass the gated write that emptied them, and those a gated op's durable slot write pins.
func (s *Store) CheckSlots() error {
	var referred []core.LBA
	for _, lba := range s.log.SlotsInUse(nil) {
		if s.pinned[lba] > 0 {
			referred = append(referred, lba)
		}
	}
	for _, lba := range s.freed {
		if s.replayRemaps(uint32(uint64(lba) / uint64(s.sb.SegmentBlocks))) {
			referred = append(referred, lba)
		}
	}
	var it lsm.Iter
	s.ix.Tree().Iter(&it)
	for ok := it.SeekGE(nil); ok; ok = it.Next() {
		if e, ok := decodeExtent(it.Key(), it.Value()); ok {
			if slot, ok := s.ix.slotOf(e); ok {
				referred = append(referred, slot)
			}
		}
	}
	slices.Sort(referred)
	referred = slices.Compact(referred)
	if inUse := s.log.SlotsInUse(nil); !slices.Equal(inUse, referred) {
		return fmt.Errorf("chunkstore: chunk slots in use at %v, the maps refer to %v", inUse, referred)
	}
	return nil
}

// freeUnmapped frees, once a restart's replay ends, each chunk slot in use that no map refers to and no held write names.
// It takes them from the log rather than from what replay freed: the log may have some of those free already, as the manifest
// recorded a later free, and may have others in use that replay, which starts past the write that emptied them, never empties again.
func (s *Store) freeUnmapped() {
	s.freed = s.ix.TakeFreed(s.freed)[:0]
	for _, lba := range s.log.SlotsInUse(nil) {
		if s.ix.Live(lba) == 0 && s.pinned[lba] == 0 {
			s.freed = append(s.freed, lba)
		}
	}
	s.freeSlots()
}

// provenSlotHeads fails the open on a slot segment whose block 1 failed its read, and whose block 0 failed too or shows no
// segment header (disklog's SlotHeads), unless a slot of it the replayed index maps, or a held slot write names,
// proves it still a slot segment where the log ends: one opened again for records once every slot
// was freed may hold acknowledged records under the bad block.
func (s *Store) provenSlotHeads() error {
	geo := s.rec.Superblock().Geometry
	for _, seg := range s.rec.SlotHeads() {
		live := slices.ContainsFunc(s.held, func(it item) bool { return it.entry.Kind == disklog.EntrySlot && it.entry.Segment == seg })
		for slot := range geo.SlotsPerSegment() {
			live = live || s.ix.Live(geo.SlotLBA(seg, slot)) != 0
		}
		if !live {
			return &disklog.UnreadError{Rule: disklog.RuleHeadBlocks, LBA: geo.LBA(seg, 1), Err: core.DiskIO}
		}
	}
	return nil
}
