package chunkstore

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// referSlot counts n more of the extent's blocks referred to against its chunk slot, if it lies in one.
func (x *Index) referSlot(e Extent, n int) {
	if slot, ok := x.slotOf(e); ok {
		if x.countSlot(slot, e.Header, n) == 0 {
			x.freed, x.freedBy = append(x.freed, slot), append(x.freedBy, e.Header)
		}
		seg := uint64(e.Header) / uint64(x.segmentBlocks)
		x.slotHeld[seg] = uint32(int(x.slotHeld[seg]) + n)
	}
}

// countSlot changes a chunk slot's count as count does a record's, keeping beside it the header
// of the record that wrote the slot, so that an open can count each segment's slot-held blocks.
func (x *Index) countSlot(slot, header core.LBA, delta int) int {
	if v, _ := x.tree.Get(x.recordKey(slot)); len(v) == 12 && delta < 0 {
		header = core.LBA(binary.LittleEndian.Uint64(v[4:]))
	}
	return x.store(slot, delta, header)
}

// SlotHeld is how many of the blocks the maps refer to in chunk slots have their record's header
// in segment: the usage table counts them live there, and no copy frees it while they are.
func (x *Index) SlotHeld(segment uint32) uint32 {
	if int(segment) < len(x.slotHeld) {
		return x.slotHeld[segment]
	}
	return 0
}

// SegmentSlotHeld adds to held[s] the blocks the maps refer to in chunk slots whose records'
// headers lie in segment s, from the slots' stored counts.
func (x *Index) SegmentSlotHeld(held []uint32) {
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.recordKey(0)); ok; ok = x.it.Next() {
		k, v := x.it.Key(), x.it.Value()
		if len(k) != recordSize || core.PoolID(binary.BigEndian.Uint32(k)) != RecordPool {
			break
		}
		if len(v) == 12 {
			if s := binary.LittleEndian.Uint64(v[4:]) / uint64(x.segmentBlocks); s < uint64(len(held)) {
				held[s] += binary.LittleEndian.Uint32(v)
			}
		}
	}
}

// RecountSlotHeld takes each segment's slot-held blocks from the slots' stored counts, as after a
// recovery, whose replay counted only the records it applied.
func (x *Index) RecountSlotHeld() {
	clear(x.slotHeld)
	x.SegmentSlotHeld(x.slotHeld)
}

// slotOf is the first LBA of the chunk slot holding the extent's blocks, if they lie in one:
// outside the segment of the record that wrote them, since a record's data follows its header.
func (x *Index) slotOf(e Extent) (core.LBA, bool) {
	if x.segmentBlocks < core.BlocksPerChunk || e.LBA == 0 {
		return 0, false
	}
	seg := core.LBA(x.segmentBlocks)
	return e.LBA - core.LBA(e.First), e.LBA/seg != e.Header/seg
}

// slotLBA is the first LBA of the chunk slot slot write e writes.
func (x *Index) slotLBA(e *disklog.Entry) core.LBA {
	return core.LBA(e.Segment)*core.LBA(x.segmentBlocks) + core.LBA(e.Slot)*core.BlocksPerChunk
}

// TakeFreed appends the chunk slots no map refers to any more and forgets them; a slot freed and
// referred to again since reads as live and is left out.
func (x *Index) TakeFreed(dst []core.LBA) []core.LBA {
	for _, slot := range x.freed {
		if x.Live(slot) == 0 && !slices.Contains(dst, slot) {
			dst = append(dst, slot)
		}
	}
	x.freed, x.freedBy = x.freed[:0], x.freedBy[:0]
	return dst
}
