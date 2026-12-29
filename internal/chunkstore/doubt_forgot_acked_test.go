package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// split cuts each two of the first n disks apart that no group holds both of, and heals the rest.
func (c unfoundRig) split(n uint32, groups ...[]uint32) {
	for a := uint32(1); a <= n; a++ {
		for b := a + 1; b <= n; b++ {
			c.s.Heal(a-1, b-1)
			if !slices.ContainsFunc(groups, func(g []uint32) bool { return slices.Contains(g, a) && slices.Contains(g, b) }) {
				c.s.Partition(a-1, b-1, false)
			}
		}
	}
}

// V reaches no disk but holders of interval 2, not disk 2, which was up in it. Interval 3 keeps V, activates once a table records it, and answers its client OK. Then
// a disk forgets that decision, its newest record, without a word (#587), and restarts. In interval 4 it names an older one, disk 2 is back without V, and another disk names decision 3.
// V stays, as the table says that interval 3 may have served it. Served before a table records it active, the write that the client heard OK for is gone for good (#590).
func TestAnAcknowledgedWriteStaysThoughADiskForgotItsNewestDecision(t *testing.T) {
	t.Parallel()
	maint3 := Member{Disk: 3, Mark: MarkMaint}
	for _, tc := range []struct {
		name           string
		holders        []uint32
		in2, in3, in4  []Member
		apart3, apart4 [][]uint32 // the disks that reach each other in intervals 3 and 4
		forgets        uint32
		heard          []uint32 // whose answers interval 4 has as disks 2 and up reach each other
		apart          [][]uint32
	}{
		{name: "two answers hold it", holders: []uint32{1, 3}, forgets: 1, heard: []uint32{1, 3},
			in2: []Member{upAs(1), upAs(2), upAs(3), downAs(4)}, in3: []Member{upAs(1), downAs(2), upAs(3), downAs(4)}, in4: []Member{downAs(1), upAs(2), downAs(3), upAs(4)},
			apart3: [][]uint32{{1, 3}, {2, 4}}, apart4: [][]uint32{{1, 2, 3}}, apart: [][]uint32{{1, 2, 3, 4}}},
		{name: "two disks that are down hold it", holders: []uint32{1, 3}, forgets: 4, heard: []uint32{4, 5},
			in2: []Member{upAs(1), upAs(2), upAs(3), downAs(4), downAs(5)}, in3: []Member{upAs(1), downAs(2), upAs(3), upAs(4), upAs(5)}, in4: []Member{downAs(1), upAs(2), downAs(3), upAs(4), upAs(5)},
			apart3: [][]uint32{{1, 3, 4, 5}}, apart4: [][]uint32{{1, 3}, {2, 4, 5}}, apart: [][]uint32{{1, 3}, {2, 4, 5}}},
		{name: "one disk holds it, answered beside one in maintenance", holders: []uint32{1}, forgets: 4, heard: []uint32{4, 5},
			in2: []Member{upAs(1), upAs(2), upAs(3), downAs(4), downAs(5)}, in3: []Member{upAs(1), downAs(2), maint3, upAs(4), upAs(5)}, in4: []Member{downAs(1), upAs(2), upAs(3), upAs(4), upAs(5)},
			apart3: [][]uint32{{1, 4, 5}}, apart4: [][]uint32{{2, 3, 4, 5}}, apart: [][]uint32{{2, 3, 4, 5}}},
	} {
		for _, planted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, planted %v", tc.name, planted), func(t *testing.T) {
				t.Parallel()
				n := uint32(len(tc.in2))
				all := make([]Member, n)
				for i := range all {
					all[i] = upAs(uint32(i) + 1)
				}
				c := newUnfoundRig(t, all...)
				c.plant(func(p *replicaPlants) { p.serveBeforeTable, p.noRecovery = planted, true })
				c.interval(2, 0, tc.in2...)
				c.drop = func(n int, a *core.Action) bool {
					return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite && !slices.Contains(tc.holders, a.Peer.Node+1)
				}
				v := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
				waits := func(what string, done func(d uint32) bool, disks []uint32) {
					for i := 0; slices.ContainsFunc(disks, func(d uint32) bool { return !done(d) }); i++ {
						if i > 1_000_000 || !c.step() {
							t.Fatalf("%s: never on all of %v", what, disks)
						}
					}
				}
				waits("V logged", func(d uint32) bool { return c.reps[d-1].Store().newestWhole(testPool, c.ch) == MakeVersion(2, 1) }, tc.holders)
				c.split(n, tc.apart3...)
				c.unrecorded = planted
				heldReplyTable(c.rcluster, 3, false, tc.in3...)
				c.untilActive()
				c.until(v)
				if rp := c.reply(v); rp.Status != StatusOK {
					t.Fatalf("V is answered %+v", rp)
				}
				c.tearNewest(tc.forgets, 2, disklog.EntryDecision)
				c.drop = nil
				if planted {
					c.activations = nil
				}
				c.split(n, tc.apart4...)
				c.restart(tc.forgets)
				c.plant(func(p *replicaPlants) { p.noRecovery = false })
				heldReplyTable(c.rcluster, 4, false, tc.in4...)
				waits("its answer to disk 2", func(d uint32) bool { return c.hears(c.reps[1], d) }, tc.heard)
				c.split(n, tc.apart...)
				c.untilActive()
				c.runFor(20 * RetryAfter)
				if st, b := readBlock(c.rcluster, c.ch); !planted && st == StatusOK && b[0] != 8 {
					t.Errorf("interval 4 reads %d, not V", b[0])
				}
				c.split(n, []uint32{1, 2, 3, 4, 5})
				heldReplyTable(c.rcluster, 5, false, all...)
				c.untilActive()
				c.runFor(100 * RetryAfter)
				want := byte(8)
				if planted {
					want = 7
				}
				c.reads("with every disk up", StatusOK, want)
			})
		}
	}
}
