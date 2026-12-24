package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// formerLostRig is a PG on disks 1 and 2, disk 3 leaving, with X, a block of 7s, acknowledged on all three.
func formerLostRig(t *testing.T) unfoundRig {
	return newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Leaving: true})
}

// withoutDisk3 starts interval k on disks 1 and 2, the table naming disk 3 until an interval recovers.
func (c unfoundRig) withoutDisk3(k uint32) {
	c.t.Helper()
	heldReplyTable(c.rcluster, k, false, Member{Disk: 1}, Member{Disk: 2})
	for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
	}
	if !c.active() {
		c.t.Fatalf("interval %d did not activate", k)
	}
	c.runFor(3 * RetryAfter)
}

// loseBothMembers has disk first restart past the record of block 0's last write before interval k, on disks 1 and 2 alone,
// which lists it, and the other member once that interval is active and before disk first is recovered. The disks of rotted lose
// the write to a rotted block instead. It then starts interval k+1, which the second restart asks for.
func (c unfoundRig) loseBothMembers(k, first uint32, rotted ...uint32) {
	c.t.Helper()
	lose := func(d uint32) {
		if slices.Contains(rotted, d) {
			c.rotAt(int(d-1), c.ch, 0, sim.DamageRead)
		} else {
			c.loseTop(d, c.top(d, c.ch))
		}
		c.restart(d)
	}
	lose(first)
	for _, r := range c.reps {
		r.plant.noRecovery = true
	}
	c.withoutDisk3(k)
	if c.listed(int(first-1), c.ch).ListedIn == 0 {
		c.t.Fatalf("interval %d does not list disk %d", k, first)
	}
	asked := len(c.asks)
	lose(3 - first)
	c.runFor(3 * RetryAfter)
	for _, r := range c.reps {
		r.plant.noRecovery = false
	}
	if slices.ContainsFunc(c.asks[asked:], func(f PGFields) bool { return f.PG == pg0 && f.Interval == k }) {
		c.withoutDisk3(k + 1)
	}
}

// Y is acknowledged on every disk. One member loses it at a restart, to rot or a lost record, before the interval that removes
// disk 3, the other to a lost record after it, so no decision knew that disk 3 alone holds Y. The next interval, which the restart asks for, reads it there.
func TestAWriteEachMemberLostInTurnIsReadFromTheDiskThePGLeft(t *testing.T) {
	t.Parallel()
	for i := range 4 {
		first, rotted := uint32(1+i&1), []uint32{1 + uint32(i&1)}[:i>>1]
		for name, plant := range map[string]func(p *replicaPlants){
			"":               func(*replicaPlants) {},
			"formerNoSource": func(p *replicaPlants) { p.formerNoSource = true },
		} {
			c := formerLostRig(t)
			c.plant(plant)
			c.acked(c.ch, 8)
			c.loseBothMembers(2, first, rotted...)
			st, b := readBlock(c.rcluster, c.ch)
			if served := st == StatusOK && b[0] == 8; served != (name == "") {
				t.Errorf("disk %d lost Y first, rotted %v, plant %q: the chunk reads as status %v, byte %#x", first, rotted, name, st, b[:min(1, len(b))])
			}
		}
	}
}

// A member that asks for no interval after its restart leaves the chunk to the interval it lost Y in, which knew it whole there.
func TestAMemberThatLostTheLastCopyAsksForTheNextInterval(t *testing.T) {
	t.Parallel()
	for _, noAsk := range []bool{false, true} {
		c := formerLostRig(t)
		c.plant(func(p *replicaPlants) { p.memberNoAsk = noAsk })
		c.acked(c.ch, 8)
		c.loseBothMembers(2, 1)
		_, e := c.table.entry(pg0)
		st, b := readBlock(c.rcluster, c.ch)
		if right := e.Interval == 3 && st == StatusOK && b[0] == 8; right == noAsk {
			t.Errorf("memberNoAsk %v: in interval %d the chunk reads as status %v, byte %#x", noAsk, e.Interval, st, b[:min(1, len(b))])
		}
	}
}

// Y, over block 0, and Z, over block 1, are acknowledged on every disk, and each of the three restarts past Y's lost record.
// Each still maps Z, the newest version, over X's older block 0, so none can prove its copy: the chunk is unfound, and its
// older bytes are never served as the kept version's. With sourceOverGap disk 3 serves them.
func TestADiskThePGLeftPastALostRecordIsNoSource(t *testing.T) {
	t.Parallel()
	for _, overGap := range []bool{false, true} {
		c := formerLostRig(t)
		c.plant(func(p *replicaPlants) { p.sourceOverGap = overGap })
		c.acked(c.ch, 8)
		id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("Z answered %+v", rp)
		}
		c.settle()
		c.loseTop(3, c.top(3, c.ch))
		c.restart(3)
		c.loseBothMembers(2, 1)
		st, b := readBlock(c.rcluster, c.ch)
		if want := StatusUnfound; !overGap && st != want || overGap && (st != StatusOK || b[0] != 7) {
			t.Errorf("sourceOverGap %v: the chunk reads as status %v, byte %#x", overGap, st, b[:min(1, len(b))])
		}
	}
}

// Disk 2 is down for Y, is refilled with it and restarts past the refill's lost record: its index still has the chunk at Y's
// version, from the recovery's end, and maps no byte of block 0. Disk 1's copy of Y then rots with its record's header, which
// leaves the version alone to tell a repair's bytes. Disk 2, asked first, answers zeros at the block's version, none, and not at
// the chunk's, so the block is repaired from disk 3. repairAnyVersion takes the zeros.
func TestADiskPastItsRefillsLostRecordRepairsNoBlock(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		c, ch, _ := heldReplyCluster(t, nil)
		heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})
		heldReplyWrite(c, ch, 8)
		heldReplyInterval(c, 3, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
		if b := c.diskBlock(1, ch, 0)[0]; b != 8 {
			t.Fatalf("disk 2 holds byte %d after its refill", b)
		}
		refill, _ := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		disklogtest.RotHeader(c.s.Node(1).Disk(0), refill.Header, 24, 0x10)
		c.s.Crash(1, func(int, int, core.LBA) bool { return false })
		c.s.Restart(1)
		c.runFor(RetryAfter)
		ix := c.reps[1].Store().Index()
		if e, _ := ix.Lookup(testPool, ch, 0); c.diskBlock(1, ch, 0)[0] == 8 || e.Version == refill.Version {
			t.Fatalf("disk 2 past its refill's record maps %+v, which the refill mapped as %+v", e, refill)
		}
		y, _ := c.reps[0].Store().Index().Lookup(testPool, ch, 0)
		c.rotAt(0, ch, 0, sim.FailIO)
		c.s.Node(0).Disk(0).StickyBad(y.Header, y.Header, sim.FailIO)
		c.reps[0].Store().plant.repairAnyVersion = plant
		st, b := readBlock(c, ch)
		if right := st == StatusOK && b[0] == 8; right == plant {
			t.Errorf("repairAnyVersion %v: the block reads as status %v, byte %d", plant, st, b[:min(1, len(b))])
		}
	}
}

// Disk 3 never takes Y, so no client hears OK for it, and it leaves. Interval 2 keeps Y, whole on both members, and a client
// reads it. Then each member loses Y in turn. X, acknowledged, is whole on every disk, but a read may not go back to it: the
// chunk is unfound until an operator gives it up, which brings X back.
func TestAKeptWriteEveryMemberLostIsUnfoundUntilAGiveUp(t *testing.T) {
	t.Parallel()
	c := formerLostRig(t)
	c.drop = func(_ int, a *core.Action) bool {
		return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite && a.Peer.Node == 2
	}
	x := c.listed(1, c.ch).Whole
	id := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for i := 0; c.listed(1, c.ch).Whole == x; i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("disk 2 never held Y")
		}
	}
	c.settle()
	if rp, ok := c.cl.replies[id]; ok && rp.Status == StatusOK {
		t.Fatalf("Y answered %+v without disk 3", rp)
	}
	c.withoutDisk3(2)
	c.drop = nil
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 8 {
		t.Fatalf("interval 2 reads status %v, byte %#x, not Y", st, b[:min(1, len(b))])
	}
	c.loseBothMembers(3, 2)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Fatalf("with Y lost the chunk reads as status %v, byte %#x", st, b[:min(1, len(b))])
	}
	c.giveUp(5)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 7 {
		t.Fatalf("after the give-up the chunk reads as status %v, byte %#x, not X", st, b[:min(1, len(b))])
	}
}

// Disk 3 loses Y to a lost record and both members lose it to rot, so no copy is left. X is whole on every disk, and the chunk is
// unfound rather than read as X.
func TestAWriteEveryDiskLostIsUnfound(t *testing.T) {
	t.Parallel()
	for first := uint32(1); first <= 2; first++ {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.loseTop(3, c.top(3, c.ch))
		c.restart(3)
		c.loseBothMembers(2, first, 1, 2)
		if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
			t.Errorf("disk %d lost Y first: the chunk reads as status %v, byte %#x", first, st, b[:min(1, len(b))])
		}
	}
}

// Interval 2 recovers without disk 3, and both members restart past Y's lost record in it. Disk 3 still holds Y. The table
// forgot it when the reports of that recovery came before the losses, and names it still when they come after. No member left can
// say what interval 2 kept, so the PG waits for an operator: it serves neither X nor zeros in Y's place.
func TestAWriteBothMembersLostAfterTheMoveIsNotReadAsOlder(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{false, true} {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.withoutDisk3(2)
		if !late {
			c.publish(c.next(func(*Table) {}), true)
		}
		if _, e := c.table.entry(pg0); e.Names(3) != late || len(c.recovered) == 0 {
			t.Fatalf("report late %v: the table after interval 2 recovered: %+v", late, e)
		}
		for d := uint32(1); d <= 2; d++ {
			c.loseTop(d, c.top(d, c.ch))
		}
		c.restart(1, 2)
		heldReplyTable(c.rcluster, 3, false, Member{Disk: 1}, Member{Disk: 2})
		if _, e := c.table.entry(pg0); e.Names(3) != late {
			t.Fatalf("report late %v: the table of interval 3 is %+v", late, e)
		}
		c.runFor(20 * RetryAfter)
		if st, b := readBlock(c.rcluster, c.ch); st == StatusOK || c.active() {
			t.Errorf("report late %v: interval 3 active %v, the chunk reads as status %v, byte %#x", late, c.active(), st, b[:min(1, len(b))])
		}
	}
}

// The same with one member's loss listed before the other's: interval 3 activates, knowing Y whole on the other member, which then
// loses it too. Told in time, the table forgot disk 3 and the interval that loss asks for finds the chunk unfound. A report that
// comes after the first restart's ask counts for nothing, so the table names disk 3 still and Y is read there.
func TestAWriteTheMembersLostInTurnAfterTheMoveIsReadOnlyWhileTheTableNamesTheDisk(t *testing.T) {
	t.Parallel()
	for i := range 4 {
		first, late := uint32(1+i&1), i>>1 == 1
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.withoutDisk3(2)
		if !late {
			c.publish(c.next(func(*Table) {}), true)
		}
		c.loseBothMembers(3, first)
		if _, e := c.table.entry(pg0); e.Interval != 4 || e.Names(3) != late {
			t.Fatalf("disk %d lost Y first, report late %v: the table is %+v", first, late, e)
		}
		st, b := readBlock(c.rcluster, c.ch)
		if read := st == StatusOK && b[0] == 8; read != late || !late && st != StatusUnfound {
			t.Errorf("disk %d lost Y first, report late %v: the chunk reads as status %v, byte %#x", first, late, st, b[:min(1, len(b))])
		}
	}
}

// The tests' next drops a recovered report of an interval a member asked to end, as the leader does: both tables name disk 3. The
// table heard before that interval 2 is active, so Left alone names it.
func TestTheTestsTableKeepsADiskThePGLeftAsTheLeadersDoes(t *testing.T) {
	t.Parallel()
	for _, lost := range [][]uint32{{1, 2}, {1}, {2}} {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.withoutDisk3(2)
		recovered := c.recovered
		c.recovered = nil
		c.publish(c.next(func(*Table) {}), true)
		c.recovered = append(recovered, c.recovered...)
		c.restart(lost...)
		c.runFor(3 * RetryAfter)
		in := Inputs{Pools: []PoolInputs{{ID: testPool, Pool: Pool{Replicas: 2, MinLive: 2, PGCount: 1}}}}
		for d := uint32(1); d <= 3; d++ {
			in.Pools[0].Disks = append(in.Pools[0].Disks, Disk{ID: d, Node: d, Blocks: 1 << 30})
		}
		for _, a := range c.asks {
			in.Asks = append(in.Asks, PGInterval{a.PG, a.Interval})
		}
		in.Activations, in.Recovered = c.table.Reported(nil, c.activations), c.table.Reported(nil, c.recovered)
		if at := (PGInterval{pg0, 2}); !slices.Contains(in.Asks, at) || !slices.Contains(in.Recovered, at) {
			t.Fatalf("disks %v restarted: asks %v, recovered %v", lost, in.Asks, in.Recovered)
		}
		leader, _, _ := Next(&c.table, &in)
		tests := c.next(func(t *Table) { setInterval(t, pg0, 3) })
		_, l := leader.entry(pg0)
		_, h := tests.entry(pg0)
		if !l.equal(h) || !l.Names(3) {
			t.Errorf("disks %v restarted: the leader's table has %+v, the tests' %+v", lost, *l, *h)
		}
	}
}

// Y, over block 0, and Z, over block 1, are acknowledged on every disk. Disks 1 and 2 restart past Y's lost record and disk 3, which
// the PG left, past Z's. Blocks of both are left, but no disk can prove Z over Y, so the chunk is unfound.
func TestAWriteNoDiskCanProveIsUnfound(t *testing.T) {
	t.Parallel()
	for first := uint32(1); first <= 2; first++ {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("Z answered %+v", rp)
		}
		c.settle()
		z, ok := c.reps[2].Store().Index().Lookup(testPool, c.ch, 1)
		if !ok {
			t.Fatal("disk 3 maps no record of Z")
		}
		c.loseTop(3, z)
		c.restart(3)
		c.loseBothMembers(2, first)
		if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
			t.Errorf("disk %d lost Y first: the chunk reads as status %v, byte %#x", first, st, b[:min(1, len(b))])
		}
	}
}

// Disk 3's node stands still with Y on its way to it. Interval 2 keeps Y without disk 3 and recovers, the table forgets
// disk 3, and both members restart past Y's lost record. Its node, still at the first table, then logs Y: nothing reads it there.
func TestAWriteThatLandsLateOnAForgottenDiskIsNotRead(t *testing.T) {
	t.Parallel()
	c := formerLostRig(t)
	x := c.listed(2, c.ch).Whole
	c.s.Pause(2, clock.PauseCounted, 60*RetryAfter, false)
	y := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for i := 0; c.listed(1, c.ch).Whole == x; i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("disk 2 never held Y")
		}
	}
	unheard := func(k uint32) {
		c.noteAndSet(c.next(func(tbl *Table) {
			setInterval(tbl, pg0, k)
			_, e := tbl.entry(pg0)
			e.Members = []Member{{Disk: 1}, {Disk: 2}}
		}), 0, 1)
	}
	unheard(2)
	c.until(y)
	if rp := c.reply(y); rp.Status != StatusOK {
		t.Fatalf("Y answered %+v", rp)
	}
	c.runFor(3 * RetryAfter)
	c.noteAndSet(c.next(func(*Table) {}), 0, 1)
	for d := uint32(1); d <= 2; d++ {
		c.loseTop(d, c.top(d, c.ch))
	}
	c.restart(1, 2)
	unheard(3)
	if _, e := c.table.entry(pg0); e.Names(3) || c.listed(2, c.ch).Whole != x {
		t.Fatalf("interval 3 names disk 3, or it took Y already: %+v", e)
	}
	c.runFor(80 * RetryAfter)
	if c.listed(2, c.ch).Whole == x {
		t.Fatal("Y never landed on disk 3")
	}
	if st, b := readBlock(c.rcluster, c.ch); st == StatusOK || c.active() {
		t.Errorf("interval 3 active %v, the chunk reads as status %v, byte %#x", c.active(), st, b[:min(1, len(b))])
	}
}

// noteAndSet makes t the cluster's table and hands it to the nodes alone.
func (c unfoundRig) noteAndSet(t Table, nodes ...int) {
	c.noteTable(&t)
	c.table = t
	for _, n := range nodes {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, t, out) })
	}
}
