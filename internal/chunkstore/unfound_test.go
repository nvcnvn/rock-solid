package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// unfoundRig is a PG at min_live 2, disk 1 its primary, holding X, an acknowledged block of 7s, whole on each member.
type unfoundRig struct {
	*rcluster
	ch core.ChunkID
}

func newUnfoundRig(t *testing.T, members ...Member) unfoundRig {
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = members
	c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
	c.acked(c.ch, 7)
	return c
}

// acked writes a block of fill to ch and waits for its OK.
func (c unfoundRig) acked(ch core.ChunkID, fill byte) {
	c.t.Helper()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{fill}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of %ds answered %+v", fill, rp)
	}
	c.settle()
}

// orderY has the primary order Y, a block of 8s, which only the members in took log: the primary's own write of it fails,
// and no client hears of it.
func (c unfoundRig) orderY(took ...uint32) {
	c.t.Helper()
	x := c.newest(0, c.ch)
	c.drop = func(n int, a *core.Action) bool {
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite &&
			!slices.Contains(took, a.Peer.Node+1)
	}
	c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for _, d := range took {
		for c.listed(int(d-1), c.ch).Whole == x {
			if !c.step() {
				c.t.Fatalf("disk %d never held Y", d)
			}
		}
	}
	c.drop = nil
}

// crash restarts each disk's node with nothing in flight landing.
func (c unfoundRig) crash(disks ...uint32) {
	for _, d := range disks {
		c.s.Crash(d-1, func(int, int, core.LBA) bool { return false })
		c.s.Restart(d - 1)
	}
}

// restart is crash, waiting until each disk serves again.
func (c unfoundRig) restart(disks ...uint32) {
	c.t.Helper()
	c.crash(disks...)
	for _, d := range disks {
		for i := 0; !c.s.Node(d-1).Up() || c.reps[d-1].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				c.t.Fatalf("disk %d never served again", d)
			}
		}
	}
}

// top is the extent disk d maps block 0 of ch from.
func (c unfoundRig) top(d uint32, ch core.ChunkID) Extent {
	c.t.Helper()
	e, ok := c.reps[d-1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		c.t.Fatalf("disk %d maps no record of block 0", d)
	}
	return e
}

// loseTop has the header of the record e is in rot on disk d, which its next replay passes as a lost record.
func (c unfoundRig) loseTop(d uint32, e Extent) {
	disklogtest.RotHeader(c.s.Node(d-1).Disk(0), e.Header, 24, 0x10)
}

// interval starts interval k with members, cutting disk heard, if any, off from the primary once its peering heard that disk
// until the leader recorded the activation.
func (c unfoundRig) interval(k, heard uint32, members ...Member) {
	c.t.Helper()
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.Members = members
	}), false)
	if heard != 0 {
		for i := 0; !c.hears(c.reps[c.primary(pg0)], heard); i++ {
			if i > 1_000_000 || !c.step() {
				c.t.Fatalf("peering never heard disk %d", heard)
			}
		}
		c.s.Partition(uint32(c.primary(pg0)), heard-1, false)
	}
	for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
	}
	if !c.active() {
		p := c.reps[c.primary(pg0)]
		l := &p.leads[p.lead(pg0)]
		c.t.Fatalf("interval %d did not activate: peer %+v, lost %v %v", k, l.peer, c.reps[0].Store().LostPG(testPool, 0, 1), c.reps[1].Store().LostPG(testPool, 0, 1))
	}
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Activated, e.Past = k, nil
	}), true)
	if heard != 0 {
		c.s.Heal(uint32(c.primary(pg0)), heard-1)
	}
	c.runFor(3 * RetryAfter)
}

// giveUp has an operator give up the chunk in the current interval, which starts interval k.
func (c unfoundRig) giveUp(k uint32) {
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, GiveUp{Interval: e.Interval, Drop: true, Chunks: []core.ChunkID{c.ch}})
		setInterval(t, pg0, k)
	}), true)
	c.runFor(3 * RetryAfter)
}

// hears reports whether the lead's peering of r has disk's answer.
func (c unfoundRig) hears(r *Replica, disk uint32) bool {
	if r == nil {
		return false
	}
	i := r.lead(pg0)
	return i >= 0 && r.leads[i].peer != nil && slices.ContainsFunc(r.leads[i].peer.replies, func(p peerReply) bool { return p.disk == disk })
}

// plant sets plants in every disk's replica, now and after a restart.
func (c unfoundRig) plant(set func(*replicaPlants)) {
	set(&c.replicaPlants)
	for _, r := range c.reps {
		set(&r.plant)
	}
}

// acknowledged reports whether the chunk reads as X or as the later Y.
func (c unfoundRig) acknowledged() bool {
	st, b := readBlock(c.rcluster, c.ch)
	return st == StatusOK && (b[0] == 7 || b[0] == 8)
}

// readsAcked fails the test unless the chunk reads as X or as the later Y.
func (c unfoundRig) readsAcked() {
	c.t.Helper()
	if !c.acknowledged() {
		st, _ := readBlock(c.rcluster, c.ch)
		n, _ := c.reps[c.primary(pg0)].Unfound(pg0)
		c.t.Fatalf("acknowledged X reads as status %v (%d chunks unfound), with every disk up", st, n)
	}
}

// X rots on the primary, Y reaches disk 2 alone, and disk 3 leaves; the primary restarts with X in doubt and disk 3 with X
// gated. Disk 2 holds Y, which rests on X, whole. The decision may keep neither X, whole on disk 3 alone, with both members
// listed for it, nor call the chunk unfound once disk 3 drops its copy (#337, seed 429640521245 of the rot run).
func TestAVersionWholeOnAFormerDiskAloneGivesWayToAMembersLaterOne(t *testing.T) {
	run := func(set func(*replicaPlants)) unfoundRig {
		c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Leaving: true})
		c.plant(set)
		c.orderY(2)
		c.rotAt(0, c.ch, 0, sim.DamageRead)
		c.restart(3)
		c.crash(1)
		c.interval(2, 3, Member{Disk: 1}, Member{Disk: 2})
		return c
	}
	run(func(*replicaPlants) {}).readsAcked()
	if run(func(p *replicaPlants) { p.downHolderKeeps = true }).acknowledged() {
		t.Fatal("with downHolderKeeps the chunk still reads")
	}
}

// Y reaches disks 2 and 3 but not the leaving primary, so no client heard it. Y rots on disk 2, which restarts holding it in
// doubt over X, and disk 3 restarts past the lost record of Y. The old primary proves Y was never acknowledged, so peering
// keeps X rather than Y, which no disk holds whole (#355, seed 34500925 of the rot run).
func TestAVersionInDoubtAFormerDiskProvesUnacknowledgedIsDropped(t *testing.T) {
	run := func(set func(*replicaPlants)) unfoundRig {
		c := newUnfoundRig(t, Member{Disk: 1, Leaving: true}, Member{Disk: 2}, Member{Disk: 3})
		c.plant(set)
		c.orderY(2, 3)
		c.rotAt(1, c.ch, 0, sim.DamageRead)
		c.loseTop(3, c.top(3, c.ch))
		c.restart(1, 3)
		c.crash(2)
		c.interval(2, 1, Member{Disk: 2}, Member{Disk: 3})
		return c
	}
	run(func(*replicaPlants) {}).readsAcked()
	if run(func(p *replicaPlants) { p.keepDoubted = true }).acknowledged() {
		t.Fatal("with keepDoubted the chunk still reads")
	}
}

// Y reaches disk 2 alone, and X's record header rots on the primary. The next interval keeps X and lists disk 2 for it, whose
// restart then drops Y and leaves it holding X whole, still listed; the primary restarts past the lost record of X. Disk 2 is X's
// one copy and serves it (#354, seeds 34300608 and 34400634 of the rot run).
func TestAMemberListedForAWriteItDroppedServesTheKeptVersion(t *testing.T) {
	run := func(plant bool) unfoundRig {
		c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2})
		c.storePlants.aheadStaysListed = plant
		c.orderY(2)
		x := c.top(1, c.ch)
		c.restart(1)
		c.loseTop(1, x)
		c.s.Node(0).Disk(0).StickyBad(x.LBA, x.LBA, sim.DamageRead)
		c.interval(2, 0, Member{Disk: 1}, Member{Disk: 2})
		c.restart(2)
		c.restart(1)
		c.interval(3, 0, Member{Disk: 1}, Member{Disk: 2})
		return c
	}
	run(false).readsAcked()
	if run(true).acknowledged() {
		t.Fatal("with aheadStaysListed the chunk still reads")
	}
}

// As above, but disk 2 restarts between its answer to peering and the list the decision gives it, so it holds X and Y only
// gated when it persists the list, and drops Y at once. The listing still says that the copy was only ahead, also once one
// more interval lists disk 2 again, now holding exactly X: its next restart ends it. No recovery reaches disk 2. It is so
// only with listPastRestart, else disk 2 refuses that list and answers the next interval with X as its image.
func TestAMemberListedForAGatedWriteServesTheKeptVersion(t *testing.T) {
	for i := range 4 {
		again, past := i&1 != 0, i&2 != 0
		c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2})
		c.plant(func(p *replicaPlants) { p.listPastRestart = past })
		c.orderY(2)
		x := c.top(1, c.ch)
		c.restart(1)
		c.loseTop(1, x)
		c.s.Node(0).Disk(0).StickyBad(x.LBA, x.LBA, sim.DamageRead)
		held, late := false, true
		c.drop = func(n int, a *core.Action) bool {
			if n != 0 || a.Kind != core.ActNetSend || a.Msg.Len < headSize {
				return false
			}
			k := Kind(a.Msg.Body[1])
			held = held || k == KindPersist
			return k == KindPersist && late || k == KindRecover
		}
		c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
		for i := 0; !held; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("the primary sent disk 2 no list")
			}
		}
		c.restart(2)
		late = false
		for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
		}
		c.runFor(3 * RetryAfter)
		if past && c.listed(1, c.ch).ListedIn != 2 {
			t.Fatalf("disk 2 is not listed for X in interval 2, so the test shows nothing: %+v", c.listed(1, c.ch))
		}
		k := uint32(3)
		if again {
			c.interval(k, 0, Member{Disk: 1}, Member{Disk: 2})
			k++
		}
		c.restart(2)
		c.restart(1)
		c.interval(k, 0, Member{Disk: 1}, Member{Disk: 2})
		c.drop = nil
		if !c.acknowledged() {
			t.Errorf("with one more interval %v, listPastRestart %v, the chunk stays unfound though disk 2 holds X whole", again, past)
		}
	}
}

// The same, but disk 2 logs enough of another chunk for a checkpoint between the decision that lists it and its restart, so
// its replay starts past that decision. Disk 2 persists the list of its earlier run's answer (listPastRestart).
func TestAnAheadListingPastACheckpointEndsAtARestart(t *testing.T) {
	for _, writes := range []int{0, 40} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 2
		tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
		c := unfoundRig{newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.MaxReplayBytes = 64 * core.BlockSize }), chunkIn(pg0, 1, 0)}
		c.plant(func(p *replicaPlants) { p.listPastRestart = true })
		c.acked(c.ch, 7)
		c.orderY(2)
		x := c.top(1, c.ch)
		c.restart(1)
		c.s.Node(0).Disk(0).StickyBad(x.LBA, x.LBA, sim.DamageRead)
		held, late := false, true
		c.drop = func(n int, a *core.Action) bool {
			if n != 0 || a.Kind != core.ActNetSend || a.Msg.Len < headSize {
				return false
			}
			k := Kind(a.Msg.Body[1])
			held = held || k == KindPersist
			return k == KindPersist && late || k == KindRecover
		}
		c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
		for i := 0; !held; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("the primary sent disk 2 no list")
			}
		}
		c.restart(2)
		late = false
		for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
		}
		c.runFor(3 * RetryAfter)
		other := chunkIn(pg0, 1, 1)
		for i := range writes {
			id := c.write(pg0, other, uint32(i%32)*core.BlockSize*8, bytes.Repeat([]byte{byte(i)}, 8*core.BlockSize))
			c.until(id)
			if rp := c.reply(id); rp.Status != StatusOK {
				t.Fatalf("write %d answered %+v", i, rp)
			}
		}
		c.runFor(RetryAfter)
		x = c.top(1, c.ch)
		c.loseTop(1, x)
		c.s.Node(0).Disk(0).StickyBad(x.LBA, x.LBA, sim.DamageRead)
		c.restart(2)
		c.restart(1)
		c.interval(3, 0, Member{Disk: 1}, Member{Disk: 2})
		c.drop = nil
		if !c.acknowledged() {
			t.Errorf("after %d writes of another chunk, X stays unfound though disk 2 holds it whole", writes)
		}
	}
}

// Disk 2 alone holds the dropped Y over the acknowledged X, which then rots on the primary. Until a checkpoint of disk 2 holds
// Y its next restart brings X back, so it is a source of X as property 19 counts one; after it no restart does, and it is none.
func TestAnAheadCopyItsCheckpointHoldsIsNoSource(t *testing.T) {
	for _, writes := range []int{0, 40} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 2
		tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
		c := unfoundRig{newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.MaxReplayBytes = 64 * core.BlockSize }), chunkIn(pg0, 1, 0)}
		x := watchEpochs(c.rcluster, nil)
		c.acked(c.ch, 7)
		xv := x.acked[PoolChunk{testPool, c.ch}]
		c.orderY(2)
		c.restart(1)
		c.drop = func(n int, a *core.Action) bool {
			return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecover
		}
		c.interval(2, 0, Member{Disk: 1}, Member{Disk: 2})
		other := chunkIn(pg0, 1, 1)
		for i := range writes {
			id := c.write(pg0, other, uint32(i%32)*core.BlockSize*8, bytes.Repeat([]byte{byte(i)}, 8*core.BlockSize))
			c.until(id)
			if rp := c.reply(id); rp.Status != StatusOK {
				t.Fatalf("write %d answered %+v", i, rp)
			}
		}
		c.runFor(RetryAfter)
		if l := c.listed(1, c.ch); !l.Ahead || l.Listed != xv || l.Whole <= xv {
			t.Fatalf("disk 2 has %+v, want it ahead of X %#x", l, xv)
		}
		if got := x.canSource(Member{Disk: 2}, pg0, c.ch, xv); got != (writes == 0) {
			t.Errorf("after %d writes, before its restart, disk 2 is a source of X: %v", writes, got)
		}
		k := keptAt{PoolChunk{testPool, c.ch}, xv}
		x.listedSource[k] = true
		if x.canSource(Member{Disk: 2}, pg0, c.ch, xv) {
			t.Errorf("after %d writes, disk 2 is a source of X though a decision listed a member that could serve X", writes)
		}
		delete(x.listedSource, k)
		top := c.top(1, c.ch)
		c.loseTop(1, top)
		c.s.Node(0).Disk(0).StickyBad(top.LBA, top.LBA, sim.DamageRead)
		c.restart(2)
		c.restart(1)
		c.interval(3, 0, Member{Disk: 1}, Member{Disk: 2})
		c.drop = nil
		c.runFor(40 * RetryAfter)
		n, _ := c.reps[0].Unfound(pg0)
		if got := x.canSource(Member{Disk: 2}, pg0, c.ch, xv); got != (n == 0) || got != (writes == 0) {
			t.Errorf("after %d writes and its restart, disk 2 is a source of X: %v, with %d chunks unfound", writes, got, n)
		}
	}
}

// A give-up ends a listing, and with it what the listing said of the copy.
func TestAGiveUpEndsAnAheadListing(t *testing.T) {
	x := newIndex(t)
	c := chunkIn(pg0, 1, 0)
	v := MakeVersion(1, 1)
	x.putChunk(testPool, c, Chunk{Version: v, Whole: v, Listed: v, ListedIn: 2, Ahead: true})
	x.revert(&disklog.Entry{Kind: disklog.EntryDropped, Pool: testPool, Chunk: c, Version: v, Interval: 2}, 1)
	if ch, _ := x.Chunk(testPool, c); ch.ListedIn != 0 || ch.Ahead {
		t.Errorf("after the give-up: %+v", ch)
	}
}

// Y is acknowledged on both members over X. It rots on disk 2, which restarts holding it in doubt over X, and disk 1 restarts past
// the lost record of X, so it claims no version of the chunk whole, though it holds Y. Peering keeps Y,
// unfound, rather than roll it back to X (#312, seed 429657622246 of the rot run). Counting the lost member's reply as a proof it lacks Y would
// lose the write. Disk 1's copy of Y may miss what the lost record held, so an operator's first give-up leaves the chunk unfound (#734), though
// disk 2 holds X with nothing listed since, and the second brings Y back from disk 1.
func TestAVersionInDoubtBesideALostMemberIsUnfoundUntilAGiveUp(t *testing.T) {
	c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2})
	c.acked(c.ch, 9)
	x := c.top(1, c.ch)
	c.acked(c.ch, 8)
	c.rotAt(1, c.ch, 0, sim.DamageRead)
	c.loseTop(1, x)
	c.restart(1, 2)
	c.interval(2, 0, Member{Disk: 1}, Member{Disk: 2})
	if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Fatalf("acknowledged Y, whole on no disk that can prove it, reads as status %v, byte %#x", st, b[:min(1, len(b))])
	}
	c.giveUp(3)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Fatalf("after a first give-up the chunk, whose copy may miss a write, reads as status %v, byte %#x", st, b[:min(1, len(b))])
	}
	c.giveUp(4)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 8 {
		t.Fatalf("after the second give-up Y reads as status %v, byte %#x", st, b[:min(1, len(b))])
	}
}

// The rot run's checks excuse an unfound chunk kept for a lost member only while no reply disproves the version: disk 3,
// up in the write's interval and holding only the version before it, proves no client heard OK for it, which leaves an
// unfound chunk with no excuse (keepDoubted).
func TestAVersionALeftDiskDisprovesIsNotKeptForALostMember(t *testing.T) {
	x, y := uint64(2)<<32|17, uint64(2)<<32|18
	c := chunkIn(pg0, 1, 1)
	in2 := []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
	e := PGEntry{Interval: 3, Activated: 1, Members: in2[1:], Past: []PastInterval{{Interval: 2, MinLive: 1, Members: in2}}}
	lost := peerReply{disk: 1, lost: true}
	doubts := peerReply{disk: 2, chunks: []ChunkPeer{{Chunk: c, Whole: x, Logged: x, Doubt: y}}}
	for name, tc := range map[string]struct {
		replies []peerReply
		want    bool
	}{
		"disk 3 not heard":                             {[]peerReply{lost, doubts}, true},
		"disk 3 without it":                            {[]peerReply{lost, doubts, {disk: 3, chunks: []ChunkPeer{{Chunk: c, Whole: x, Logged: x}}}}, false},
		"disk 3 empty":                                 {[]peerReply{lost, doubts, {disk: 3}}, false},
		"disk 3 in doubt too":                          {[]peerReply{lost, doubts, {disk: 3, chunks: []ChunkPeer{{Chunk: c, Whole: x, Logged: x, Doubt: y}}}}, true},
		"no member answered lost":                      {[]peerReply{doubts}, false},
		"disk 2 only lists it, the lost one doubts it": {[]peerReply{{disk: 1, lost: true, chunks: []ChunkPeer{{Chunk: c, Doubt: y}}}, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Listed: true, Kept: y}}}}, true},
		"disk 2 lists it and holds it unproven, the lost one doubts it":                       {[]peerReply{{disk: 1, lost: true, chunks: []ChunkPeer{{Chunk: c, Doubt: y}}}, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Whole: y, Logged: y, Listed: true, Kept: y}}}}, true},
		"disk 2 holds it whole, the lost one doubts it":                                       {[]peerReply{{disk: 1, lost: true, chunks: []ChunkPeer{{Chunk: c, Doubt: y}}}, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Whole: y, Logged: y}}}}, false},
		"disk 2 lists it, the lost one doubts a later one, and disk 3 disproves it, too late": {[]peerReply{{disk: 1, lost: true, chunks: []ChunkPeer{{Chunk: c, Doubt: y + 1}}}, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Listed: true, Kept: y}}}, {disk: 3}}, true},
		"disk 2 only lists it, the lost one says nothing of it":                               {[]peerReply{lost, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Listed: true, Kept: y}}}}, false},
	} {
		if got := (peerView{e: e, replies: tc.replies}).forLost(c, y); got != tc.want {
			t.Errorf("%s: kept for a lost member %v, want %v", name, got, tc.want)
		}
	}
}

// That excuse covers only the version kept: the acknowledged one before it is still claimed unless a disk the decision's
// table names held it whole, for a give-up to bring back.
func TestAChunkKeptForALostMemberStillClaimsItsAcknowledgedVersion(t *testing.T) {
	x, y := uint64(2)<<32|17, uint64(2)<<32|18
	c := chunkIn(pg0, 1, 1)
	in2 := []Member{{Disk: 1}, {Disk: 2}}
	whole := []ChunkVersion{{c, x}}
	quiet := rtable(1, 2)
	quiet.Pools[0].PGs[0].Members = nil
	for name, tc := range map[string]struct {
		held map[uint32][]ChunkVersion
		want uint64
	}{
		"a member holds it":              {map[uint32][]ChunkVersion{1: nil, 2: whole}, 0},
		"a member does not serve":        {map[uint32][]ChunkVersion{2: nil}, 0},
		"only a disk not named holds it": {map[uint32][]ChunkVersion{1: nil, 2: nil, 3: whole}, x},
	} {
		p := peerView{held: tc.held, e: PGEntry{Interval: 3, Members: in2, Past: []PastInterval{{Interval: 2, MinLive: 1, Members: in2}}},
			replies: []peerReply{{disk: 1, lost: true}, {disk: 2, chunks: []ChunkPeer{{Chunk: c, Whole: x, Logged: x, Doubt: y}}}}}
		rr := &rotRun{r: &primaryRun{c: &rcluster{table: quiet}}, peers: map[uint32]peerView{3: p}}
		if got := rr.claim(c, x, y, 3); got != tc.want {
			t.Errorf("%s: claims %#x, want %#x", name, got, tc.want)
		}
	}
}

// X writes block 0 and Y block 1, both acknowledged. Disk 2 restarts past the lost record of X, so it is listed for Y, which it
// holds as its newest version, over a gap. No recovery reaches it. Its next restart may not end that listing: with disk 1's
// copy rotted, block 0 of disk 2 is older than X.
func TestAMemberListedForALostRecordStaysListedAfterARestart(t *testing.T) {
	c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2})
	lost := c.top(2, c.ch)
	id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{8}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("Y answered %+v", rp)
	}
	c.settle()
	c.loseTop(2, lost)
	c.restart(2)
	c.drop = func(n int, a *core.Action) bool {
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecover
	}
	c.interval(2, 0, Member{Disk: 1}, Member{Disk: 2})
	was := c.listed(1, c.ch)
	if was.ListedIn == 0 {
		t.Fatalf("disk 2 is not listed after the lost record, so the test shows nothing: %+v", was)
	}
	c.restart(2)
	if now := c.listed(1, c.ch); now.ListedIn == 0 {
		t.Errorf("disk 2 held %+v over a gap; after a restart it lists nothing: %+v", was, now)
	} else {
		t.Logf("listed: %+v, after the restart %+v", was, now)
	}
}
