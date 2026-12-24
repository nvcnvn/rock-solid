package chunkstore

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// heldReplyCluster is a PG on disks 1, 2 and 3 at min_live 2, with a block of 7s written on all three.
func heldReplyCluster(t *testing.T, plant func(p *replicaPlants)) (c *rcluster, ch, other core.ChunkID) {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 3
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	c = newRCluster(t, tbl)
	c.cut(twoAPage) // a primary asks for no second page while disk 1, cut off, owes its first
	if plant != nil {
		plantAll(c, plant)
	}
	c.conformBegin()
	ch, other = chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	heldReplyWrite(c, ch, 7)
	return c, ch, other
}

func heldReplyWrite(c *rcluster, ch core.ChunkID, fill byte) {
	c.t.Helper()
	id := c.write(pg0, ch, 0, slices.Repeat([]byte{fill}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of %ds answered %+v", fill, rp)
	}
	c.settle()
}

// heldReplyTable moves the PG to interval k with members.
func heldReplyTable(c *rcluster, k uint32, settle bool, members ...Member) {
	c.publish(c.next(func(tbl *Table) {
		setInterval(tbl, pg0, k)
		_, e := tbl.entry(pg0)
		e.Members = members
	}), settle)
}

func heldReplyInterval(c *rcluster, k uint32, members ...Member) {
	c.t.Helper()
	heldReplyTable(c, k, true, members...)
	if !c.active() {
		c.t.Fatalf("interval %d did not activate", k)
	}
	c.runFor(3 * RetryAfter)
}

// heldReplyHeard runs the cluster until disk 3, peering, holds disk 2's answer.
func heldReplyHeard(c *rcluster) {
	c.t.Helper()
	for n := 0; ; n++ {
		if i := c.reps[2].lead(pg0); i >= 0 && c.reps[2].leads[i].peer != nil && slices.ContainsFunc(c.reps[2].leads[i].peer.replies, func(p peerReply) bool { return p.disk == 2 }) {
			return
		}
		if n > 1_000_000 || !c.step() {
			c.t.Fatal("disk 3 never heard disk 2")
		}
	}
}

// heldReplyLose restarts disk 2 past the record of the write its map holds of ch, whose header rots.
func heldReplyLose(c *rcluster, ch core.ChunkID) {
	c.t.Helper()
	e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		c.t.Fatal("disk 2 maps no record of the block")
	}
	held := c.listed(1, ch).Whole
	disklogtest.RotHeader(c.s.Node(1).Disk(0), e.Header, 24, 0x10)
	c.s.Crash(1, func(int, int, core.LBA) bool { return false })
	c.s.Restart(1)
	c.runFor(RetryAfter)
	if got := c.listed(1, ch).Whole; got >= held {
		c.t.Fatalf("disk 2 holds version %#x after its record rotted, as before", got)
	}
}

// acked is an error unless the block reads the acknowledged 8s.
func (c *rcluster) acked(ch core.ChunkID, when string) error {
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 8 {
		return fmt.Errorf("%s, the block reads status %v byte %d; want the 8s acknowledged", when, st, b[:min(1, len(b))])
	}
	return nil
}

// staleAnswer has disk 3, down for the write of 8s, lead interval 3 and take disk 2's answer to its peering, which holds
// that write whole, while disk 1's is cut off. Before disk 1's comes, disk 2 restarts past the write's record. The interval
// disk 2 asks for as it restarts is not granted: disk 3 leads the next interval too, and disk 2 the one after.
func staleAnswer(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error) {
	c, ch, other := heldReplyCluster(t, plant)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 8)
	if !last {
		heldReplyWrite(c, other, 9)
	}
	c.s.Partition(0, 2, false)
	heldReplyTable(c, 3, false, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	heldReplyHeard(c)
	heldReplyLose(c, ch)
	c.s.Heal(0, 2)
	c.runFor(4 * RetryAfter)
	heldReplyInterval(c, 4, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	if err := c.acked(ch, "disk 3 leading interval 4"); err != nil {
		return c, err
	}
	heldReplyInterval(c, 5, Member{Disk: 2}, Member{Disk: 3}, Member{Disk: 1})
	if err := c.acked(ch, "disk 2 leading interval 5"); err != nil {
		return c, err
	}
	for d := range 3 {
		if b := c.diskBlock(d, ch, 0)[0]; b != 8 {
			return c, fmt.Errorf("disk %d holds %#x whole with byte %d", d+1, c.listed(d, ch).Whole, b)
		}
	}
	return c, nil
}

// laterWrite restarts disk 2 past the record of the acknowledged 8s and, before its ask for the next interval is granted,
// has the chunk's next write, of another block, reach it in the same interval.
func laterWrite(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error) {
	c, ch, other := heldReplyCluster(t, plant)
	heldReplyWrite(c, ch, 8)
	if !last {
		heldReplyWrite(c, other, 9)
	}
	heldReplyLose(c, ch)
	c.write(pg0, ch, core.BlockSize, slices.Repeat([]byte{5}, core.BlockSize))
	c.runFor(3 * RetryAfter)
	heldReplyInterval(c, 2, Member{Disk: 2}, Member{Disk: 1}, Member{Disk: 3})
	return c, c.acked(ch, "disk 2 leading interval 2")
}

// lostSource has disk 3, down for the acknowledged 8s, lead interval 3 and list the chunk. Disk 2 answered holding them
// whole and persisted its list, then restarts past their record: it is the one member disk 3 reaches, and maps the 7s.
func lostSource(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error) {
	c, ch, other := heldReplyCluster(t, plant)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 8)
	if !last {
		heldReplyWrite(c, other, 9)
	}
	heldReplyTable(c, 3, false, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	for i := -1; i < 0 || !c.reps[2].leads[i].active; i = c.reps[2].lead(pg0) {
		if !c.step() {
			t.Fatal("interval 3 never activated")
		}
	}
	if c.listed(2, ch).ListedIn == 0 {
		t.Fatal("disk 3 lists nothing as the interval activates")
	}
	c.s.Partition(0, 2, false)
	heldReplyLose(c, ch)
	c.runFor(3 * RetryAfter)
	c.s.Heal(0, 2)
	heldReplyInterval(c, 4, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	return c, c.acked(ch, "disk 3 leading interval 4")
}

// gapSource is lostSource with a later write of the chunk, of another block, above the lost record: disk 2 holds the version
// disk 3 recovers, without the 8s under it.
func gapSource(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error) {
	c, ch, other := heldReplyCluster(t, plant)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 8)
	e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		t.Fatal("disk 2 maps no record of the 8s")
	}
	c.until(c.write(pg0, ch, 4*core.BlockSize, slices.Repeat([]byte{9}, core.BlockSize)))
	c.settle()
	if !last {
		heldReplyWrite(c, other, 9)
	}
	c.reps[2].plant.noRecovery = true
	heldReplyInterval(c, 3, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	c.s.Partition(0, 2, false)
	disklogtest.RotHeader(c.s.Node(1).Disk(0), e.Header, 24, 0x10)
	c.s.Crash(1, func(int, int, core.LBA) bool { return false })
	c.s.Restart(1)
	c.runFor(RetryAfter)
	c.reps[2].plant.noRecovery = false
	c.runFor(3 * RetryAfter)
	c.s.Heal(0, 2)
	heldReplyInterval(c, 4, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	return c, c.acked(ch, "disk 3 leading interval 4")
}

// listInFlight rebuilds disk 2's index past the record of the acknowledged 8s while its list of interval 2 is on its way to
// the disk: the list becomes durable in a run that did not answer the peering, and the chunk's next write reaches disk 2.
func listInFlight(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error) {
	c, ch, other := heldReplyCluster(t, plant)
	heldReplyWrite(c, ch, 8)
	if !last {
		heldReplyWrite(c, other, 9)
	}
	e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		t.Fatal("disk 2 maps no record of the 8s")
	}
	heldReplyTable(c, 2, false, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	for len(c.reps[1].persists) == 0 {
		if !c.step() {
			t.Fatal("disk 2 was handed no list")
		}
	}
	disklogtest.RotHeader(c.s.Node(1).Disk(0), e.Header, 24, 0x10)
	c.rebuildIndex(1)
	c.runFor(RetryAfter)
	c.write(pg0, ch, core.BlockSize, slices.Repeat([]byte{5}, core.BlockSize))
	c.runFor(4 * RetryAfter)
	heldReplyInterval(c, 3, Member{Disk: 2}, Member{Disk: 1}, Member{Disk: 3})
	return c, c.acked(ch, "disk 2 leading interval 3")
}

type heldReplyRun func(t *testing.T, last bool, plant func(p *replicaPlants)) (*rcluster, error)

// eachWithout runs run with the lost record at the log's tail and under a later one: it must pass, and fail in one of the
// two with the rule planted out.
func eachWithout(t *testing.T, run heldReplyRun, plant func(p *replicaPlants)) {
	t.Helper()
	caught := false
	for _, last := range []bool{false, true} {
		if _, err := run(t, last, nil); err != nil {
			t.Errorf("last %v: %v", last, err)
		}
		_, err := run(t, last, plant)
		caught = err != nil || caught
	}
	if !caught {
		t.Error("the acknowledged write survives without the rule")
	}
}

// Disk 2's answer is no longer true when the primary decides on it (#395).
func TestAMemberThatLostAWriteAfterItAnsweredPeeringIsNoSourceOfIt(t *testing.T) {
	eachWithout(t, staleAnswer, func(p *replicaPlants) { p.listPastRestart, p.sourceUnproven = true, true })
}

// Were it taken, disk 2 would hold the newest version without the one under it (#396).
func TestAMemberThatLostAWriteTakesNoLaterOneOfItsInterval(t *testing.T) {
	eachWithout(t, laterWrite, func(p *replicaPlants) { p.writePastRestart = true })
}

// Were it asked, disk 3 would hold the 7s as the version of the 8s.
func TestARecoverySourcePastALostRecordIsNone(t *testing.T) {
	eachWithout(t, lostSource, func(p *replicaPlants) { p.sourceUnproven = true })
}

// Its version is the one asked for, so only what its replay passed tells.
func TestARecoverySourceWithAGapUnderTheKeptVersionIsNone(t *testing.T) {
	eachWithout(t, gapSource, func(p *replicaPlants) { p.sourceOverGap = true })
}

// Were the list to count for the run after it, disk 2 would take a write above the one it lost.
func TestAListInFlightAcrossARebuildJoinsNothing(t *testing.T) {
	eachWithout(t, listInFlight, func(p *replicaPlants) { p.joinAcrossRebuild = true })
}

// The lists were made from the answers of the run before the rebuild: persisted after it, they would join disk 2 to intervals
// that count on versions it may have lost.
func TestListsWaitingForTheirPassEndWithARebuild(t *testing.T) {
	c, _, _ := heldReplyCluster(t, nil)
	r := c.reps[1]
	for id := range core.RequestID(3) {
		r.pager.lists = append(r.pager.lists, listParts{peer: r.addr(1), id: id + 1, pg: pg0, interval: 1})
	}
	c.rebuildIndex(1)
	if len(r.pager.lists) > 0 {
		t.Fatalf("%d lists wait past the rebuild", len(r.pager.lists))
	}
}

// Disk 2 persists each list again and again, as its acknowledgment is lost.
func TestAMemberJoinsAnIntervalOnce(t *testing.T) {
	c, _, _ := heldReplyCluster(t, nil)
	n := 0
	c.drop = func(d int, a *core.Action) bool {
		lost := d == 1 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersistAck
		if lost {
			n++
		}
		return lost
	}
	for k := uint32(2); k < 4; k++ {
		heldReplyTable(c, k, false, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
		c.runFor(20 * RetryAfter)
		if j := c.reps[1].joined; n < 4 || len(j) != 1 || !c.reps[1].mayJoin(pg0, k) || c.reps[1].mayJoin(pg0, k-1) {
			t.Fatalf("after %d acknowledgments lost, disk 2 joined %+v; want interval %d alone", n, j, k)
		}
	}
}

// Disk 2 rebuilds its index from its log, no process restarting, between its answer to peering and the list made from it:
// it refuses the list, so it must ask for the next interval itself, or the PG waits for ever.
func TestAMemberWhoseIndexIsRebuiltAfterItsAnswerAsksForTheNextInterval(t *testing.T) {
	c, ch, _ := heldReplyCluster(t, nil)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 8)
	c.s.Partition(0, 2, false)
	heldReplyTable(c, 3, false, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	heldReplyHeard(c)
	c.rebuildIndex(1)
	c.s.Heal(0, 2)
	c.runFor(4 * RetryAfter)
	if a := c.reps[1].asks; c.active() || len(a) != 1 || a[0].Interval != 3 {
		t.Fatalf("active %v, disk 2 asks %+v, want one ask for the interval after 3", c.active(), a)
	}
	heldReplyInterval(c, 4, Member{Disk: 3}, Member{Disk: 2}, Member{Disk: 1})
	if err := c.acked(ch, "disk 3 leading interval 4"); err != nil {
		t.Fatal(err)
	}
	if a := c.reps[1].asks; len(a) != 0 {
		t.Fatalf("disk 2 still asks %+v once interval 4 is active", a)
	}
}

// Disk 2 restarts in an interval decided but not yet active, or in an active one, and no message carries its ask: it asks
// again until a table has the next interval, whose members are the same, and that interval activates.
func TestARestartedMemberAsksUntilTheNextIntervalComes(t *testing.T) {
	members := []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	for _, decided := range []bool{true, false} {
		c, ch, _ := heldReplyCluster(t, nil)
		heldReplyWrite(c, ch, 8)
		if decided {
			c.drop = func(d int, a *core.Action) bool {
				return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersist
			}
			heldReplyTable(c, 2, false, members...)
			c.runFor(RetryAfter)
			if i := c.reps[0].lead(pg0); i < 0 || c.reps[0].leads[i].peer == nil || !c.reps[0].leads[i].peer.decided {
				t.Fatal("disk 1 has not decided interval 2")
			}
			c.drop = nil
		} else {
			heldReplyInterval(c, 2, members...)
		}
		c.s.Crash(1, func(int, int, core.LBA) bool { return false })
		c.s.Restart(1)
		n := len(c.asks)
		c.runFor(5 * RetryAfter)
		want := PGFields{Epoch: c.table.Epoch, PG: pg0, Interval: 2}
		if a := c.asks[n:]; len(a) < 3 || slices.ContainsFunc(a, func(f PGFields) bool { return f != want }) || decided && c.active() {
			t.Fatalf("decided %v: asks %+v, active %v; want %+v again and again", decided, a, c.active(), want)
		}
		heldReplyInterval(c, 3, members...)
		n = len(c.asks)
		c.runFor(3 * RetryAfter)
		if len(c.asks) != n {
			t.Fatalf("decided %v: asks after interval 3 began: %+v", decided, c.asks[n:])
		}
		if err := c.acked(ch, "in interval 3"); err != nil {
			t.Fatal(err)
		}
	}
}

// Disk 3, back with the acknowledged 8s to recover, rebuilds its index in the active interval before their copy comes: it
// refuses the copy and asks for the next interval, which recovers it.
func TestAMemberWhoseIndexIsRebuiltBeforeItsRecoveryAsksForTheNextInterval(t *testing.T) {
	c, ch, _ := heldReplyCluster(t, nil)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 8)
	c.reps[0].plant.noRecovery = true
	heldReplyInterval(c, 3, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	c.rebuildIndex(2)
	c.reps[0].plant.noRecovery = false
	c.runFor(4 * RetryAfter)
	if a := c.reps[2].asks; c.listed(2, ch).ListedIn == 0 || len(a) != 1 || a[0].Interval != 3 {
		t.Fatalf("disk 3 has %+v and asks %+v, want the chunk listed and one ask for the interval after 3", c.listed(2, ch), a)
	}
	heldReplyInterval(c, 4, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	if b := c.diskBlock(2, ch, 0)[0]; b != 8 || c.listed(2, ch).ListedIn != 0 {
		t.Fatalf("disk 3 has %+v with byte %d after interval 4", c.listed(2, ch), b)
	}
}

// The runs with a record after the lost one, which its replay then knows of. Under CONFORM_PLANTS naming a plant its
// run's trace is kept too, for the spec to reject.
func TestConformScriptedLostAnswer(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		plant string
		run   heldReplyRun
		set   func(p *replicaPlants)
	}{
		{"listPastRestart", staleAnswer, func(p *replicaPlants) { p.listPastRestart = true }},
		{"writePastRestart", laterWrite, func(p *replicaPlants) { p.writePastRestart = true }},
		{"sourceUnproven", lostSource, func(p *replicaPlants) { p.sourceUnproven = true }},
		{"lostHoldsZero", lostDroppedTrace, func(p *replicaPlants) { p.lostHoldsZero = true }},
	} {
		c, err := x.run(t, false, nil)
		if err != nil {
			t.Fatalf("%s's run fails unplanted: %v", x.plant, err)
		}
		conformWrite(t, "scripted-"+x.plant+"-base", c)
		if slices.Contains(strings.Fields(os.Getenv("CONFORM_PLANTS")), x.plant) {
			c, _ = x.run(t, false, x.set)
			conformWrite(t, "scripted-"+x.plant, c)
		}
	}
}
