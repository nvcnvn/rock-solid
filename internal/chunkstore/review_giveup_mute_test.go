package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

type reviewWrite struct {
	chunk, block uint32
	fill         byte
}

// reviewWrites overwrites blocks of three chunks in turn, so that a record lost anywhere has older writes under it, newer
// ones over it, or neither.
var reviewWrites = []reviewWrite{{0, 0, 11}, {1, 0, 12}, {0, 1, 13}, {0, 0, 14}, {2, 0, 15}, {1, 0, 16}, {2, 1, 17}, {0, 1, 18}}

// Disks 1 and 2 hold the same acknowledged writes, and each restarts past one lost record, in every pair of the writes'
// records, with disk 3 up too or gone. No acknowledged write whose record one of them still holds may read as anything else
// with status OK after the first give-up, nor be gone after the second.
func TestReviewAGiveUpLosesNoWriteOneDiskStillHolds(t *testing.T) {
	t.Parallel()
	for a := range reviewWrites {
		t.Run(fmt.Sprint("disk 1 lost ", a), func(t *testing.T) {
			t.Parallel()
			reviewPairs(t, a)
		})
	}
}

func reviewPairs(t *testing.T, a int) {
	silent, late, mixed, differ := 0, 0, 0, 0
	{
		for b := range reviewWrites {
			tbl := rtable(1, 2)
			tbl.Pools[0].Replicas = 2
			tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
			c := newRCluster(t, tbl)
			at := [2][]core.LBA{}
			for _, w := range reviewWrites {
				lostDroppedWrite(c, chunkIn(pg0, 1, w.chunk), w.block, w.fill)
				for d := range 2 {
					e, ok := c.reps[d].Store().Index().Lookup(testPool, chunkIn(pg0, 1, w.chunk), uint16(w.block))
					if !ok || e.Header == 0 || slices.Contains(at[d], e.Header) {
						t.Fatalf("disk %d logged no record of %+v", d+1, w)
					}
					at[d] = append(at[d], e.Header)
				}
			}
			for d, k := range []int{a, b} {
				c.s.Node(uint32(d)).Disk(0).FlipBit(at[d][k], 24, 0x10)
				c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
				c.s.Restart(uint32(d))
			}
			c.publish(c.next(func(t *Table) {
				setInterval(t, pg0, 2)
				_, e := t.entry(pg0)
				e.Activated = 1
			}), false)
			c.runFor(60 * RetryAfter)
			lost := [2]uint64{c.reps[0].Store().LostLSN(), c.reps[1].Store().LostLSN()}
			if lost[0] == 0 || lost[1] == 0 {
				t.Fatalf("records %d and %d: the disks lost %v", a, b, lost)
			}
			want := map[[2]uint32]byte{}
			for _, w := range reviewWrites {
				want[[2]uint32{w.chunk, w.block}] = w.fill
			}
			check := func(when string, unfoundOK bool) {
				t.Helper()
				for _, k := range slices.SortedFunc(maps.Keys(want), func(x, y [2]uint32) int { return slices.Compare(x[:], y[:]) }) {
					ch, fill := chunkIn(pg0, 1, k[0]), want[k]
					id := c.read(pg0, ch, k[1]*core.BlockSize, core.BlockSize, c.primary(pg0))
					c.until(id)
					rp, got := c.reply(id), c.cl.data[id]
					switch {
					case rp.Status == StatusUnfound && unfoundOK:
						late++
					case rp.Status == StatusOK && bytes.Equal(got, bytes.Repeat([]byte{fill}, core.BlockSize)):
					case rp.Status == StatusOK && a == b && reviewWrites[a].chunk == k[0]:
						// Both disks lost the same record: nobody holds it.
						silent++
					case !unfoundOK && rp.Status == StatusOK && slices.ContainsFunc([]int{a, b}, func(i int) bool { return reviewWrites[i].chunk == k[0] && reviewWrites[i].block == k[1] }):
						// TestReviewASecondGiveUpKeepsTheWholeCopy is one of these.
						mixed++
					default:
						t.Errorf("records %d and %d lost, %s: chunk %d block %d reads as status %v, byte %v; %d was acknowledged and a disk holds it", a, b, when, k[0], k[1], rp.Status, got[:min(1, len(got))], fill)
					}
				}
			}
			if c.pgActive(&c.table.Pools[0], 0) {
				t.Fatalf("records %d and %d: the PG went on", a, b)
			}
			none := func(uint32) bool { return false }
			if _, err := giveUpAsLed(c, none); err != nil {
				t.Fatal(err)
			}
			c.untilActive()
			c.runFor(5 * RetryAfter)
			check("after the first give-up", true)
			if _, err := giveUpAsLed(c, none); err != nil && !errors.Is(err, ErrNothingLost) {
				t.Fatal(err)
			}
			c.untilActive()
			c.runFor(5 * RetryAfter)
			check("after the second give-up", false)
			if slices.ContainsFunc(reviewWrites, func(w reviewWrite) bool {
				return reviewHolds(c, 0, w.chunk, w.block) != reviewHolds(c, 1, w.chunk, w.block)
			}) {
				differ++
			}
		}
	}
	t.Logf("%d reads unfound after a first give-up, %d reads past a record both disks lost, %d reads after a second give-up without a write one disk held, %d of %d pairs end with two copies that differ", late, silent, mixed, differ, len(reviewWrites))
}

// The one disk left passed one lost record, any of them. After both give-ups each block reads its last write, but for what
// the lost record held, which reads as it was before.
func TestReviewTheLastDiskKeepsAllButTheLostRecord(t *testing.T) {
	t.Parallel()
	for a := range reviewWrites {
		c := newRCluster(t, rtable(1, 1))
		var at []core.LBA
		for _, w := range reviewWrites {
			lostDroppedWrite(c, chunkIn(pg0, 1, w.chunk), w.block, w.fill)
			e, _ := c.reps[0].Store().Index().Lookup(testPool, chunkIn(pg0, 1, w.chunk), uint16(w.block))
			at = append(at, e.Header)
		}
		cutOff(c, 2)
		cutOff(c, 3)
		c.s.Node(0).Disk(0).FlipBit(at[a], 24, 0x10)
		c.s.Crash(0, func(int, int, core.LBA) bool { return true })
		c.s.Restart(0)
		giveUpWindowMembers(c, false, Member{Disk: 1})
		c.runFor(60 * RetryAfter)
		gone := func(d uint32) bool { return d != 1 }
		for range 2 {
			if _, err := giveUpAsLed(c, gone); err != nil && !errors.Is(err, ErrNothingLost) {
				t.Fatalf("record %d: %v", a, err)
			}
			c.untilActive()
			c.runFor(5 * RetryAfter)
		}
		want := map[[2]uint32]byte{}
		for i, w := range reviewWrites {
			if i != a {
				want[[2]uint32{w.chunk, w.block}] = w.fill
			} else if _, ok := want[[2]uint32{w.chunk, w.block}]; !ok {
				want[[2]uint32{w.chunk, w.block}] = 0
			}
		}
		for k, fill := range want {
			id := c.read(pg0, chunkIn(pg0, 1, k[0]), k[1]*core.BlockSize, core.BlockSize, c.primary(pg0))
			c.until(id)
			if rp, b := c.reply(id), c.cl.data[id]; rp.Status != StatusOK || len(b) == 0 || b[0] != fill {
				t.Errorf("record %d lost: chunk %d block %d reads as status %v, byte %v; want %d", a, k[0], k[1], rp.Status, b[:min(1, len(b))], fill)
			}
		}
	}
}

// Chunk 0 takes 11, then 14 over it on block 0, then 18 on block 1, all acknowledged on disks 1 and 2. Disk 1 restarts past
// the record of 14, disk 2 past an older one, of another chunk. Disk 2 so holds chunk 0 complete, and both name 18's version in
// doubt. The first give-up leaves the chunk unfound. The second is confirmed as "go back to the newest version a member left
// holds whole": block 0 must then read 14, not 11 beside 18.
func TestReviewASecondGiveUpKeepsTheWholeCopy(t *testing.T) {
	t.Parallel()
	for _, lead := range []int{0, 1} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 2
		ms := []Member{{Disk: 1}, {Disk: 2}}
		if lead == 1 {
			slices.Reverse(ms)
		}
		tbl.Pools[0].PGs[0].Members = ms
		c := newRCluster(t, tbl)
		x, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
		header := func(d int, ch core.ChunkID) core.LBA {
			e, ok := c.reps[d].Store().Index().Lookup(testPool, ch, 0)
			if !ok || e.Header == 0 {
				t.Fatal("no record")
			}
			return e.Header
		}
		holds := func(d int) byte {
			e, ok := c.reps[d].Store().Index().Lookup(testPool, x, 0)
			if !ok {
				return 0
			}
			return c.s.Node(uint32(d)).Disk(0).Read(e.LBA, 1)[0]
		}
		lostDroppedWrite(c, x, 0, 11)
		lostDroppedWrite(c, other, 0, 12)
		old := header(1, other)
		lostDroppedWrite(c, x, 0, 14)
		newer := header(0, x)
		lostDroppedWrite(c, x, 1, 18)
		for d, at := range []core.LBA{newer, old} {
			c.s.Node(uint32(d)).Disk(0).FlipBit(at, 24, 0x10)
			c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
			c.s.Restart(uint32(d))
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Activated = 1
		}), false)
		c.runFor(60 * RetryAfter)
		none := func(uint32) bool { return false }
		for i := range 2 {
			t.Logf("disk %d leads, before give-up %d: block 0 is %d on disk 1, %d on disk 2", lead+1, i+1, holds(0), holds(1))
			g, err := giveUpAsLed(c, none)
			if err != nil {
				t.Fatal(err)
			}
			c.untilActive()
			c.runFor(20 * RetryAfter)
			st, b := readBlock(c, x)
			t.Logf("disk %d leads, give-up %+v: block 0 reads as status %v, byte %v", lead+1, g, st, b[:min(1, len(b))])
			if i == 1 && (st != StatusOK || b[0] != 14) {
				t.Errorf("disk %d leads: after the second give-up the acknowledged 14, whole on disk 2, reads as status %v, byte %v", lead+1, st, b[:min(1, len(b))])
			}
		}
		t.Logf("disk %d leads, at the end: block 0 is %d on disk 1, %d on disk 2", lead+1, holds(0), holds(1))
	}
}

// As above with disk 1 leading. After the second give-up the PG is active with nothing unfound or lacking, and no write
// follows: the block then reads the same whichever disk leads.
func TestReviewCopiesAgreeAfterASecondGiveUp(t *testing.T) {
	t.Parallel()
	c := reviewSecondGiveUp(t)
	x := chunkIn(pg0, 1, 0)
	l, ok := c.reps[0].Lead(pg0, 4)
	t.Logf("interval 4: led %v, active %v, unfound %d, lacking %d, short %v", ok, l.Active, l.Unfound, l.Lacking, l.Short)
	_, first := readBlock(c, x)
	for k, ms := range [][]Member{{{Disk: 2}, {Disk: 1}}, {{Disk: 1}, {Disk: 2}}} {
		lostDroppedInterval(c, uint32(5+k), ms...)
		c.runFor(100 * RetryAfter)
		st, b := readBlock(c, x)
		t.Logf("interval %d, disk %d leads: block 0 reads as status %v, byte %v", 5+k, ms[0].Disk, st, b[:min(1, len(b))])
		if st != StatusOK || b[0] != first[0] {
			t.Errorf("disk %d leading reads block 0 as status %v, byte %v; interval 4 read %d and nobody wrote since", ms[0].Disk, st, b[:min(1, len(b))], first[0])
		}
	}
}

func reviewSecondGiveUp(t *testing.T) *rcluster {
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	c := newRCluster(t, tbl)
	x, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	at := func(d int, ch core.ChunkID) core.LBA {
		e, _ := c.reps[d].Store().Index().Lookup(testPool, ch, 0)
		return e.Header
	}
	lostDroppedWrite(c, x, 0, 11)
	lostDroppedWrite(c, other, 0, 12)
	lostDroppedWrite(c, x, 0, 14)
	bad := []core.LBA{at(0, x), at(1, other)}
	lostDroppedWrite(c, x, 1, 18)
	for d, l := range bad {
		c.s.Node(uint32(d)).Disk(0).FlipBit(l, 24, 0x10)
		c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
		c.s.Restart(uint32(d))
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Activated = 1
	}), false)
	c.runFor(60 * RetryAfter)
	for range 2 {
		if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err != nil {
			t.Fatal(err)
		}
		c.untilActive()
		c.runFor(100 * RetryAfter)
	}
	return c
}

// reviewHolds is the first byte node d's disk maps at a block of PG 0's chunk ch.
func reviewHolds(c *rcluster, d int, ch, block uint32) byte {
	e, ok := c.reps[d].Store().Index().Lookup(testPool, chunkIn(pg0, 1, ch), uint16(block))
	if !ok || e.LBA == 0 {
		return 0
	}
	return c.s.Node(uint32(d)).Disk(0).Read(e.LBA+core.LBA(uint16(block)-e.First), 1)[0]
}

// The rule before #419 refuses the give-up of this PG, so its copies could not come to differ this way.
func TestReviewTheOldRuleRefusesTheGiveUpOfTwoMuteDisks(t *testing.T) {
	e := &PGEntry{Interval: 2, Activated: 1, Members: []Member{{Disk: 1}, {Disk: 2}}, Past: []PastInterval{{Interval: 1, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}}}}}
	lead := &LeadState{Interval: 2, Lost: []uint32{1, 2}}
	none := func(uint32) bool { return false }
	if _, err := checkGiveUp(pg0, e, none, lead, placementPlants{lostNotStopped: true}); !errors.Is(err, ErrNothingLost) {
		t.Errorf("the old rule: %v", err)
	}
	if _, err := checkGiveUp(pg0, e, none, lead, placementPlants{}); err != nil {
		t.Errorf("the new rule: %v", err)
	}
}

// The report names a disk only for an answer past a lost record, and none once peering decided: a disk that answered soundly,
// while the peering waits on another interval's members, must not count as one that can say nothing.
func TestReviewOnlyALostAnswerIsReportedLost(t *testing.T) {
	pr := &peering{replies: []peerReply{{disk: 4, lost: true}, {disk: 1}, {disk: 2, lost: true}}}
	if ds := pr.lost(); !slices.Equal(ds, []uint32{2, 4}) {
		t.Errorf("the peering reports %v lost; want 2 and 4", ds)
	}
	pr.decided = true
	if ds := pr.lost(); ds != nil {
		t.Errorf("a decided peering reports %v lost", ds)
	}
}
