package chunkstore

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// giveUpWindowRun is a PG on disks 1, 2 and 3 at min_live 2 with a write of 7s acknowledged on all three. Disk 1 misses interval 2,
// whose members 2 and 3 are lost for good; interval 3 is stopped on the members after, and is given up as the leader allows.
func giveUpWindowRun(t *testing.T, after []Member, plant func(*replicaPlants)) (*rcluster, core.ChunkID) {
	t.Helper()
	tbl := rtable(2, 2)
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 4}, {Disk: 5}}
	c := newRCluster(t, tbl)
	if plant != nil {
		plantAll(c, plant)
	}
	ch := chunkIn(pg0, 2, 0)
	heldReplyWrite(c, ch, 7)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}
	}), true)
	c.runFor(3 * RetryAfter)
	for _, gone := range []uint32{1, 2} {
		for _, n := range []uint32{0, 3, 4} {
			c.s.Partition(n, gone, false)
		}
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = after
	}), false)
	c.runFor(10 * RetryAfter)
	_, e := c.table.entry(pg0)
	if e.Activated != 2 || c.pgActive(&c.table.Pools[0], 0) {
		t.Fatalf("interval 3 is not stopped: %+v", *e)
	}
	return c, ch
}

func giveUpWindow(c *rcluster) {
	c.t.Helper()
	_, e := c.table.entry(pg0)
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, nil)
	if err != nil {
		c.t.Fatalf("the leader refuses the give-up: %v", err)
	}
	k := e.Interval + 1
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	}), false)
}

func giveUpWindowMembers(c *rcluster, activate bool, ms ...Member) {
	c.t.Helper()
	_, e := c.table.entry(pg0)
	k := e.Interval + 1
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.Members = ms
	}), activate)
}

// disk1Off gives the PG up while disk 1, the one disk left that holds the write, is silent but still marked up, and marks it down
// before the interval after the give-up activates.
func disk1Off(c *rcluster) {
	c.s.Partition(0, 3, false)
	c.s.Partition(0, 4, false)
	giveUpWindow(c)
	c.runFor(10 * RetryAfter)
	giveUpWindowMembers(c, false, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 4}, Member{Disk: 5})
	c.runFor(30 * RetryAfter)
}

// The new disks must not go on without disk 1: once it is back, the write it held all along is read (#399).
func TestAGiveUpKeepsWhatADiskThatIsOffForAMomentHolds(t *testing.T) {
	t.Parallel()
	for _, off := range []bool{false, true} {
		c, ch := giveUpWindowRun(t, []Member{{Disk: 1}, {Disk: 4}, {Disk: 5}}, nil)
		if off {
			disk1Off(c)
			if c.pgActive(&c.table.Pools[0], 0) {
				t.Error("the new disks go on without the disk left that holds the write")
			}
			_, e := c.table.entry(pg0)
			if waits, _, _ := c.reps[3].PeeringWaits(pg0, e.Interval, nil); !slices.Equal(waits, []uint32{1}) || !c.reps[3].HearsDisksLeft(pg0) {
				t.Errorf("the primary names disks %v as those it waits for", waits)
			}
			c.s.Heal(0, 3)
			c.s.Heal(0, 4)
			c.runFor(10 * RetryAfter)
			giveUpWindowMembers(c, true, Member{Disk: 1}, Member{Disk: 4}, Member{Disk: 5})
		} else {
			giveUpWindow(c)
		}
		c.runFor(30 * RetryAfter)
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
			t.Errorf("off %v: the write reads as status %v, %v; disk 1 now %+v", off, st, b[:min(1, len(b))], c.listed(0, ch))
		}
	}
}

// With giveUpSkipsSilent the new disks go on with every chunk at version 0: the write reads as zeros with status OK, and disk 1
// loses its copy once it is back.
func TestPlantedGiveUpSkipsASilentDisk(t *testing.T) {
	t.Parallel()
	c, ch := giveUpWindowRun(t, []Member{{Disk: 1}, {Disk: 4}, {Disk: 5}}, func(p *replicaPlants) { p.giveUpSkipsSilent = true })
	disk1Off(c)
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 0 {
		t.Errorf("the write reads as status %v, %v; the bug reads zeros", st, b[:min(1, len(b))])
	}
}

// Disk 1 is lost for good too while the PG waits for it. The leader refuses a second give-up until it is declared so, naming the
// disks waited for, and then takes one whose list leaves it out: the PG goes on.
func TestAGivenUpPGWhoseDiskLeftIsLostIsGivenUpAgain(t *testing.T) {
	t.Parallel()
	c, ch := giveUpWindowRun(t, []Member{{Disk: 4}, {Disk: 5}}, nil)
	c.s.Partition(0, 3, false)
	c.s.Partition(0, 4, false)
	giveUpWindow(c)
	c.runFor(30 * RetryAfter)
	if c.pgActive(&c.table.Pools[0], 0) {
		t.Fatal("the PG goes on without disk 1, which the table names")
	}
	_, e := c.table.entry(pg0)
	if _, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, nil); !errors.Is(err, ErrNothingLost) || !strings.Contains(err.Error(), "[1 4 5]") {
		t.Errorf("with disk 1 not declared lost, the give-up answers %v", err)
	}
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d <= 3 }, nil)
	if err != nil || !slices.Equal(g.Hear, []uint32{4, 5}) {
		t.Fatalf("with disk 1 lost, the give-up answers %+v, %v", g, err)
	}
	k := e.Interval + 1
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	}), true)
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 0 {
		t.Errorf("the write every copy of which is lost reads as %v, %v", st, b[:min(1, len(b))])
	}
}

// A give-up of a stopped PG lists each disk its entry names, whatever its mark, but those gone.
func TestAGiveUpListsEveryDiskLeft(t *testing.T) {
	t.Parallel()
	e := &PGEntry{Interval: 9, Activated: 7, Members: []Member{{Disk: 4}, {Disk: 5}}, Left: []uint32{1, 6, 8},
		Past: []PastInterval{{Interval: 7, MinLive: 1, Members: []Member{{Disk: 3, Mark: MarkDown}, {Disk: 2}}}, {Interval: 8, MinLive: 1, Members: []Member{{Disk: 7, Mark: MarkMaint}, {Disk: 5}}}}}
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 6 }, nil)
	if err != nil || !g.All || !slices.Equal(g.Hear, []uint32{1, 3, 4, 5, 7, 8}) {
		t.Fatalf("the give-up answers %+v, %v", g, err)
	}
}

// The wait after a give-up of interval 3 ends once each disk left answered, lost or not, or a disk that vouches persisted a later
// decision, never by one that answers lost: the keep rule takes no list from it.
func TestTheWaitForTheDisksLeft(t *testing.T) {
	t.Parallel()
	e := &PGEntry{Interval: 5, Activated: 2, Members: []Member{{Disk: 1, Mark: MarkDown}, {Disk: 4}, {Disk: 5}}, GiveUps: []GiveUp{{Interval: 3, All: true, Hear: []uint32{1, 4, 5}}}}
	newer := *e
	newer.GiveUps = append(newer.GiveUps, GiveUp{Interval: 4, All: true, Hear: []uint32{4, 5}})
	recorded := *e
	recorded.Activated = 4
	at := func(disk, decided uint32, lost bool) peerReply {
		return peerReply{disk: disk, decided: decided, lost: lost}
	}
	for _, tc := range []struct {
		name    string
		e       *PGEntry
		replies []peerReply
		heard   bool
	}{
		{"disk 1 silent", e, []peerReply{at(4, 3, false), at(5, 0, false)}, false},
		{"every disk", e, []peerReply{at(4, 0, false), at(5, 0, false), at(1, 1, false)}, true},
		{"disk 1 answers lost", e, []peerReply{at(4, 0, false), at(5, 0, false), at(1, 1, true)}, true},
		{"disk 4 persisted 4", e, []peerReply{at(4, 4, false), at(5, 0, false)}, true},
		{"disk 4 persisted 4 and answers lost", e, []peerReply{at(4, 4, true), at(5, 0, false)}, false},
		{"disk 4 persisted 4, given up since", &newer, []peerReply{at(4, 4, false)}, false},
		{"disk 1 lost and given up", &newer, []peerReply{at(4, 4, false), at(5, 0, false)}, true},
		{"4 recorded as activated", &recorded, []peerReply{at(4, 0, false)}, true},
	} {
		if r := (Replica{}); r.heardLeft(tc.e, tc.replies) != tc.heard {
			t.Errorf("%s: heard %v", tc.name, !tc.heard)
		}
	}
}

// The window of TestAGiveUpKeepsWhatADiskThatIsOffForAMomentHolds with nothing given up: disk 1 is silent but marked up in an
// interval with new disks, and marked down in the next. Peering must wait for it, and reads it once it is back.
func TestWithoutAGiveUpPeeringWaitsForTheDiskThatIsOff(t *testing.T) {
	t.Parallel()
	for _, listed := range []bool{false, true} {
		tbl := rtable(2, 2)
		tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 4}, {Disk: 5}}
		c := newRCluster(t, tbl)
		ch := chunkIn(pg0, 2, 0)
		heldReplyWrite(c, ch, 7)
		if listed {
			// Disks 4 and 5 persist their lists of interval 2, and the primary's activation reaches no table.
			c.drop = func(_ int, a *core.Action) bool {
				return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersistAck
			}
		} else {
			c.s.Partition(0, 3, false)
			c.s.Partition(0, 4, false)
		}
		giveUpWindowMembers(c, false, Member{Disk: 1}, Member{Disk: 4}, Member{Disk: 5})
		c.runFor(10 * RetryAfter)
		c.drop = nil
		c.s.Partition(0, 3, false)
		c.s.Partition(0, 4, false)
		for _, gone := range []uint32{1, 2} {
			for _, n := range []uint32{0, 3, 4} {
				c.s.Partition(n, gone, false)
			}
		}
		giveUpWindowMembers(c, false, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 4}, Member{Disk: 5})
		c.runFor(30 * RetryAfter)
		if c.pgActive(&c.table.Pools[0], 0) {
			if st, b := readBlock(c, ch); st == StatusOK && b[0] != 7 {
				t.Errorf("listed %v: with disk 1 off the write reads as OK, byte %d", listed, b[0])
			}
		}
		c.s.Heal(0, 3)
		c.s.Heal(0, 4)
		giveUpWindowMembers(c, true, Member{Disk: 1}, Member{Disk: 4}, Member{Disk: 5})
		c.runFor(30 * RetryAfter)
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
			t.Errorf("listed %v: with disk 1 back the write reads as %v, %v", listed, st, b[:min(1, len(b))])
		}
	}
}

// The primary changes once the interval after a give-up activated but no table says so: a new disk leads, or disk 1 leads
// and goes off. The new disks then list the chunk: unfound, not zeros.
func TestAGiveUpWhosePrimaryChangesKeepsTheWrite(t *testing.T) {
	t.Parallel()
	for _, ms := range [][]Member{{{Disk: 1}, {Disk: 4}, {Disk: 5}}, {{Disk: 4}, {Disk: 1}, {Disk: 5}}} {
		c, ch := giveUpWindowRun(t, ms, nil)
		c.drop = func(_ int, a *core.Action) bool {
			return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRead
		}
		giveUpWindow(c)
		for i := 0; !c.pgActive(&c.table.Pools[0], 0); i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("interval 4 never activated")
			}
		}
		lead := ms[0].Disk
		c.activations = nil
		c.s.Partition(0, 3, false)
		c.s.Partition(0, 4, false)
		c.drop = nil
		giveUpWindowMembers(c, false, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 4}, Member{Disk: 5})
		c.runFor(30 * RetryAfter)
		if c.pgActive(&c.table.Pools[0], 0) {
			if st, b := readBlock(c, ch); st == StatusOK && b[0] != 7 {
				t.Errorf("lead %d: with disk 1 off the write reads as OK, byte %d", lead, b[0])
			}
		}
		c.s.Heal(0, 3)
		c.s.Heal(0, 4)
		giveUpWindowMembers(c, true, Member{Disk: 4}, Member{Disk: 1}, Member{Disk: 5})
		c.runFor(30 * RetryAfter)
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
			t.Errorf("lead %d: with disk 1 back the write reads as %v, %v", lead, st, b[:min(1, len(b))])
		}
	}
}

// Given up again at once, the leader refuses: the interval after the give-up is not stopped.
func TestASecondGiveUpAtOnceIsRefused(t *testing.T) {
	t.Parallel()
	c, ch := giveUpWindowRun(t, []Member{{Disk: 1}, {Disk: 4}, {Disk: 5}}, nil)
	giveUpWindow(c)
	_, e := c.table.entry(pg0)
	_, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, nil)
	if err == nil {
		t.Error("the leader takes a second give-up of an interval that is not stopped")
	}
	c.runFor(30 * RetryAfter)
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
		t.Errorf("the write reads as %v, %v", st, b[:min(1, len(b))])
	}
}

// Interval 3 activated and an unfound chunk it left was given up; then every member of 3 is lost for good. Peering of 4 needs
// one of them (peersFrom), so the PG is stopped and an operator can give it up.
func TestAPGWhoseMembersGoAfterAGiveUpOfUnfoundChunksIsStopped(t *testing.T) {
	t.Parallel()
	e := &PGEntry{Interval: 4, Activated: 3, Members: []Member{{Disk: 4}, {Disk: 5}},
		Past:    []PastInterval{{Interval: 3, MinLive: 1, Members: []Member{{Disk: 1}, {Disk: 2}}}},
		GiveUps: []GiveUp{{Interval: 3, Drop: true}}}
	if g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d < 3 }, nil); err != nil || !g.All || g.Drop {
		t.Fatalf("the give-up answers %+v, %v", g, err)
	}
}

// Disk 1 left the group by an operator's edit while it was off, and is back when the give-up is made: the table still names it.
func TestAGiveUpKeepsWhatADiskThatLeftHolds(t *testing.T) {
	t.Parallel()
	c, ch := giveUpWindowRun(t, []Member{{Disk: 4}, {Disk: 5}}, nil)
	giveUpWindow(c)
	c.runFor(30 * RetryAfter)
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
		t.Errorf("the acknowledged write disk 1 holds reads as status %v, %v", st, b[:min(1, len(b))])
	}
}

// Every member restarts past a lost record right after a give-up of an unfound chunk, or with nothing given up: nobody left can
// say what the PG keeps. Peering must not guess.
func TestAllMembersPastALostRecordAfterAGiveUpOfUnfoundChunks(t *testing.T) {
	t.Parallel()
	for _, given := range []bool{true, false} {
		c := newRCluster(t, rtable(1, 2))
		bad, ch, x := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1), chunkIn(pg0, 1, 2)
		heldReplyWrite(c, bad, 9)
		heldReplyWrite(c, ch, 7)
		for d := range 3 {
			e, ok := c.reps[d].Store().Index().Lookup(testPool, bad, 0)
			if !ok || e.Header == 0 {
				t.Fatal("no record")
			}
			disklogtest.RotHeader(c.s.Node(uint32(d)).Disk(0), e.Header, 24, 0x10)
			c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(d))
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
			if st, b := readBlock(c, ch); st == StatusOK && b[0] != 7 {
				t.Errorf("given %v: an acknowledged write nobody gave up reads as OK, byte %d", given, b[0])
			}
		}
	}
}
