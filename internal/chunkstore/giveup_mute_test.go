package chunkstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// giveUpAsLed gives PG 0 up as the leader does on its primary's report, and starts the interval after.
func giveUpAsLed(c *rcluster, gone func(uint32) bool) (GiveUp, error) {
	c.t.Helper()
	_, e := c.table.entry(pg0)
	r, k := c.reps[c.primary(pg0)], e.Interval
	lead, ok := r.Lead(pg0, k)
	if !ok {
		c.t.Fatalf("the primary does not lead interval %d", k)
	}
	lead.Chunks = r.UnfoundChunks(pg0, k, nil)
	g, err := CheckGiveUp(pg0, e, gone, &lead)
	if err == nil {
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, k+1)
			_, e := t.entry(pg0)
			e.GiveUps = append(e.GiveUps, g.GiveUp)
		}), false)
	}
	return g.GiveUp, err
}

// restartPast has disk d restart past the lost record of chunk ch.
func restartPast(c *rcluster, d int, ch core.ChunkID) {
	c.t.Helper()
	e, ok := c.reps[d-1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		c.t.Fatalf("disk %d maps no record of %v", d, ch)
	}
	disklogtest.RotHeader(c.s.Node(uint32(d-1)).Disk(0), e.Header, 24, 0x10)
	c.s.Crash(uint32(d-1), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(d - 1))
}

func cutOff(c *rcluster, disk int) {
	for n := range len(c.reps) {
		if n != disk-1 {
			c.s.Partition(uint32(n), uint32(disk-1), false)
		}
	}
}

// Every member restarts past the same lost record right after a give-up of an unfound chunk, or with nothing given up:
// nobody left can say what the PG keeps, so peering waits. The leader refuses a give-up until every member answered so, then
// takes it and names them. The PG goes on: a chunk the record can have held nothing of reads as it was, and the one it did
// hold a write of, under a newer one, is unfound, never zeros, until a second give-up takes what the disks map (#419).
func TestAPGWhoseMembersAllPassedALostRecordHasAWayOut(t *testing.T) {
	t.Parallel()
	for _, given := range []bool{true, false} {
		c := newRCluster(t, rtable(1, 2))
		before, bad, after, x := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1), chunkIn(pg0, 1, 2), chunkIn(pg0, 1, 3)
		for i, ch := range []core.ChunkID{before, bad, after} {
			heldReplyWrite(c, ch, byte(7+i))
		}
		lostDroppedWrite(c, bad, 1, 18)
		for d := range 3 {
			restartPast(c, d+1, bad)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Activated = 1
			if given {
				e.GiveUps = []GiveUp{{Interval: 1, Drop: true, Chunks: []core.ChunkID{x}}}
			}
		}), false)
		c.runFor(100 * RetryAfter)
		if c.pgActive(&c.table.Pools[0], 0) {
			t.Fatalf("given %v: the PG went on though no member can say what it keeps", given)
		}
		want := func(ch core.ChunkID, st Status, fill byte) {
			t.Helper()
			if got, b := readBlock(c, ch); got != st || st == StatusOK && b[0] != fill {
				t.Errorf("given %v: chunk %v reads as status %v, byte %v; want status %v, byte %d", given, ch, got, b[:min(1, len(b))], st, fill)
			}
		}
		giveUp := func() GiveUp {
			t.Helper()
			g, err := giveUpAsLed(c, func(uint32) bool { return false })
			if err != nil {
				t.Fatalf("given %v: the leader refuses the give-up: %v", given, err)
			}
			c.untilActive()
			return g
		}
		if g := giveUp(); !g.All || g.Drop || !slices.Equal(g.Hear, []uint32{1, 2, 3}) {
			t.Fatalf("given %v: the first give-up is %+v", given, g)
		}
		want(before, StatusOK, 7)
		want(after, StatusOK, 9)
		want(bad, StatusUnfound, 0)
		if g := giveUp(); !slices.Equal(g.Chunks, []core.ChunkID{bad}) {
			t.Fatalf("given %v: the second give-up is %+v", given, g)
		}
		want(before, StatusOK, 7)
		want(after, StatusOK, 9)
		want(bad, StatusOK, 0)
	}
}

// Two faults reach the same wait: disks 2 and 3 are lost for good, and disk 1, the last member of the interval that took the
// writes, is up but past a lost record.
func TestTheLastDiskOfAnIntervalPastALostRecordHasAWayOut(t *testing.T) {
	t.Parallel()
	tbl := rtable(2, 2)
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 4}, {Disk: 5}}
	c := newRCluster(t, tbl)
	before, bad := chunkIn(pg0, 2, 0), chunkIn(pg0, 2, 1)
	heldReplyWrite(c, before, 7)
	heldReplyWrite(c, bad, 3)
	cutOff(c, 2)
	cutOff(c, 3)
	restartPast(c, 1, bad)
	giveUpWindowMembers(c, false, Member{Disk: 1}, Member{Disk: 4}, Member{Disk: 5})
	c.runFor(60 * RetryAfter)
	if c.pgActive(&c.table.Pools[0], 0) {
		t.Fatal("the PG went on though no member can say what it keeps")
	}
	if _, err := giveUpAsLed(c, func(d uint32) bool { return d == 2 || d == 3 }); err != nil {
		t.Fatalf("the PG waits for ever and the leader refuses: %v", err)
	}
	c.untilActive()
	if st, b := readBlock(c, before); st != StatusOK || b[0] != 7 {
		t.Errorf("the write from before the lost record reads as status %v, byte %v", st, b[:min(1, len(b))])
	}
}

// At min_live 1 the one disk left is past a lost record. With given, an operator gave the PG up and the disk restarts before the
// interval after it activates: the interval started then needs the overtaken one, whose one member proves nothing. Another
// give-up ends the wait, with the disk's copies kept.
func TestTheOneDiskLeftPastALostRecordRestartsAgain(t *testing.T) {
	t.Parallel()
	for _, given := range []bool{true, false} {
		tbl := rtable(2, 1)
		tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 3}}
		c := newRCluster(t, tbl)
		before, bad := chunkIn(pg0, 2, 0), chunkIn(pg0, 2, 1)
		heldReplyWrite(c, before, 7)
		heldReplyWrite(c, bad, 3)
		giveUpWindowMembers(c, true, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3})
		c.runFor(3 * RetryAfter)
		cutOff(c, 2)
		cutOff(c, 3)
		restartPast(c, 1, bad)
		giveUpWindowMembers(c, false, Member{Disk: 1})
		c.runFor(20 * RetryAfter)
		gone := func(d uint32) bool { return d == 2 || d == 3 }
		if given {
			if _, err := giveUpAsLed(c, gone); err != nil {
				t.Fatal(err)
			}
		}
		c.s.Crash(0, func(int, int, core.LBA) bool { return false })
		c.s.Restart(0)
		giveUpWindowMembers(c, false, Member{Disk: 1, Mark: MarkDown})
		giveUpWindowMembers(c, false, Member{Disk: 1})
		c.runFor(60 * RetryAfter)
		if _, err := giveUpAsLed(c, gone); err != nil {
			t.Fatalf("given %v: the PG waits for ever and the leader refuses: %v", given, err)
		}
		c.untilActive()
		if st, b := readBlock(c, before); st != StatusOK || b[0] != 7 {
			t.Errorf("given %v: the write from before the lost record reads as status %v, byte %v", given, st, b[:min(1, len(b))])
		}
	}
}

// A give-up takes a PG as stopped only once each up member of an interval its peering needs is gone or answered as lost in
// the current interval.
func TestAGiveUpNeedsEveryMemberMute(t *testing.T) {
	e := &PGEntry{Interval: 3, Activated: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 4}},
		Past: []PastInterval{{Interval: 2, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}}}}
	gone3 := func(d uint32) bool { return d == 3 }
	for _, tc := range []struct {
		name  string
		gone  func(uint32) bool
		lead  *LeadState
		plant placementPlants
		want  error
	}{
		{"1 and 2 lost, 3 gone", gone3, &LeadState{Interval: 3, Lost: []uint32{1, 2}}, placementPlants{}, nil},
		{"1, 2 and 3 lost", func(uint32) bool { return false }, &LeadState{Interval: 3, Lost: []uint32{1, 2, 3}}, placementPlants{}, nil},
		{"3 silent", func(uint32) bool { return false }, &LeadState{Interval: 3, Lost: []uint32{1, 2}}, placementPlants{}, ErrNothingLost},
		{"2 can answer", gone3, &LeadState{Interval: 3, Lost: []uint32{1}}, placementPlants{}, ErrNothingLost},
		{"a report of the interval before", gone3, &LeadState{Interval: 2, Lost: []uint32{1, 2}}, placementPlants{}, ErrNothingLost},
		{"no report", gone3, nil, placementPlants{}, ErrNothingLost},
		{"lostNotStopped", gone3, &LeadState{Interval: 3, Lost: []uint32{1, 2}}, placementPlants{lostNotStopped: true}, ErrNothingLost},
	} {
		if g, err := checkGiveUp(pg0, e, tc.gone, tc.lead, tc.plant); !errors.Is(err, tc.want) || err == nil && (!g.All || g.Drop) {
			t.Errorf("%s: %+v, %v; want %v", tc.name, g, err, tc.want)
		}
	}
}

// After a give-up of a stopped PG, a disk it must hear that answers as past a lost record is heard: with another still
// silent, no further give-up is taken until that one is gone.
func TestAMuteDiskAPGMustHearIsNotGone(t *testing.T) {
	e := &PGEntry{Interval: 5, Activated: 2, Members: []Member{{Disk: 1}, {Disk: 4}, {Disk: 5}}, GiveUps: []GiveUp{{Interval: 4, All: true, Hear: []uint32{1, 4, 5}}}}
	lead := &LeadState{Interval: 5, Lost: []uint32{1}}
	if g, err := CheckGiveUp(pg0, e, func(uint32) bool { return false }, lead); !errors.Is(err, ErrNothingLost) {
		t.Errorf("with disk 1 past a lost record and disk 4 silent: %+v, %v", g, err)
	}
	if _, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 4 }, lead); err != nil {
		t.Errorf("with disk 4 gone: %v", err)
	}
}

// headersOn is where each log record of disk d has its header, by LSN, and the last LSN.
func headersOn(c *rcluster, d int) (at map[uint64]core.LBA, last uint64) {
	at = map[uint64]core.LBA{}
	disk := c.s.Node(uint32(d - 1)).Disk(0)
	for l := range core.LBA(disk.Blocks()) {
		if b := disk.Read(l, 1); string(b[:4]) == "RSRC" {
			n := binary.LittleEndian.Uint64(b[32:])
			at[n], last = l, max(last, n)
		}
	}
	return at, last
}

// X is acknowledged on disks 1 and 2 at min_live 1. Y over it reaches disk 2 alone, is never acknowledged, and interval 2
// drops it. Both disks then restart past a lost record, disk 2 past one it logged right after Y, which may be the one that
// says Y was dropped. The operator's give-up loses no acknowledged write; X's block reads X or, as the operator is told before
// the yes, the dropped Y.
func TestAGiveUpOfMuteDisksKeepsEveryAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, after := range []uint64{1, 2} {
		c := newRCluster(t, rtable(1, 1))
		members := []Member{{Disk: 1}, {Disk: 2}}
		lostDroppedInterval(c, 2, members...)
		ch := chunkIn(pg0, 1, 0)
		lostDroppedWrite(c, ch, 0, 7)
		c.s.Node(0).Disk(0).Hang(true)
		was := c.listed(1, ch).Whole
		y := c.write(pg0, ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
		for c.listed(1, ch).Whole == was {
			if !c.step() {
				t.Fatal("disk 2 never held Y")
			}
		}
		if _, ok := c.cl.replies[y]; ok {
			t.Fatal("Y was acknowledged")
		}
		_, yLSN := headersOn(c, 2)
		for _, n := range []uint32{0, 1} {
			c.s.Crash(n, func(int, int, core.LBA) bool { return false })
			c.s.Node(n).Disk(0).Hang(false)
			c.s.Restart(n)
		}
		lostDroppedInterval(c, 3, members...)
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
			t.Fatalf("interval 3 reads status %v, byte %v; want X", st, b[:min(1, len(b))])
		}
		acked := map[core.ChunkID]byte{}
		for i := range uint32(3) {
			acked[chunkIn(pg0, 1, 1+i)] = byte(20 + i)
			lostDroppedWrite(c, chunkIn(pg0, 1, 1+i), 0, byte(20+i))
		}

		at1, last1 := headersOn(c, 1)
		at2, _ := headersOn(c, 2)
		disklogtest.RotHeader(c.s.Node(0).Disk(0), at1[last1-1], 24, 0x10)
		disklogtest.RotHeader(c.s.Node(1).Disk(0), at2[yLSN+after], 24, 0x10)
		for _, n := range []uint32{0, 1} {
			c.s.Crash(n, func(int, int, core.LBA) bool { return true })
			c.s.Restart(n)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 4)
			_, e := t.entry(pg0)
			e.Activated = 3
		}), false)
		c.runFor(60 * RetryAfter)
		if c.pgActive(&c.table.Pools[0], 0) {
			t.Fatalf("record %d after Y: the PG went on though no member can say what it keeps", after)
		}
		for range 2 {
			if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err != nil && !errors.Is(err, ErrNothingLost) {
				t.Fatal(err)
			}
			c.untilActive()
			c.runFor(5 * RetryAfter)
		}
		for ch, fill := range acked {
			if st, b := readBlock(c, ch); st != StatusOK || b[0] != fill {
				t.Errorf("record %d after Y: acknowledged chunk %v reads as status %v, byte %v; want %d", after, ch, st, b[:min(1, len(b))], fill)
			}
		}
		st, b := readBlock(c, ch)
		if st != StatusOK || b[0] != 7 && b[0] != 8 {
			t.Errorf("record %d after Y: X's block reads as status %v, byte %v; want X or Y", after, st, b[:min(1, len(b))])
		}
		t.Logf("record %d after Y: X's block reads %d", after, b[:min(1, len(b))])
	}
}

// A disk that lost a record cannot name the chunk it was of: after the give-up the chunk reads, with status OK, as it was
// before that write, or as zeros where it was the only one.
func TestAGiveUpCannotNameTheChunkOfTheLostRecord(t *testing.T) {
	t.Parallel()
	for _, was := range []byte{5, 0} {
		tbl := rtable(2, 2)
		tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 4}, {Disk: 5}}
		c := newRCluster(t, tbl)
		bad := chunkIn(pg0, 2, 1)
		if was != 0 {
			heldReplyWrite(c, bad, was)
		}
		heldReplyWrite(c, bad, 6)
		cutOff(c, 2)
		cutOff(c, 3)
		restartPast(c, 1, bad)
		giveUpWindowMembers(c, false, Member{Disk: 1}, Member{Disk: 4}, Member{Disk: 5})
		c.runFor(60 * RetryAfter)
		if _, err := giveUpAsLed(c, func(d uint32) bool { return d == 2 || d == 3 }); err != nil {
			t.Fatal(err)
		}
		c.untilActive()
		if n := len(c.reps[c.primary(pg0)].UnfoundChunks(pg0, 4, nil)); n != 0 {
			t.Errorf("written before as %d: %d chunks are named unfound", was, n)
		}
		if st, b := readBlock(c, bad); st != StatusOK || b[0] != was {
			t.Errorf("written before as %d: the chunk reads as status %v, byte %v", was, st, b[:min(1, len(b))])
		}
	}
}

// The report names a disk only for an answer past a lost record, and none once peering decided: a disk that answered soundly,
// while the peering waits on another interval's members, must not count as one that can say nothing.
func TestOnlyALostAnswerIsReportedLost(t *testing.T) {
	pr := &peering{replies: []peerReply{{disk: 4, lost: true}, {disk: 1}, {disk: 2, lost: true}}}
	if ds := pr.lost(); !slices.Equal(ds, []uint32{2, 4}) {
		t.Errorf("the peering reports %v lost; want 2 and 4", ds)
	}
	pr.decided = true
	if ds := pr.lost(); ds != nil {
		t.Errorf("a decided peering reports %v lost", ds)
	}
}
