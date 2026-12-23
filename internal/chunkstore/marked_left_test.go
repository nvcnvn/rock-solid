package chunkstore

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// leftBesidePersist is the store of leftAfterMarker, whose PG leaves the disk while decision 3's records are in flight:
// the drop is asked for at once, and again after each step until it is taken. It returns how often the store refused it,
// what the disk reports before decision 6, which keeps X, and after that and a restart, and X and Y.
func leftBesidePersist(t *testing.T, plant bool) (waited int, before, after ChunkPeer, x, y uint64) {
	t.Helper()
	h := newHarness(t, testConfig())
	h.s.plant.leftDropBesidePersist = plant
	z := chunk(2)
	h.persist(0, 1, 2, nil)
	x = h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x11))
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 2)
	h.settle()
	y = h.s.Newest(testPool, z)
	id := h.persist(0, 1, 3, nil)
	for {
		err := h.s.DropLeft(&h.ctx, testPool, z, &h.out)
		h.take()
		if err == nil {
			break
		}
		if !errors.Is(err, ErrUnresolved) || waited == 100 {
			t.Fatalf("the drop asked for %d times: %v", waited+1, err)
		}
		waited++
		h.step()
	}
	h.inv.Off(invReplay)
	h.sync(id)
	before = leftDropPeer(t, h, 0, 1, z)
	var list []ChunkVersion
	if !leftOff(&before, x) {
		list = []ChunkVersion{{Chunk: z, Version: x}}
	}
	h.sync(h.persist(0, 1, 6, list))
	restart(h)
	return waited, before, leftDropPeer(t, h, 0, 1, z), x, y
}

// A PG that leaves the disk while the store logs a decision of it leaves nothing the decision kept to come back: the drop
// waits for the records, and the disk answers its next peering with the write.
func TestALeftDropWaitsForTheDecisionInFlight(t *testing.T) {
	t.Parallel()
	if waited, before, after, x, y := leftBesidePersist(t, false); waited == 0 || before.Whole != y || !after.Listed || after.Kept != x {
		t.Fatalf("after %d waits, back in the PG the disk reports %+v, after a decision keeping X %#x and a restart %+v; Y is %#x", waited, before, x, after, y)
	}
}

func TestLeftDropBesidePersistRevivesTheDroppedWrite(t *testing.T) {
	t.Parallel()
	if waited, before, after, x, y := leftBesidePersist(t, true); waited != 0 || before.Whole != x || after.Listed || after.Whole != y {
		t.Fatalf("leftDropBesidePersist: %d waits, before %+v, after %+v; X %#x, Y %#x", waited, before, after, x, y)
	}
}

// A decision of another PG in flight says nothing of what this PG's marker keeps, and holds up no drop.
func TestALeftDropWaitsForNoOtherPGsDecision(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	z := chunk(2)
	pg := core.PGIndexOf(z.Hash(), 2)
	h.sync(h.persist(pg, 2, 2, nil))
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 2)
	h.settle()
	id := h.persist(1-pg, 2, 2, nil)
	if h.s.Persisting() != 1 {
		t.Fatal("the shape needs the other PG's decision in flight")
	}
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatalf("the drop beside another PG's decision: %v", err)
	}
	h.take()
	h.sync(id)
	if left := chunksOf(h.s.Unsettled(nil)); slices.Contains(left, z) {
		t.Fatalf("still gated after the drop: %v", left)
	}
	h.holds()
}

// Disk 1's device stalls with the records of its decision, which keeps W, in flight; the PG moves to disks 2 and 3, which
// drop W, recover, and leave disk 1 unnamed, and then the device goes on. Back in the PG and restarted, disk 1 brings W
// back to no read and no disk. Unstalled the decision is durable before the PG leaves; cut, the others wait out disk 1's lease.
func TestAPGThatLeavesWithTheDecisionInFlightLeavesTheWriteDropped(t *testing.T) {
	t.Parallel()
	for _, x := range []struct{ stall, cut bool }{{}, {stall: true}, {cut: true}, {stall: true, cut: true}} {
		c := newRCluster(t, rtable(1, 2))
		ch := chunkIn(pg0, 1, 0)
		decidedKeepingW(t, c, ch, 3)
		c.s.Node(0).Disk(0).Hang(x.stall)
		c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})), false)
		c.s.Partition(0, 1, x.cut)
		if !x.stall {
			c.runFor(50_000)
		}
		if n := c.reps[0].Store().Persisting(); (n > 0) != x.stall {
			t.Fatalf("%+v: %d decisions in flight as the PG leaves", x, n)
		}
		start := c.s.Time()
		c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 3})), false)
		for {
			n := c.next(func(*Table) {})
			if _, e := n.entry(pg0); !e.Names(1) {
				c.publish(n, false)
				break
			}
			if c.s.Time()-start > 20_000_000 {
				t.Fatalf("%+v: the PG still names disk 1", x)
			}
			c.runFor(1_000)
		}
		c.runFor(1_000)
		c.s.Node(0).Disk(0).Hang(false)
		c.runFor(1_000_000)
		if g := c.reps[0].Store().Unsettled(nil); len(g) != 0 {
			t.Errorf("%+v: disk 1 still holds %d chunks gated a second after its device went on", x, len(g))
		}
		c.s.Heal(0, 1)
		c.s.Heal(0, 2)
		if !staysDropped(t, c, ch, false) {
			t.Errorf("%+v: the dropped write came back", x)
		}
	}
}

// decidedKeepingW writes blocks of X on disks 1 to 3 and W, on block 1, on disks 1 and 2 alone, and returns once disk 1
// has decided an interval without disk 3 that keeps W.
func decidedKeepingW(t *testing.T, c *rcluster, ch core.ChunkID, blocks int) {
	t.Helper()
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, blocks*core.BlockSize)))
	c.settle()
	x := c.newest(0, ch)
	c.s.Partition(0, 2, true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	if w := c.newest(0, ch); w == x || c.newest(1, ch) != w || c.newest(2, ch) != x {
		t.Fatal("the shape needs W on disks 1 and 2 alone")
	}
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})), false)
	for range 100_000 {
		if i := c.reps[0].lead(pg0); i >= 0 && c.reps[0].leads[i].peer != nil && c.reps[0].leads[i].peer.decided {
			return
		}
		c.step()
	}
	t.Fatal("disk 1 decided nothing")
}

// markerTrace is #426's run kept for the spec: disk 1's decision keeps W and never activates, the others drop W with disk
// 1 down, or with left once the PG left it, and disk 1 leads again, restarts and leads on. With stall disk 1's device
// holds the decision's records until the others are done.
func markerTrace(t *testing.T, left, stall bool, set func(*plants)) *rcluster {
	t.Helper()
	c := newRCluster(t, rtable(1, 2))
	c.planted = true
	set(&c.storePlants)
	for n := range c.reps {
		set(&c.reps[n].Store().plant)
	}
	c.conformBegin()
	ch := chunkIn(pg0, 1, 0)
	decidedKeepingW(t, c, ch, 2)
	c.s.Node(0).Disk(0).Hang(stall)
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})), false)
	c.s.Partition(0, 1, true)
	c.runFor(1_000)
	hand := func(ms ...Member) {
		n := c.next(members(ms...))
		c.noteTable(&n)
		c.hand(n, 1, 2)
	}
	if left {
		hand(Member{Disk: 2}, Member{Disk: 3}, Member{Disk: 1, Mark: MarkDown, Leaving: true})
		c.runFor(6_000_000)
		hand(Member{Disk: 2}, Member{Disk: 3})
		c.runFor(1_000_000)
		c.publish(c.next(func(*Table) {}), false)
		c.runFor(1_000_000)
	} else {
		hand(down1()...)
		c.runFor(6_000_000)
	}
	if n := c.reps[0].Store().Persisting(); (n > 0) != stall {
		t.Fatalf("stall %v: %d decisions in flight once the others are done", stall, n)
	}
	if stall {
		c.s.Node(0).Disk(0).Hang(false)
		c.runFor(1_000_000)
	}
	c.s.Heal(0, 1)
	c.s.Heal(0, 2)
	c.publish(c.next(ledBy(1)), true)
	c.runFor(1_000_000)
	c.s.CrashRandom(0)
	c.s.Restart(0)
	for _, first := range []uint32{1, 2} {
		c.publish(c.next(ledBy(first)), true)
		c.runFor(1_000_000)
	}
	return c
}

// Under CONFORM_PLANTS naming a plant its run's trace is kept too, for the spec to reject.
func TestConformScriptedMarker(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		plant       string
		left, stall bool
		set         func(*plants)
	}{
		{"imageOverMarker", false, false, func(p *plants) { p.imageOverMarker = true }},
		{"leftOverMarker", true, false, func(p *plants) { p.leftOverMarker = true }},
		{"leftDropBesidePersist", true, true, func(p *plants) { p.leftDropBesidePersist = true }},
	} {
		conformWrite(t, "scripted-"+x.plant+"-base", markerTrace(t, x.left, x.stall, func(*plants) {}))
		if slices.Contains(strings.Fields(os.Getenv("CONFORM_PLANTS")), x.plant) {
			conformWrite(t, "scripted-"+x.plant, markerTrace(t, x.left, x.stall, x.set))
		}
	}
}
