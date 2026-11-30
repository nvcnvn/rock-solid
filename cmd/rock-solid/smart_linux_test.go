package main

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A log page decodes at the specification's offsets, and media errors and bytes written grow over
// the samples of the last day: growth older than a day drops out, and bytes per day scale from an
// hour on.
func TestSMARTGrowthOverADay(t *testing.T) {
	var page [512]byte
	page[0], page[5] = 0x04, 7
	binary.LittleEndian.PutUint64(page[48:], 3)
	binary.LittleEndian.PutUint64(page[160:], 9)
	if l := parseSMART(page[:]); l != (smartLog{warning: 4, wear: 7, written: 1_536_000, media: 9}) {
		t.Fatalf("decoded %+v", l)
	}
	cur := smartLog{written: 1000, media: 2}
	s := smartHistory{read: func(string) (smartLog, error) { return cur, nil }}
	t0 := time.Unix(0, 0)
	check := func(at time.Duration, written, media uint64, wantDay, wantMedia uint64) {
		t.Helper()
		cur.written, cur.media = written, media
		var h ops.DiskHealth
		s.fill("/dev/nvme0n1", t0.Add(at), &h)
		if h.WrittenDayBytes != wantDay || h.MediaErrorsDay != wantMedia || h.MediaErrors != media || h.WrittenBytes != written {
			t.Fatalf("at %v: %+v", at, h)
		}
	}
	check(0, 1000, 2, 0, 0)
	check(30*time.Minute, 1500, 2, 0, 0)
	check(2*time.Hour, 2000, 3, 12000, 1)
	check(26*time.Hour, 26000, 3, 24000, 0)
}
