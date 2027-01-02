package disklog

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// check decodes a round as recovery would, under Config.Check, and panics where it differs from what the round was built from.
func (l *Log) check(ctx *core.Context, t target, rec Record, r *round, items []queued) {
	slots, writers := 0, 0
	for i := range items {
		switch items[i].entry.Kind {
		case EntrySlot:
			slots++
		case EntryWriter:
			writers++
		}
	}
	if t.lane == laneSlot && (slots > 1 || writers > 1 || len(items) != slots+writers) || t.lane != laneSlot && slots > 0 {
		panic(fmt.Sprintf("disklog: decode check: LSN %d on lane %d holds %d entries, %d of them slot writes and %d writers; a slot write goes to the slot lane, with its writer at most", rec.LSN, t.lane, len(items), slots, writers))
	}
	img := l.checkImg[:0]
	for _, v := range r.vec {
		img = append(img, ctx.Pool.Bytes(v.Buf)[:v.Len]...)
	}
	l.checkImg = img
	if t.roll {
		h, err := DecodeSegmentHeader(img)
		if err != nil || h != l.segmentHeader(t) || !bytes.Equal(img[:sectorSize], img[core.BlockSize-sectorSize:core.BlockSize]) {
			panic(fmt.Sprintf("disklog: decode check: segment header decodes to %+v, %v; want %+v", h, err, l.segmentHeader(t)))
		}
		img = img[core.BlockSize:]
	}
	hb := int(binary.LittleEndian.Uint16(img[recHeaderBlocks:])) * core.BlockSize
	if hb == 0 || hb > len(img) || core.GetCRC32C(img[recCRC:]) != recordCRC(img[:hb]) || sectorSum(img[:hb]) != [sectorSize]byte{} {
		panic(fmt.Sprintf("disklog: decode check: LSN %d header fails its checksum or its parity as written", rec.LSN))
	}
	d, err := DecodeRecord(img, rec.Place, l.sb.SegmentBlocks-t.offset, l.checkEnt[:0])
	l.checkEnt = d.Entries[:0]
	if err != nil {
		panic(fmt.Sprintf("disklog: decode check: LSN %d does not decode: %v", rec.LSN, err))
	}
	if d.Record != rec || len(d.Entries) != len(items) || uint64(len(img)) != d.Layout.Blocks()*core.BlockSize {
		panic(fmt.Sprintf("disklog: decode check: LSN %d decodes as %+v with %d entries in %d blocks; want %+v with %d in %d bytes", rec.LSN, d.Record, len(d.Entries), d.Layout.Blocks(), rec, len(items), len(img)))
	}
	for i := range items {
		it := &items[i]
		if d.Entries[i] != it.entry {
			panic(fmt.Sprintf("disklog: decode check: LSN %d entry %d decodes as %+v; want %+v", rec.LSN, i, d.Entries[i], it.entry))
		}
		if off := PayloadOffset(d.Entries, i); r.payloads[i] != off {
			panic(fmt.Sprintf("disklog: decode check: LSN %d entry %d reported at offset %d; it decodes at %d", rec.LSN, i, r.payloads[i], off))
		}
		if it.entry.Kind == EntrySlot {
			crcs := it.crcs
			if it.buf != core.NoBuf {
				crcs = appendBlockCRCs(nil, ctx.Pool.Bytes(it.buf)[:core.ChunkSize])
			}
			for b := range uint16(core.BlocksPerChunk) {
				if crcs[b] != d.SlotCRC(i, b) {
					panic(fmt.Sprintf("disklog: decode check: LSN %d entry %d slot block %d checksum differs", rec.LSN, i, b))
				}
			}
			continue
		}
		if !bytes.Equal(d.Payload(i), it.payload(ctx.Pool)) {
			panic(fmt.Sprintf("disklog: decode check: LSN %d entry %d payload differs", rec.LSN, i))
		}
	}
}
