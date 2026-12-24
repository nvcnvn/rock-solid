package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// The header of the last record in the cleaner lane's open segment, whose blocks are live, rots behind the replay
// floor, on a disk with no segment free outside the reserve. The restarted store writes on, in other segments,
// with no write failing for room, and the cleaner, which can't read what the segment holds, quarantines it: no
// live block is written over.
func TestARottedLaneEndOnAFullDiskLosesNoBlock(t *testing.T) {
	h := primedWith(t, cleanConfig())
	log, r := h.s.Log(), core.NewRand(11)
	hot := []core.ChunkID{chunk(3), chunk(4)}
	var lane uint32
	var rec core.LBA
	for range 40 {
		h.clean(log.FreeOutsideReserve() + 2)
		h.s.cfg.CleanFree = -1
		h.settle()
		var newest uint64
		for s := uint32(1); s < cleanGeo.SegmentCount; s++ {
			if u, stream := log.Usage(s); stream == disklog.Cold && u.Newest > newest {
				lane, newest = s, u.Newest
			}
		}
		for log.ReplayFloor() < newest {
			overwrite(h, r, hot, 64)
		}
		lo := cleanGeo.LBA(lane, 0)
		recs := h.s.Index().Records(nil, lo, lo+core.LBA(cleanGeo.SegmentBlocks))
		if len(recs) == 0 {
			continue
		}
		rec = recs[len(recs)-1].Header
		seg, err := disklog.DecodeSegmentHeader(h.disk.Read(lo, 1))
		if err != nil {
			t.Fatal(err)
		}
		offset := uint32(rec - lo)
		hd, err := disklog.DecodeHeader(h.disk.Read(rec, 1), disklog.Place{LogID: seg.LogID, Seq: seg.Seq, Offset: offset}, cleanGeo.SegmentBlocks-offset, nil)
		if err == nil && hd.Record.LSN == newest && offset+uint32(hd.Layout.Blocks()) < cleanGeo.SegmentBlocks {
			break
		}
		rec = 0
	}
	if rec == 0 {
		t.Fatal("no cleaner lane ended in a live record behind the floor")
	}
	for log.FreeOutsideReserve() > 0 {
		overwrite(h, r, hot, 64)
	}
	h.disk.Flush()
	disklogtest.RotHeader(h.disk, rec, 60, 1)
	h.recoverStore(disklog.ModeOpen)
	h.s.cfg.CleanFree = 4
	for range 600 {
		overwrite(h, r, hot, 64)
	}
	h.holds()
	h.s.cl.passes = append(h.s.cl.passes, &cleanPass{victims: []uint32{lane}})
	h.clean(-1)
	if u, _ := h.s.Log().Usage(lane); u.State != disklog.SegmentQuarantined || u.Live == 0 {
		t.Errorf("the cleaner left segment %d as %+v, want it quarantined with its live blocks", lane, u)
	}
	h.recoverStore(disklog.ModeOpen)
	h.holds()
}
