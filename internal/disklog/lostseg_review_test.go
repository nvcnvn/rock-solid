package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A lost record that is its lane's last record, vouched for by records of another lane: the
// restart resumes the lane where the record's header was, the lane's next record overwrites the
// hole, and a restart before any checkpoint must still find a hole for the lost LSN.
func TestALaneResumingOverItsLostLastRecordKeepsTheHole(t *testing.T) {
	h := formatted(t, 1<<16*core.BlockSize, testConfig(0))
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	lost := h.eventsOf(disklog.Durable)[2]
	for i := 3; i < 6; i++ {
		h.put(disklog.Cold, h.chunkWrite(uint32(100+i), 0, 1, uint64(i+1)))
	}
	rotHeader(h, lost.LBA)
	h.crashLanding()
	res := h.reopen()
	if res.err != nil || res.lost != lost.LSN {
		t.Fatalf("first restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
	n := len(h.eventsOf(disklog.Durable))
	h.put(disklog.Hot, h.chunkWrite(50, 0, 1, 50))
	next := h.eventsOf(disklog.Durable)[n]
	t.Logf("lost record LSN %d at LBA %d; the lane's next record LSN %d at LBA %d", lost.LSN, lost.LBA, next.LSN, next.LBA)
	h.crashLanding()
	res = h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != lost.LSN {
		t.Fatalf("second restart, no checkpoint since the first: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
}

// A lost record alone in its segment, the last of its lane, vouched for by another lane: recovery
// finds no record in the segment and would free it, so the hold lists it used until a checkpoint
// since the restart, or the lane's next records reuse it and the next restart has no hole.
func TestALostRecordAloneInItsSegmentKeepsItsHole(t *testing.T) {
	h := rotLog(t)
	lost := h.eventsOf(disklog.Durable)[4]
	for i := 5; i < 8; i++ {
		h.put(disklog.Cold, h.chunkWrite(uint32(100+i), 0, 1, uint64(i+1)))
	}
	rotHeader(h, lost.LBA)
	h.crashLanding()
	if res := h.reopen(); res.err != nil || res.lost != lost.LSN {
		t.Fatalf("first restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
	for i := range 8 {
		h.put(disklog.Hot, h.chunkWrite(uint32(200+i), 0, 1, uint64(200+i)))
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.lost != lost.LSN {
		t.Fatalf("second restart, no checkpoint since the first: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
}

// The cleaner holds a lost record's segment whichever way the record is lost: a header that reads
// damaged (a hole where its decode failed), a header block whose read fails (a hole where the
// lane found no header), or a blob block whose read fails (the record itself counted missing).
func TestTheCleanerHoldsALostRecordsSegmentForEveryKindOfHole(t *testing.T) {
	for _, tc := range []struct {
		name   string
		effect sim.FaultEffect
		blob   bool
	}{
		{"damaged header", sim.DamageRead, false},
		{"unreadable header", sim.FailIO, false},
		{"unreadable blob block", sim.FailIO, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last := (*segLog).hot
			if tc.blob {
				last = func(l *segLog) disklog.Event {
					tk := l.h.submit(disklog.Hot, l.h.blob(disklog.BlobRaftEntries, 7, core.BlockSize, 9))
					l.h.run()
					return l.h.durableOf(tk)
				}
			}
			l, lost := lastOfASegmentWith(t, last)
			bad := lost.LBA
			if tc.blob {
				bad += core.LBA(lost.HeaderBlocks)
			}
			for range 4 {
				l.hot()
			}
			if tc.effect == sim.DamageRead {
				rotHeader(l.h, bad)
			} else {
				l.h.disk.StickyBad(bad, bad, tc.effect)
			}
			l.h.crashLanding()
			if res := l.h.reopen(); res.err != nil || res.lost != lost.LSN {
				t.Fatalf("restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
			}
			if u, _ := l.h.log.Usage(l.seg); u.Newest > l.h.log.ReplayFloor() || l.h.log.ReplayFloor() == 0 {
				t.Fatalf("segment %d (%+v) is past the replay floor %d: no test of the hold", l.seg, u, l.h.log.ReplayFloor())
			}
			if l.h.log.Cleanable(l.seg) {
				t.Fatalf("segment %d, holding the lost record, is cleanable before a checkpoint since the restart", l.seg)
			}
		})
	}
}
