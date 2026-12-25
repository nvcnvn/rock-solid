package disklog_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// cutTornDisk is startTornDisk with up to three starts in a row cut, each at any of its writes and flushes, and any sectors of what it wrote
// landing. A start that ended without writing a round is followed by others that a cut ends too. It leaves out disks with two headers that do
// not read, which TestReviewAWriteOverTwoPlacesCutShortDropsNoAcknowledgedWrite shows to lose a write.
func cutTornDisk(t *testing.T, seed uint64, plant func(*harness), cuts *int) error {
	r := core.NewRand(seed)
	d := drawTornDisk(r)
	unread := 0
	for _, how := range d.rot {
		if how == rotUnread {
			unread++
		}
	}
	if unread > 1 {
		return nil
	}
	h, im, ok := d.build(t)
	if !ok {
		return nil
	}
	if plant != nil {
		plant(h)
	}
	h.poolMem = make([]byte, 12<<20)
	h.load(im)
	uncut := h.recover(disklog.ModeOpen)
	if uncut.err != nil {
		return d.judge(uncut, nil, false)
	}
	for try := range 6 {
		h.load(im)
		how, torn := "", 0
		var first *recovered
		for start := range 7 {
			if start < 6 && torn < 3 && r.Chance(2, 3) {
				stop, n := int(r.Range(1, 12)), 0
				_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
					if n += recoveryWrite(a); n < stop {
						return false
					}
					h.disk.CrashSectors(func(int, core.LBA, int) bool { return r.Chance(1, 2) })
					return true
				})
				if crashed {
					torn, how = torn+1, how+fmt.Sprintf("\nstart %d cut at its write or flush %d", start+1, stop)
					*cuts++
					for _, l := range im.bad {
						if first == nil && slices.Equal(h.disk.Durable(l), im.blocks[slices.Index(im.at, l)]) {
							h.disk.StickyBad(l, l, sim.FailIO)
						}
					}
					continue
				}
				h.crashLanding()
			}
			res := h.recover(disklog.ModeOpen)
			how += fmt.Sprintf("\nstart %d: %v", start+1, res)
			if err := d.judge(res, first, first != nil); err != nil {
				return fmt.Errorf("try %d, %v: %w%s", try, d, err, how)
			}
			if res.err != nil {
				break
			}
			if first == nil {
				first = res
			}
			h.crashLanding()
		}
	}
	return nil
}

// A disk that lost power with rounds in flight, and up to three of whose acknowledged records then rotted, says the same at every start,
// also after three starts in a row that a power cut ended, with any sectors of their writes landing.
func TestReviewStartsCutThreeTimesOverTornAndRottedRecordsSayTheSame(t *testing.T) {
	t.Parallel()
	cuts := 0
	seeds.Run(t, 1, 200, func(seed uint64) {
		if err := cutTornDisk(t, seed, nil, &cuts); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	t.Logf("%d starts cut", cuts)
}

// Every way to damage each of the last three acknowledged records, behind each of a few power cuts, with the first start cut at each of its
// writes and flushes, none or all of what it wrote since the last flush landing, and the second start cut at its first. REVIEW_SHARD=i/k runs
// the i-th of k parts, each case once, and without it one case in 97 runs.
func TestReviewEveryTripleOfDamagedRecordsSaysTheSameAtEveryStart(t *testing.T) {
	t.Parallel()
	kinds := []rotKind{rotNone, rotFirst, rotUnread, rotData, rotTwo, rotLSN}
	type flight struct {
		kinds string
		land  []int
	}
	flights := []flight{{"", nil}, {"d", []int{6}}, {"dd", []int{0, 6}}, {"dd", []int{5, 7}}, {"db", []int{0, 6}}, {"dw", []int{1, 4}}}
	n, starts, refused := 0, 0, 0
	shards, shard := 1, 0
	if s := os.Getenv("REVIEW_SHARD"); s != "" {
		if _, err := fmt.Sscanf(s, "%d/%d", &shard, &shards); err != nil {
			t.Fatal(err)
		}
	}
	mem := make([]byte, 12<<20)
	for _, depth := range []int{2, 4} {
		for _, acked := range []string{"www", "wbw", "bww", "wwb"} {
			for _, lanes := range []string{"hh", "x"} {
				for _, f := range flights {
					for i := range len(kinds) * len(kinds) * len(kinds) {
						n++
						if n%shards != shard || shards == 1 && n%97 != 0 {
							continue
						}
						d := tornDisk{depth: depth, acked: acked, together: true, flight: f.kinds, lanes: lanes, land: f.land,
							rot: [3]rotKind{kinds[i/36], kinds[i/6%6], kinds[i%6]}}
						if b := strings.IndexByte(acked, 'b'); b >= 0 && (d.rot[b] == rotTwo || d.rot[b] == rotLSN) {
							continue
						}
						h, im, ok := d.build(t)
						if !ok {
							continue
						}
						h.poolMem = mem
						for cut := 0; ; cut++ {
							writes := 0
							for _, land := range []bool{false, true} {
								h.load(im)
								how := fmt.Sprintf("cut before write or flush %d, landing %v", cut, land)
								if cut > 0 {
									for again := range 2 {
										seen := 0
										h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
											seen += recoveryWrite(a)
											if seen < cut && again == 0 || seen == 0 {
												return false
											}
											h.disk.Crash(func(int, core.LBA) bool { return land })
											return true
										})
										if again == 0 {
											writes = seen
										}
										for _, l := range im.bad {
											if again == 0 && slices.Equal(h.disk.Durable(l), im.blocks[slices.Index(im.at, l)]) {
												h.disk.StickyBad(l, l, sim.FailIO)
											}
										}
										if seen < cut {
											break
										}
									}
								}
								var first *recovered
								for start := range 3 {
									res := h.recover(disklog.ModeOpen)
									starts++
									how += fmt.Sprintf("\nstart %d: %v", start+1, res)
									if b := strings.IndexByte(acked, 'b'); b >= 0 && d.rot[b] == rotData && first == nil && errors.Is(res.err, disklog.ErrCorrupt) {
										// TestReviewALostRaftRoundLeavesTheOtherLanesHoleToTheRecordItHid
										refused++
										break
									}
									if err := d.judge(res, first, false); err != nil {
										t.Fatalf("case %d, %v: %v\n%s", n, d, err, how)
									}
									if res.err != nil {
										break
									}
									first = res
									h.crashLanding()
								}
								if first == nil {
									writes = -1
									break
								}
							}
							if writes < cut || writes < 0 {
								break
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d starts, %d of disks refused as corrupt behind a rotted Raft round", starts, refused)
}
