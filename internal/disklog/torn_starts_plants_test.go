package disklog_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// startCut starts the disk d describes as startTornDisk does: with no start cut, then with the first cut at each of its writes and
// flushes, what it wrote before landing whole, without its first block or without its second. It returns the first start that says something
// else than the disk holds.
func (d tornDisk) startCut(t *testing.T, plant func(*harness)) error {
	h, im, ok := d.build(t)
	if !ok {
		t.Fatalf("%v: its rounds did not go in flight together", d)
	}
	if plant != nil {
		plant(h)
	}
	var first *recovered
	h.load(im)
	if err := d.starts(h, "no start cut", &first); err != nil {
		return err
	}
	if first.err != nil {
		t.Fatalf("%v: refused: %v", d, first.err)
	}
	for stop := 1; ; stop++ {
		for _, landed := range []uint64{^uint64(0), ^uint64(1), ^uint64(2)} {
			h.load(im)
			if !h.cutStart(im, stop, landed) {
				return nil
			}
			if err := d.starts(h, fmt.Sprintf("start 1 cut at its write or flush %d, landing %b", stop, landed&0xff), &first); err != nil {
				return err
			}
		}
	}
}

// Each planted bug breaks what the torn disks' run judges a start by, on a disk made for it, and the disk passes without it.
func TestPlantedBugsBreakTheStartsOfATornDisk(t *testing.T) {
	behindLost := tornDisk{depth: 1, acked: "ddb", flight: "d", lanes: "hh", land: []int{6}, rot: "3", how: "data"}
	lastRotted := tornDisk{depth: 1, acked: "ddd", flight: "d", lanes: "hh", land: []int{0}, rot: "3", how: "data"}
	twoRotted := tornDisk{depth: 1, acked: "ddd", flight: "b", lanes: "hc", land: []int{6}, rot: "23", how: "second"}
	lastUnread := tornDisk{depth: 1, acked: "ddd", flight: "w", lanes: "hh", land: []int{6}, rot: "3", how: "unread"}
	for _, p := range []struct {
		name, want string
		disk       tornDisk
		plant      func(*harness)
	}{
		{"a round behind a lost record is taken for whole", "whose data never landed", behindLost, func(h *harness) { h.plant = disklog.TrustTorn }},
		{"a loss at the log's end takes no mark's word", "gone without a doubt", twoRotted, func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"the same, at a block that fails its reads", "refused later", lastUnread, func(h *harness) { h.plant = disklog.DeafToMarks }},
		{"a doubt is kept in memory alone", "gone without a doubt", lastRotted, func(h *harness) { h.cfg.Plants.DoubtInMemory = true }},
	} {
		if err := p.disk.startCut(t, nil); err != nil {
			t.Errorf("%s: with no bug: %v", p.name, err)
		}
		if err := p.disk.startCut(t, p.plant); err == nil || !strings.Contains(err.Error(), p.want) {
			t.Errorf("%s: %v; want %q", p.name, err, p.want)
		}
	}
}
