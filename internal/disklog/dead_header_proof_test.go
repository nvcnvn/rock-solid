package disklog_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Three acknowledged records, each damaged, the header of the third unread by the first start alone, and behind them rounds in flight as the power went, whose
// headers landed and whose data did not. The power goes again in each of the next two starts, at any write or flush, any one of the blocks not yet
// flushed landing. No start after that replays a round whose data never landed: what the cut starts left names later records lost, which proves nothing of it.
func TestADeadHeaderProvesNoRoundWhoseDataNeverLanded(t *testing.T) {
	d := &tornDisk{depth: 4, acked: "wbd", together: true, flight: "dsb", lanes: "hh", land: []int{6, 6, 1}, rot: [3]rotKind{rotLater, rotData, rotUnread}}
	h, im, ok := d.build(t)
	if !ok {
		t.Fatal("the rounds did not go in flight together")
	}
	h.poolMem = make([]byte, 12<<20)
	cuts := 0
	for _, one := range h.cutOnce(im, nil) {
		for _, two := range h.cutOnce(one.im, nil) {
			cuts++
			h.load(two.im)
			res := h.recover(disklog.ModeOpen)
			for i := range d.flight {
				if d.land[i]&1 == 0 && res.holds(uint32(len(d.acked)+i)) {
					t.Fatalf("start 1 cut at %s, start 2 at %s: %v; round %d in flight is replayed, whose data never landed", one.how, two.how, res, i+1)
				}
			}
		}
	}
	if cuts < 10 {
		t.Fatalf("%d ways to cut two starts, want more", cuts)
	}
}

// Three acknowledged records, the LSN in the header of the second and the data of the third rotted, and behind them three rounds in flight as the power went, whose
// headers landed and whose data did not. For one start the headers of the first record and of the second round in flight fail their reads, and the power goes
// at any of its writes or flushes, any one of the blocks not yet flushed landing. The next start may take the first two rounds in flight for lost, by a dead
// header at a place that held another record, but replays none of the three.
func TestARoundBehindLostOnesIsReplayedOnlyIfItsDataLanded(t *testing.T) {
	d := &tornDisk{depth: 4, acked: "ddd", together: true, flight: "bdd", lanes: "hh", land: []int{6, 6, 6}, rot: [3]rotKind{1: rotLSN, 2: rotData}}
	h, im, ok := d.build(t)
	if !ok {
		t.Fatal("the rounds did not go in flight together")
	}
	h.poolMem = make([]byte, 12<<20)
	at := headersByLSN(im)
	if len(at) != 6 {
		t.Fatalf("record headers at %v, want 6", at)
	}
	passed := 0
	for _, one := range h.cutOnce(im, func() { h.failReads(at[1], at[5]) }) {
		h.load(one.im)
		h.failWhen = nil
		res := h.recover(disklog.ModeOpen)
		if slices.Contains(lostLSNs(res), 5) {
			passed++
		}
		for i := range d.flight {
			if res.holds(uint32(len(d.acked) + i)) {
				t.Errorf("start 1 cut at %s: %v; round %d in flight is replayed, whose data never landed", one.how, res, i+1)
			}
		}
	}
	if passed == 0 {
		t.Error("no cut start had the next take the rounds before the last for lost")
	}
}

// Three acknowledged records and four rounds in flight as the power went, in two lanes by turns; of the first in flight the data did not land. The first start
// reads no header of the newest acknowledged record nor of the rounds in flight but the second, and the next none of the first and third. The power goes in both, at any
// write or flush, any one of the blocks not yet flushed landing. A header they wrote over the last round's place may name the third lost, which the start after
// them finds whole. That proves nothing of the first: it is not replayed.
func TestAStrayDeadHeaderProvesNoRoundBeforeItsLSN(t *testing.T) {
	d := &tornDisk{depth: 4, acked: "ddd", together: true, flight: "dddd", lanes: "x", land: []int{6, 7, 7, 7}}
	h, im, ok := d.build(t)
	if !ok {
		t.Fatal("the rounds did not go in flight together")
	}
	h.poolMem = make([]byte, 12<<20)
	at := headersByLSN(im)
	if len(at) != 7 {
		t.Fatalf("record headers at %v, want 7", at)
	}
	cuts := 0
	for _, one := range h.cutOnce(im, func() { h.failReads(at[3], at[4], at[6], at[7]) }) {
		for _, two := range h.cutOnce(one.im, func() { h.failReads(at[4], at[6]) }) {
			cuts++
			h.load(two.im)
			h.failWhen = nil
			if res := h.recover(disklog.ModeOpen); res.holds(uint32(len(d.acked))) {
				t.Fatalf("start 1 cut at %s, start 2 at %s: %v; the first round in flight is replayed, whose data never landed", one.how, two.how, res)
			}
		}
	}
	if cuts < 10 {
		t.Fatalf("%d ways to cut two starts, want more", cuts)
	}
}

// headersByLSN is the block of each record header of im, by the LSN its first sector holds.
func headersByLSN(im diskImage) map[uint64]core.LBA {
	at := map[uint64]core.LBA{}
	for i, l := range im.at {
		if b := im.blocks[i]; string(b[:4]) == "RSRC" {
			at[binary.LittleEndian.Uint64(b[32:])] = l
		}
	}
	return at
}

type cutImage struct {
	how string
	im  diskImage
}

// cutOnce is each different disk a start of im, hurt first unless that is nil, leaves when the power goes at one of its writes or flushes and one of the
// blocks not yet flushed lands.
func (h *harness) cutOnce(im diskImage, hurt func()) (cuts []cutImage) {
	seen := map[string]bool{}
	for stop := 1; ; stop++ {
		for land := 0; ; land++ {
			h.load(im)
			if hurt != nil {
				hurt()
			}
			writes, n := 0, 0
			if _, cut := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if n += recoveryWrite(a); n < stop {
					return false
				}
				h.disk.Crash(func(i int, _ core.LBA) bool { writes = max(writes, i+1); return i == land })
				return true
			}); !cut {
				return cuts
			}
			got := h.image(nil)
			if key := fmt.Sprint(got.at) + string(slices.Concat(got.blocks...)); !seen[key] {
				seen[key] = true
				cuts = append(cuts, cutImage{fmt.Sprintf("%d landing %d", stop, land), got})
			}
			if land+1 >= writes {
				break
			}
		}
	}
}
