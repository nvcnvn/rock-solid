package chunkstore

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

type muteWrite struct {
	chunk, block uint32
	fill         byte
}

// muteWrites overwrites blocks of three chunks in turn, so that a record lost anywhere has older writes under it, newer
// ones over it, or neither.
var muteWrites = []muteWrite{{0, 0, 11}, {1, 0, 12}, {0, 1, 13}, {0, 0, 14}, {2, 0, 15}, {1, 0, 16}, {2, 1, 17}, {0, 1, 18}}

// copyByte is the first byte node n's disk maps at a block of chunk ch, 0 for none.
func copyByte(c *rcluster, n int, ch core.ChunkID, block uint16) byte {
	e, ok := c.reps[n].Store().Index().Lookup(testPool, ch, block)
	if !ok || e.LBA == 0 {
		return 0
	}
	return c.s.Node(uint32(n)).Disk(0).Read(e.LBA+core.LBA(block-e.First), 1)[0]
}

// muteDisks is PG 0 on disks 1 and 2, the first of members leading, with writes acknowledged on both, each disk restarted past
// the lost record of its write in lost, and interval 2 waiting, as neither can say what the PG keeps.
func muteDisks(t *testing.T, writes []muteWrite, lost [2]int, members []Member, plant func(*rcluster)) *rcluster {
	t.Helper()
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = members
	c := newRCluster(t, tbl)
	if plant != nil {
		plant(c)
	}
	var at [2][]core.LBA
	for _, w := range writes {
		ch := chunkIn(pg0, 1, w.chunk)
		lostDroppedWrite(c, ch, w.block, w.fill)
		for d := range at {
			e, ok := c.reps[d].Store().Index().Lookup(testPool, ch, uint16(w.block))
			if !ok || e.Header == 0 || slices.Contains(at[d], e.Header) {
				t.Fatalf("disk %d logged no record of %+v", d+1, w)
			}
			at[d] = append(at[d], e.Header)
		}
	}
	for d, k := range lost {
		disklogtest.RotHeader(c.s.Node(uint32(d)).Disk(0), at[d][k], 24, 0x10)
		c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
		c.s.Restart(uint32(d))
	}
	if plant != nil {
		plant(c)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Activated = 1
	}), false)
	c.runFor(60 * RetryAfter)
	if c.pgActive(&c.table.Pools[0], 0) {
		t.Fatalf("writes %v lost: the PG went on though no disk can say what it keeps", lost)
	}
	for d := range at {
		if c.reps[d].Store().LostLSN() == 0 {
			t.Fatalf("disk %d lost no record", d+1)
		}
	}
	return c
}

// giveUpMute gives the PG up, again only if a chunk was left unfound, and runs until the copies are refilled.
func giveUpMute(c *rcluster, again bool) {
	c.t.Helper()
	if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err != nil && (!again || !errors.Is(err, ErrNothingLost)) {
		c.t.Fatal(err)
	}
	c.untilActive()
	c.runFor(20 * RetryAfter)
}

func upMembers(disks ...uint32) (ms []Member) {
	for _, d := range disks {
		ms = append(ms, Member{Disk: d})
	}
	return ms
}

// Disks 1 and 2 hold the same acknowledged writes, and each restarts past one lost record, in every pair of the writes'
// records. After the first give-up a chunk reads its last writes if either disk lost no record of it, else that or as unfound.
// After the second each chunk is one disk's copy, the same on both disks: the whole one where a disk lost no record of it.
func TestGiveUpsOfTwoMuteDisksLeaveOneCopyTheWholeOneIfThereIsOne(t *testing.T) {
	t.Parallel()
	for a := range muteWrites {
		t.Run(fmt.Sprint("disk 1 lost ", a), func(t *testing.T) {
			t.Parallel()
			for b := range muteWrites {
				mutePair(t, [2]int{a, b})
			}
		})
	}
}

func mutePair(t *testing.T, lost [2]int) {
	c := muteDisks(t, muteWrites, lost, upMembers(1, 2), nil)
	var copies [3][3][2]byte // of the writes, by chunk and block: all, then those disk 1 has left, then disk 2
	for i, w := range muteWrites {
		for k := range copies {
			if k == 0 || i != lost[k-1] {
				copies[k][w.chunk][w.block] = w.fill
			}
		}
	}
	for _, again := range []bool{false, true} {
		giveUpMute(c, again)
		for ch := range uint32(3) {
			whole := muteWrites[lost[0]].chunk != ch || muteWrites[lost[1]].chunk != ch
			var got [2]byte
			var st [2]Status
			for b := range got {
				id := c.read(pg0, chunkIn(pg0, 1, ch), uint32(b)*core.BlockSize, core.BlockSize, c.primary(pg0))
				c.until(id)
				if st[b] = c.reply(id).Status; st[b] == StatusOK {
					got[b] = c.cl.data[id][0]
				}
			}
			switch {
			case whole && (st != [2]Status{} || got != copies[0][ch]):
				t.Errorf("writes %v lost, again %v: chunk %d reads %v, statuses %v; a disk holds %v whole", lost, again, ch, got, st, copies[0][ch])
			case !whole && !again && st == [2]Status{StatusUnfound, StatusUnfound}:
			case !whole && (st != [2]Status{} || got != copies[1][ch] && got != copies[2][ch]):
				t.Errorf("writes %v lost, again %v: chunk %d reads %v, statuses %v; the disks hold %v and %v", lost, again, ch, got, st, copies[1][ch], copies[2][ch])
			}
		}
	}
	for _, w := range muteWrites {
		if x, y := copyByte(c, 0, chunkIn(pg0, 1, w.chunk), uint16(w.block)), copyByte(c, 1, chunkIn(pg0, 1, w.chunk), uint16(w.block)); x != y {
			t.Errorf("writes %v lost: chunk %d block %d is %d on disk 1, %d on disk 2", lost, w.chunk, w.block, x, y)
		}
	}
}

// oneChunk writes 11 and over it 14 to block 0 of a chunk, then 18 to block 1, with a write to another chunk between.
var oneChunk = []muteWrite{{0, 0, 11}, {1, 0, 12}, {0, 0, 14}, {0, 1, 18}}

// Disk 1 lost the record of 14 and disk 2 that of 11, so neither copy is known to be whole, and both are under the version of
// 18. The second give-up takes the primary's, whichever disk leads, and the block reads the same once the other leads. With
// everyCopyKept the two copies stay different, and the block changes with the primary though nobody writes.
func TestASecondGiveUpTakesThePrimarysCopyOnEveryDisk(t *testing.T) {
	t.Parallel()
	x := chunkIn(pg0, 1, 0)
	run := func(first, second uint32, plant func(*rcluster)) (reads [3]byte) {
		c := muteDisks(t, oneChunk, [2]int{2, 0}, upMembers(first, second), plant)
		giveUpMute(c, false)
		giveUpMute(c, true)
		for k, ms := range [][]Member{nil, upMembers(second, first), upMembers(first, second)} {
			if ms != nil {
				lostDroppedInterval(c, uint32(4+k), ms...)
				c.runFor(20 * RetryAfter)
			}
			st, b := readBlock(c, x)
			if st != StatusOK {
				t.Fatalf("disk %d leading, read %d: status %v", first, k, st)
			}
			reads[k] = b[0]
		}
		return reads
	}
	if got := run(1, 2, nil); got != [3]byte{11, 11, 11} {
		t.Errorf("disk 1 leading: block 0 reads %v; want disk 1's 11", got)
	}
	if got := run(2, 1, nil); got != [3]byte{14, 14, 14} {
		t.Errorf("disk 2 leading: block 0 reads %v; want disk 2's 14", got)
	}
	if got := run(1, 2, func(c *rcluster) { plantAll(c, func(p *replicaPlants) { p.everyCopyKept = true }) }); got != [3]byte{11, 14, 11} {
		t.Errorf("everyCopyKept: block 0 reads %v; the bug reads 11, 14, 11", got)
	}
}

// Disk 1 lost the record of 14, disk 2 one of another chunk, so disk 2 holds the chunk whole and its log shows it: the first
// give-up keeps its copy though disk 1 leads. With proofIgnored disk 2 cannot tell, and the second give-up takes disk 1's,
// without the acknowledged 14.
func TestAGiveUpKeepsTheCopyADiskCanProveWhole(t *testing.T) {
	t.Parallel()
	x := chunkIn(pg0, 1, 0)
	for _, ignored := range []bool{false, true} {
		var plant func(*rcluster)
		want := byte(14)
		if ignored {
			plant, want = func(c *rcluster) {
				c.storePlants.proofIgnored = true
				for _, r := range c.reps {
					r.Store().plant.proofIgnored = true
				}
			}, 11
		}
		c := muteDisks(t, oneChunk, [2]int{2, 1}, upMembers(1, 2), plant)
		giveUpMute(c, false)
		if ignored {
			giveUpMute(c, true)
		}
		if st, b := readBlock(c, x); st != StatusOK || b[0] != want {
			t.Errorf("proofIgnored %v: block 0 reads as status %v, byte %v; want %d", ignored, st, b[:min(1, len(b))], want)
		}
	}
}

// As in TestASecondGiveUpTakesThePrimarysCopyOnEveryDisk, but disk 1 goes down before the peering after the second give-up, so
// disk 2's copy is chosen without it. Disk 1 comes back to lead, holding the version chosen with its own bytes: the copy of the
// disk that persisted the newer decision stands, and disk 1 is refilled from it. With copyChosenAgain disk 1's is taken, and
// block 0 goes back to 11 though nobody writes.
func TestADiskAwayWhenACopyWasChosenIsRefilledThoughItLeads(t *testing.T) {
	t.Parallel()
	for _, again := range []bool{false, true} {
		x, want := chunkIn(pg0, 1, 0), byte(14)
		var plant func(*rcluster)
		if again {
			want, plant = 11, func(c *rcluster) { plantAll(c, func(p *replicaPlants) { p.copyChosenAgain = true }) }
		}
		c := muteDisks(t, oneChunk, [2]int{2, 0}, upMembers(1, 2), plant)
		giveUpMute(c, false)
		cutOff(c, 1)
		if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err != nil {
			t.Fatal(err)
		}
		c.runFor(3 * RetryAfter)
		lostDroppedInterval(c, 5, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2})
		if st, b := readBlock(c, x); st != StatusOK || b[0] != 14 {
			t.Fatalf("disk 2 alone reads status %v, byte %v; want its 14", st, b[:min(1, len(b))])
		}
		for n := range len(c.reps) {
			if n != 0 {
				c.s.Heal(uint32(n), 0)
			}
		}
		if ch := c.listed(0, x); ch.Whole != c.listed(1, x).Whole || ch.ListedIn != 0 || copyByte(c, 0, x, 0) != 11 {
			t.Fatalf("disk 1 has %+v with %d at block 0; want disk 2's version, unlisted, with 11", ch, copyByte(c, 0, x, 0))
		}
		lostDroppedInterval(c, 6, upMembers(1, 2)...)
		c.runFor(20 * RetryAfter)
		if st, b := readBlock(c, x); st != StatusOK || b[0] != want || copyByte(c, 0, x, 0) != want || copyByte(c, 1, x, 0) != want {
			t.Errorf("copyChosenAgain %v: with disk 1 back and leading, block 0 reads as status %v, byte %v; want %d", again, st, b[:min(1, len(b))], want)
		}
	}
}

// To keep another disk's copy, an operator makes it the primary before the second give-up.
func TestAnOperatorChoosesTheCopyByThePrimary(t *testing.T) {
	t.Parallel()
	x := chunkIn(pg0, 1, 0)
	c := muteDisks(t, oneChunk, [2]int{2, 0}, upMembers(1, 2), nil)
	giveUpMute(c, false)
	lostDroppedInterval(c, 4, upMembers(2, 1)...)
	if st, _ := readBlock(c, x); st != StatusUnfound {
		t.Fatalf("the chunk reads as status %v before the second give-up", st)
	}
	giveUpMute(c, true)
	if st, b := readBlock(c, x); st != StatusOK || b[0] != 14 {
		t.Errorf("block 0 reads as status %v, byte %v; want disk 2's 14", st, b[:min(1, len(b))])
	}
}

// The one disk left passed one lost record, any of them. After both give-ups each block reads its last write, but for what
// the lost record held, which reads as it was before.
func TestTheLastDiskKeepsAllButTheLostRecord(t *testing.T) {
	t.Parallel()
	for a := range muteWrites {
		c := newRCluster(t, rtable(1, 1))
		var at []core.LBA
		for _, w := range muteWrites {
			lostDroppedWrite(c, chunkIn(pg0, 1, w.chunk), w.block, w.fill)
			e, _ := c.reps[0].Store().Index().Lookup(testPool, chunkIn(pg0, 1, w.chunk), uint16(w.block))
			at = append(at, e.Header)
		}
		cutOff(c, 2)
		cutOff(c, 3)
		disklogtest.RotHeader(c.s.Node(0).Disk(0), at[a], 24, 0x10)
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
		for i, w := range muteWrites {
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

// The lists of the peering after interval 43 was given up for a chunk it left unfound: one member's copy goes off the list.
func TestThePeeringAfterAGiveUpTakesOneCopy(t *testing.T) {
	ch, other := core.ChunkID{Volume: 1, Inode: 2}, core.ChunkID{Volume: 1, Inode: 3}
	hold := func(disk, decided uint32, v uint64) peerReply {
		return peerReply{disk: disk, decided: decided, chunks: []ChunkPeer{{Chunk: ch, Whole: v, Logged: v}}}
	}
	k, older := v41(8), v41(7)
	for _, tc := range []struct {
		name    string
		marks   [3]Mark
		given   core.ChunkID
		replies []peerReply
		listed  []uint32
	}{
		{"all hold it", [3]Mark{}, ch, []peerReply{hold(3, 43, k), hold(2, 43, k), hold(1, 43, k)}, []uint32{3, 2}},
		{"the primary holds an older version", [3]Mark{}, ch, []peerReply{hold(1, 43, older), hold(3, 43, k), hold(2, 43, k)}, []uint32{1, 3}},
		{"disk 1, first in order, is down", [3]Mark{MarkDown}, ch, []peerReply{hold(1, 43, k), hold(2, 43, k), hold(3, 43, k)}, []uint32{3}},
		{"disks 2 and 3 persisted a decision since", [3]Mark{}, ch, []peerReply{hold(1, 43, k), hold(2, 45, k), hold(3, 45, k)}, []uint32{1}},
		{"another chunk was given up", [3]Mark{}, other, []peerReply{hold(1, 43, k), hold(2, 45, k), hold(3, 45, k)}, nil},
	} {
		e := &PGEntry{Interval: 46, Activated: 43, GiveUps: []GiveUp{{Interval: 43, Drop: true, Chunks: []core.ChunkID{tc.given}}}}
		for i, m := range tc.marks {
			e.Members = append(e.Members, Member{Disk: uint32(i + 1), Mark: m})
		}
		_, got := keep(e, tc.replies, nil, nil, replicaPlants{})
		var listed []uint32
		for _, r := range tc.replies {
			if len(r.list) > 0 {
				listed = append(listed, r.disk)
			}
		}
		if len(got) != 1 || got[0].kept != k || got[0].unfound || !slices.Equal(listed, tc.listed) {
			t.Errorf("%s: decided %+v, listed disks %v; want %#x kept and %v listed", tc.name, got, listed, k, tc.listed)
		}
	}
}
