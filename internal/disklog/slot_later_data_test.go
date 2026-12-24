package disklog_test

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A whole chunk whose data reads, at some block, as a header a later release wrote on this disk never keeps the disk
// from opening: while it is live, and once it is deleted, a checkpoint passed its record and its segment's TRIM has not
// landed, so that nothing names the segment and recovery reads it in full for records.
func TestAChunkThatReadsAsALaterHeaderNeverRefusesItsDisk(t *testing.T) {
	for _, c := range []struct {
		name string
		// blocks are the chunk's blocks that hold a record header; segment has the first hold a segment header.
		blocks  []uint32
		segment byte
	}{
		{"segment version", nil, byte(disklog.FormatVersion) + 1},
		{"record kind", []uint32{1}, byte(disklog.FormatVersion)},
		{"record kind alone", []uint32{1}, 0},
		{"record kind deep in the chunk", []uint32{500}, 0},
	} {
		for _, freed := range []bool{false, true} {
			t.Run(map[bool]string{false: "live/", true: "freed/"}[freed]+c.name, func(t *testing.T) {
				cfg := testConfig(0)
				if freed {
					cfg.MaxReplayBytes = 4 * core.BlockSize
				}
				h := slotHarness(t, 4096, 8, cfg)
				h.submit(disklog.Hot, h.write(1, 1, 1))
				h.run()
				data := chunkData(2, 2)
				if c.segment != 0 {
					fake, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: testLogID, Seq: 99, Index: 2, Stream: disklog.Cold})
					if err != nil {
						t.Fatal(err)
					}
					fake[8] = c.segment
					disklog.FixSegmentCRC(fake)
					copy(data, fake)
				}
				for _, b := range c.blocks {
					rec := slices.Clone(h.read(h.geo.LBA(1, 1), 1))
					binary.LittleEndian.PutUint32(rec[12:], b)
					binary.LittleEndian.PutUint64(rec[24:], 99)
					rec[56] = 200
					disklog.FixRecordCRC(rec)
					copy(data[b*core.BlockSize:], rec)
				}
				h.submitWhole(2, 2, data)
				h.run()
				if freed {
					h.holdTrims = true
					for _, lba := range h.log.SlotsInUse(nil) {
						if err := h.log.FreeSlot(lba, &h.out); err != nil {
							t.Fatal(err)
						}
					}
					n := newNode(h, 0)
					for n.checkpoints == 0 && n.step() {
						h.run()
					}
					h.onEvent = nil
					h.submit(disklog.Cold, h.write(5, 1, 5))
					h.run()
				}
				h.crashLanding()
				if res := h.recover(disklog.ModeOpen); res.err != nil {
					t.Fatalf("a disk of this release was refused: %v", res.err)
				}
			})
		}
	}
}

// submitWhole submits chunk idx whole at version as the store does: to a slot if one takes it, else in records.
func (h *harness) submitWhole(idx uint32, version uint64, data []byte) {
	h.t.Helper()
	it := h.whole(idx, version, data)
	if h.log.SlotAvailable(h.pool, it.Buf) {
		h.submit(disklog.Hot, it)
		return
	}
	h.pool.Free(it.Buf)
	const n = 32
	for first := uint16(0); first < core.BlocksPerChunk; first += n {
		buf := h.alloc(n * core.BlockSize)
		copy(h.pool.Bytes(buf), data[int(first)*core.BlockSize:])
		h.submit(disklog.Hot, disklog.Item{Entry: disklog.WriteEntry(1, chunkOf(idx), version, first, n), Buf: buf})
	}
}
