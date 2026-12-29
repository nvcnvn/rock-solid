package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// handOver is handUp without the wait for the PG to serve.
func (c *rcluster) handOver(edit func(t *Table)) {
	t := c.next(edit)
	c.noteTable(&t)
	var up []int
	for d := range c.reps {
		if c.s.Node(uint32(d)).Up() {
			up = append(up, d)
		}
	}
	c.hand(t, up...)
	c.runFor(5_000_000)
}

// heldGiveUp gives pg0 up as the leader allows it by its primary's report, with the disks of gone declared lost, and has it peer again.
func (c *rcluster) heldGiveUp(gone ...uint32) error {
	c.t.Helper()
	_, e := c.table.entry(pg0)
	lead, ok := c.reps[c.primary(pg0)].Lead(pg0, e.Interval)
	if !ok {
		c.t.Fatalf("the primary does not lead interval %d", e.Interval)
	}
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return slices.Contains(gone, d) }, &lead)
	if err != nil {
		return err
	}
	c.handUp(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	})
	return nil
}

// A placement group waits for a disk that can say whether a punch in doubt after a metadata restore was answered, and that disk is gone for good. The leader
// refuses a give-up while it may return, takes one once it is declared lost, and the group serves again. Planted, the primary does
// not report the wait, and no give-up ends it.
func TestAGroupHeldAfterARestoreServesOnceItsLostDiskIsGivenUp(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c, ch, _ := orderedBefore(t, 2, 1, PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false, nil)
		c.runFor(100_000)
		if c.s.CrashRandom(0); !c.s.Node(0).Up() {
			c.s.Restart(0)
		}
		c.runFor(1_000_000)
		c.reps[0].plant.heldForEver = planted
		c.handOver(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			mark(t, pg0, 2, MarkDown)
		})
		if err := c.heldGiveUp(); !errors.Is(err, ErrGiveUpCandidate) {
			t.Fatalf("planted %v: a give-up while disk 2 may return ends with %v", planted, err)
		}
		err := c.heldGiveUp(2)
		if planted {
			if !errors.Is(err, ErrNothingLost) {
				t.Errorf("a give-up of an unreported wait ends with %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("disk 2 is declared lost, and the give-up ends with %v", err)
		}
		c.readNow(pg0, ch, 0, core.BlockSize)
	}
}

// Of three copies on machines that stood still, disk 1 ordered the punch, disk 2 logged it and disk 3 lacks it. Disk 1 is away and given up: disk 3 says the
// punch was answered to nobody, and the chunk is kept. Disk 1 comes back with the punch in its log, and frees it nowhere.
func TestADiskBackAfterItsGiveUpFreesNoChunkByAPunchInDoubt(t *testing.T) {
	t.Parallel()
	c, ch, _ := orderedBefore(t, 3, 1, PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false, nil)
	c.runFor(100_000)
	punched := c.newest(0, ch)
	c.s.CrashFor(0, awayFor)
	c.back(2)
	c.s.CrashFor(0, awayFor)
	c.handOver(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		mark(t, pg0, 1, MarkDown)
	})
	_, e := c.table.entry(pg0)
	if got := c.reps[1].PeeringHeld(pg0, e.Interval); !slices.Equal(got, []uint32{1}) {
		t.Fatalf("the peering waits for %v, want disk 1", got)
	}
	if err := c.heldGiveUp(1); err != nil {
		t.Fatalf("the give-up ends with %v", err)
	}
	if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != 0x11 {
		t.Fatalf("the chunk disk 3 kept reads %#x", got[0])
	}
	c.back(0)
	if got := c.newest(0, ch); got != punched {
		t.Fatalf("disk 1 came back with %#x, not with the punch %#x", got, punched)
	}
	c.handUp(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		mark(t, pg0, 1, MarkUp)
	})
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); got[0] != 0x11 {
			t.Errorf("disk %d holds %#x", d+1, got[0])
		}
	}
}

// The disk that lacks the punch has left the group and may return. A give-up the leader takes then, from a report that the other two
// cannot say what the group keeps, still waits for it, and its word keeps the chunk.
func TestAGiveUpOfAGroupInDoubtHearsADiskThatLeft(t *testing.T) {
	t.Parallel()
	c, ch, _ := orderedBefore(t, 3, 1, PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false, nil)
	c.runFor(100_000)
	if c.s.CrashRandom(0); !c.s.Node(0).Up() {
		c.s.Restart(0)
	}
	c.runFor(1_000_000)
	for _, ms := range [][]Member{{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: MarkDown}}, {{Disk: 1}, {Disk: 2}}} {
		c.handOver(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			_, e = t.entry(pg0)
			e.Members = ms
		})
	}
	_, e := c.table.entry(pg0)
	lead, _ := c.reps[0].Lead(pg0, e.Interval)
	g, err := CheckGiveUp(pg0, e, func(uint32) bool { return false }, &lead)
	if err != nil {
		t.Fatalf("the give-up ends with %v, the primary reports %+v", err, lead)
	}
	c.handOver(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		_, e = t.entry(pg0)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	})
	if c.active() {
		t.Fatal("the group serves before disk 3 answered")
	}
	c.back(2)
	c.untilActive()
	if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != 0x11 {
		t.Errorf("the chunk reads %#x", got[0])
	}
}
