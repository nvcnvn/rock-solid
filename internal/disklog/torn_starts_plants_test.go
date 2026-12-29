package disklog_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// startCut starts the disk d describes as startTornDisk does: with no start cut, then with the first cut at each of its writes and
// flushes, what it wrote before landing whole, without its first block or without its second. It returns the first start that
// breaks what judge holds it to. A disk that its first start may refuse, over an unreadable block, is not started again.
func (d *tornDisk) startCut(t *testing.T, plant func(*harness)) error {
	h, im, ok := d.build(t)
	if !ok {
		t.Fatalf("%v: its rounds did not go in flight together", d)
	}
	if plant != nil {
		plant(h)
	}
	h.load(im)
	first, err := d.starts(h, "no start cut", false)
	if err != nil {
		return err
	}
	if first.err != nil {
		return nil
	}
	for stop := 1; ; stop++ {
		for _, landed := range []uint64{^uint64(0), ^uint64(1), ^uint64(2)} {
			h.load(im)
			if !h.cutStart(im, stop, landed) {
				return nil
			}
			if _, err := d.starts(h, fmt.Sprintf("start 1 cut at its write or flush %d, landing %b", stop, landed&0xff), true); err != nil {
				return err
			}
		}
	}
}

// Each rule of a start, taken out, breaks what the torn disks' run judges a start by, on a disk made for it, and the disk passes with the rule.
func TestPlantedBugsBreakTheStartsOfATornDisk(t *testing.T) {
	behindLost := tornDisk{depth: 1, acked: "ddb", flight: "d", lanes: "hh", land: []int{6}, rot: [3]rotKind{2: rotData}}
	lastRotted := tornDisk{depth: 1, acked: "ddd", flight: "d", lanes: "hh", land: []int{0}, rot: [3]rotKind{2: rotData}}
	twoRotted := tornDisk{depth: 1, acked: "dww", flight: "b", lanes: "hc", land: []int{6}, rot: [3]rotKind{1: rotTwo, 2: rotTwo}}
	lastUnread := tornDisk{depth: 1, acked: "ddd", flight: "w", lanes: "hh", land: []int{6}, rot: [3]rotKind{2: rotUnread}}
	raftRotted := tornDisk{depth: 2, acked: "dbd", together: true, lanes: "hh", rot: [3]rotKind{1: rotData}}
	twoMissing := tornDisk{depth: 2, acked: "dbd", together: true, lanes: "hh", rot: [3]rotKind{0: rotUnread, 1: rotData}}
	unreadBehindRaft := tornDisk{depth: 1, acked: "bdd", lanes: "hh", rot: [3]rotKind{0: rotData, 2: rotUnread}}
	provedPastEnd := tornDisk{depth: 1, acked: "ddd", flight: "b", lanes: "hh", land: []int{6}, rot: [3]rotKind{2: rotData}}
	for _, p := range []struct {
		name, want string
		disk       tornDisk
		plant      func(*harness)
	}{
		{"a round behind a lost record is taken for whole", "whose data never landed", behindLost, func(h *harness) { h.plant = disklog.TrustTorn }},
		{"a loss at the log's end takes no mark's word", "gone without a word", twoRotted, func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"the same, at a block that fails its reads", "refused later", lastUnread, func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"a doubt is kept in memory alone", "gone without a word", lastRotted, func(h *harness) { h.cfg.Plants.DoubtInMemory = true }},
		{"headers are erased before the marks are flushed", "gone without a word", raftRotted, func(h *harness) { h.plant = disklog.ErasesAtOnce }},
		{"one LSN's word has all missing behind it lost", "a disk that could open is refused", twoMissing, func(h *harness) { h.plant = disklog.OneWordForAll }},
		{"an unreadable block behind a lost Raft round is passed", "gone without a word", unreadBehindRaft, func(h *harness) { h.plant = disklog.PassUnread }},
		{"the header that alone proves a kept record is erased", "a start said", provedPastEnd, func(h *harness) {
			h.plant, h.cfg = disklog.ForgetKept, older(h.cfg) // A start's first record would prove it too.
		}},
	} {
		disk := p.disk
		if err := disk.startCut(t, nil); err != nil {
			t.Errorf("%s: with no bug: %v", p.name, err)
		}
		if err := disk.startCut(t, p.plant); err == nil || !strings.Contains(err.Error(), p.want) {
			t.Errorf("%s: %v; want %q", p.name, err, p.want)
		}
	}
}
