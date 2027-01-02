package disklog

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func FuzzDecodeSuperblock(f *testing.F) {
	golden := readGolden(f)
	f.Add(goldenImages(f)["superblock"])
	f.Add(golden["superblock"])
	f.Add(make([]byte, core.BlockSize))
	f.Fuzz(func(t *testing.T, b []byte) {
		sb, err := DecodeSuperblock(b)
		if err != nil {
			return
		}
		again, err := AppendSuperblock(nil, sb)
		if err != nil || !bytes.Equal(again, b[:core.BlockSize]) {
			t.Fatalf("re-encoding %+v differs: %v", sb, err)
		}
	})
}

func FuzzDecodeSegmentHeader(f *testing.F) {
	golden := readGolden(f)
	f.Add(goldenImages(f)["segment_header"])
	f.Add(goldenImages(f)["segment_header_merge"])
	f.Add(golden["segment_header"])
	f.Add(make([]byte, core.BlockSize))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := DecodeSegmentHeader(b)
		if err != nil {
			return
		}
		again, err := AppendSegmentHeader(nil, h)
		if err != nil || !bytes.Equal(again[:sectorSize], b[:sectorSize]) && !bytes.Equal(again[:sectorSize], b[core.BlockSize-sectorSize:core.BlockSize]) {
			t.Fatalf("re-encoding %+v differs: %v", h, err)
		}
	})
}

func FuzzDecodeRecord(f *testing.F) {
	golden := readGolden(f)
	rec := goldenRecord(f)
	f.Add(rec.image)
	f.Add(rec.image[:core.BlockSize])
	f.Add(golden["record_header"])
	f.Add(randomRecord(f, core.NewRand(6), rec.rec, 3).image)
	f.Add(goldenSlotRecord(f).image)
	f.Add(goldenPeeringRecord(f).image)
	f.Add(goldenStoodRecord(f).image)
	f.Add(recoveryRecord(f).image)
	f.Add(droppedRecord(f).image)
	f.Add(encodeRecord(f, Record{Place: testPlace, LSN: 12, Durable: 11}, []Entry{ImageEntry(1, testChunk, 0x200000003, 4), DecisionEntry(1, 5, 8, 4)}, [][]byte{nil, nil}).image)
	f.Add(encodeRecord(f, Record{Place: testPlace, LSN: 12, Durable: 11}, []Entry{{Kind: EntryDecision, Pool: 1, Owner: 5, Length: 8, Interval: 4, Last: true}}, [][]byte{nil}).image)
	f.Add(encodeRecord(f, Record{Place: testPlace, LSN: 13, Durable: 12}, []Entry{WriterEntry(1, testChunk, 0x200000003, 8, 7, 3, 41, 40), WriteEntry(1, testChunk, 0x200000003, 0, 1)}, [][]byte{nil, make([]byte, core.BlockSize)}).image)
	f.Fuzz(func(t *testing.T, img []byte) {
		d, err := DecodeRecord(img, testPlace, math.MaxUint32, nil)
		if err != nil {
			return
		}
		again, err := AppendHeader(nil, d.Record, d.Entries, d.CRCs(nil))
		again = append(again, d.Data...)
		// The header's checksum does not cover its parity, whose damage a sound header reads past.
		end := int(d.Layout.HeaderBlocks) * core.BlockSize
		copy(img[end-sectorSize:end], again[end-sectorSize:end])
		if err != nil || !bytes.Equal(again, img[:len(again)]) {
			t.Fatalf("re-encoding %+v differs: %v", d.Record, err)
		}
		if uint64(len(again)) != d.Layout.Blocks()*core.BlockSize {
			t.Fatalf("re-encoded %d bytes for %+v", len(again), d.Layout)
		}
	})
}

// BlockCRC and BlocksCRCs never panic, and on every header DecodeHeader accepts they find each
// data block's stored checksum and those of each entry's blocks, and none of a block no entry names.
func FuzzBlockCRC(f *testing.F) {
	rec := goldenRecord(f)
	f.Add(rec.image, uint32(0), uint32(3), uint16(2), uint16(0))
	f.Add(rec.image[:core.BlockSize], uint32(1), uint32(3), uint16(2), uint16(5))
	f.Add(randomRecord(f, core.NewRand(6), rec.rec, 3).image, uint32(2), uint32(0), uint16(0), uint16(0))
	f.Add(goldenSlotRecord(f).image, uint32(0), uint32(3), uint16(2), uint16(1023))
	f.Fuzz(func(t *testing.T, img []byte, i, segment uint32, slot, b uint16) {
		crc, _, err := BlockCRC(img, testPlace.LogID, testPlace.Offset, i)
		_, _, _ = BlocksCRCs(img, testPlace.LogID, testPlace.Offset, &Entry{Kind: EntrySlot, Segment: segment, Slot: slot, First: b, Count: 1}, i)
		h, herr := DecodeHeader(img, testPlace, math.MaxUint32, nil)
		if herr != nil {
			return
		}
		switch {
		case i < h.Layout.DataBlocks && (err != nil || crc != h.DataCRC(int(i))):
			t.Fatalf("block %d: checksum %x, %v; the header holds %x", i, crc, err, h.DataCRC(int(i)))
		case i >= h.Layout.DataBlocks && err == nil:
			t.Fatalf("block %d of %d: checksum %x", i, h.Layout.DataBlocks, crc)
		}
		for k, e := range h.Entries {
			slots := 0
			for _, o := range h.Entries {
				if e.Kind == EntrySlot && o.Kind == EntrySlot && o.Segment == e.Segment && o.Slot == e.Slot {
					slots++
				}
			}
			if !e.HasBlocks() && e.Kind != EntrySlot || slots > 1 {
				continue
			}
			lo, data := b%e.Count, int(PayloadOffset(h.Entries, k)/core.BlockSize)
			want := e
			want.First, want.Count = e.First+lo, e.Count-lo
			at := h.Layout.HeaderBlocks + uint32(data) + uint32(lo)
			crcs, _, err := BlocksCRCs(img, testPlace.LogID, testPlace.Offset, &want, at)
			if err != nil || len(crcs) != int(want.Count)*core.CRC32CSize {
				t.Fatalf("the blocks of entry %+v from %d: %d bytes, %v", e, lo, len(crcs), err)
			}
			for n := range want.Count {
				held := uint32(0)
				if e.Kind == EntrySlot {
					held = h.SlotCRC(k, lo+n)
				} else {
					held = h.DataCRC(data + int(lo+n))
				}
				if got := core.GetCRC32C(crcs[int(n)*core.CRC32CSize:]); got != held {
					t.Fatalf("block %d of entry %+v: checksum %x; the header holds %x", lo+n, e, got, held)
				}
			}
			for _, other := range []func(*Entry){
				func(w *Entry) { w.Version++ }, func(w *Entry) { w.Pool++ }, func(w *Entry) { w.Chunk.Index++ }, func(w *Entry) { w.Count++ }, func(w *Entry) { w.First-- },
			} {
				w := want
				if other(&w); w.First == want.First-1 && lo > 0 && e.Kind == EntrySlot {
					continue
				}
				if _, _, err := BlocksCRCs(img, testPlace.LogID, testPlace.Offset, &w, at); !errors.Is(err, ErrOtherBlocks) {
					t.Fatalf("%+v at %d, which entry %+v does not hold: %v", w, at, e, err)
				}
			}
		}
	})
}
