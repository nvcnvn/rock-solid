package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func upAs(d uint32) Member   { return Member{Disk: d} }
func downAs(d uint32) Member { return Member{Disk: d, Mark: MarkDown} }

// doubtedRig has X, a block of 7s, acknowledged on disks 1 to 3, and then, with disk 2 down, the primary log W, a block of 8s,
// which reaches disk 3 too, and is acknowledged, if onThree says so. A crash tears W on the primary, and disk 3 goes down as
// disk 2 comes back: peering keeps W, in doubt, as disk 3 may hold it.
func doubtedRig(t *testing.T, onThree bool, set func(*replicaPlants)) unfoundRig {
	t.Helper()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	c.plant(set)
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	return c.doubted(onThree)
}

// doubted is doubtedRig from interval 2 on.
func (c unfoundRig) doubted(onThree bool) unfoundRig {
	c.t.Helper()
	var logged []item
	if onThree {
		logged = c.wOnPrimary(3)
	} else {
		logged = c.wOnPrimary()
	}
	c.rotRecord(0, logged[0])
	c.noteRot(0, c.ch, 0, logged[0].entry.Version)
	c.restart(1)
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.interval(3, 0, upAs(1), upAs(2), downAs(3))
	c.reads("with W in doubt and disk 3, which may hold it, down", StatusUnfound, 0)
	return c
}

// wOnPrimary has the primary order W, a block of 8s, which only the members in took are sent, and log it whole, and once they have
// it, if any, waits for its OK. It returns W's records on the primary.
func (c unfoundRig) wOnPrimary(took ...uint32) []item {
	c.t.Helper()
	c.drop = func(n int, a *core.Action) bool {
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite &&
			!slices.Contains(took, a.Peer.Node+1)
	}
	w := max(MakeVersion(2, 0), c.newest(0, c.ch)) + 1
	req := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for i := 0; ; i++ {
		if logged, last := durableWrites(c.reps[0].Store(), c.ch, w); last {
			if len(took) > 0 {
				c.until(req)
			}
			return logged
		}
		if i > 100_000 || !c.step() {
			c.t.Fatal("the primary never logged W")
		}
	}
}

// reads has a client read the chunk's block, which must answer st and, if OK, bytes of fill.
func (c unfoundRig) reads(when string, st Status, fill byte) {
	c.t.Helper()
	got, b := readBlock(c.rcluster, c.ch)
	if got != st || got == StatusOK && !bytes.Equal(b, bytes.Repeat([]byte{fill}, core.BlockSize)) {
		c.t.Fatalf("%s the chunk reads as status %v, first byte %#x: want status %v, %d", when, got, b[:min(1, len(b))], st, fill)
	}
}

// thirdBack brings disk 3 back in interval k.
func (c unfoundRig) thirdBack(k uint32) {
	c.t.Helper()
	c.s.Heal(0, 2)
	c.interval(k, 0, upAs(1), upAs(2), upAs(3))
	c.runFor(FlapWindow)
}

// While disk 2 is down the primary logs W over X, which never reaches disk 3, so no client hears of it, and tears it. Once disk 3
// is back without W, nobody can have seen W: X, whole on every disk, is served again with no give-up (#576), whatever
// restarts, checkpoints and intervals without disk 3 come between.
func TestAVersionInDoubtDropsOnceTheDiskItWaitedForIsBackWithoutIt(t *testing.T) {
	t.Parallel()
	for name, between := range map[string]func(c unfoundRig) uint32{
		"at once":     func(unfoundRig) uint32 { return 3 },
		"an interval": func(c unfoundRig) uint32 { c.interval(4, 0, upAs(1), upAs(2), downAs(3)); return 4 },
		"a restart of each": func(c unfoundRig) uint32 {
			c.restart(1, 2)
			c.interval(4, 0, upAs(1), upAs(2), downAs(3))
			c.restart(1, 2)
			return 4
		},
		"a checkpoint and a restart of each": func(c unfoundRig) uint32 {
			for n := range 2 {
				c.passes(n)
			}
			c.restart(1, 2)
			return 3
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := doubtedRig(t, false, func(*replicaPlants) {})
			k := between(c)
			c.thirdBack(k + 1)
			c.reads("with disk 3 back without W", StatusOK, 7)
			c.acked(c.ch, 9)
			c.reads("after a write", StatusOK, 9)
		})
	}
}

// The run of TestAVersionInDoubtDropsOnceTheDiskItWaitedForIsBackWithoutIt and that of
// TestAnAcknowledgedVersionInDoubtWaitsForTheDiskThatHoldsIt are behaviors of the spec.
func TestConformScriptedKeptInDoubt(t *testing.T) {
	t.Parallel()
	for _, acknowledged := range []bool{false, true} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 2
		tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
		c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
		c.conformBegin()
		c.acked(c.ch, 7)
		c.interval(2, 0, upAs(1), downAs(2), upAs(3))
		c.doubted(acknowledged)
		c.thirdBack(4)
		name, fill := "scripted-doubt-dropped", byte(7)
		if acknowledged {
			name, fill = "scripted-doubt-found", 8
		}
		c.reads("with disk 3 back", StatusOK, fill)
		conformWrite(t, name, c.rcluster)
	}
}

// passes has disk n+1 take a checkpoint past every record it holds, by writes to other chunks.
func (c unfoundRig) passes(n int) {
	c.t.Helper()
	st := c.reps[n].Store()
	at := st.log.DurableLSN()
	for i := range uint32(8) {
		c.call(n, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
		c.until(c.write(pg0, chunkIn(pg0, 1, 1+i), 0, bytes.Repeat([]byte{0x44}, core.BlockSize)))
		c.runFor(200_000)
	}
	if st.replayLSN < at {
		c.t.Fatalf("disk %d's replay starts at %d, before %d", n+1, st.replayLSN, at)
	}
}

// W was acknowledged: disk 3 held it whole all along. It waits for disk 3, through another interval without it, and is served.
func TestAnAcknowledgedVersionInDoubtWaitsForTheDiskThatHoldsIt(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, set func(*replicaPlants)) unfoundRig {
		c := doubtedRig(t, true, set)
		c.interval(4, 0, upAs(1), upAs(2), downAs(3))
		return c
	}
	c := run(t, func(*replicaPlants) {})
	c.reads("with disk 3 still down", StatusUnfound, 0)
	c.thirdBack(5)
	c.reads("with disk 3 back", StatusOK, 8)

	planted := run(t, func(p *replicaPlants) { p.dropsUnproved = true })
	planted.thirdBack(5)
	planted.reads("planted: dropped with no proof, with disk 3 back", StatusUnfound, 0)
}

// Disk 3 comes back past a lost record that may have held W: it proves nothing, and W, acknowledged, is not rolled back to X.
func TestADiskPastALostRecordProvesNoVersionInDoubtUnacknowledged(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := doubtedRig(t, true, func(p *replicaPlants) { p.lostCounts = planted })
		c.onto(3, upAs(3))
		c.loseTop(3, c.top(3, c.ch))
		c.restart(3)
		c.thirdBack(4)
		if planted {
			c.reads("planted: taken at its word", StatusOK, 7)
		} else {
			c.reads("with disk 3 back past a lost record", StatusUnfound, 0)
		}
	}
}

// Y, a block of 9s, was acknowledged on disks 1 and 3 before W, and rotted on disk 3: it comes back with neither whole. That no client
// heard OK for W is true, but to go back to what it holds would lose Y. So W stays, unfound, and a give-up brings Y back from disk 1.
func TestADiskThatDoubtsAnOlderWriteProvesNoVersionUnacknowledged(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
		c.plant(func(p *replicaPlants) { p.doubterProves = planted })
		c.interval(2, 0, upAs(1), downAs(2), upAs(3))
		c.acked(c.ch, 9)
		y := c.top(3, c.ch).LBA
		c.doubted(false)
		c.s.Node(2).Disk(0).StickyBad(y, y, sim.DamageRead)
		c.restart(3)
		c.thirdBack(4)
		if planted {
			c.reads("planted: back to what disk 3 holds", StatusOK, 7)
			continue
		}
		c.reads("with disk 3 back without W, Y rotten there", StatusUnfound, 0)
		c.giveUp(5)
		c.reads("after a give-up", StatusOK, 9)
	}
}

// The decision that kept W fixes it like any other (keptInDoubtForGood): the chunk stays unfound with X whole on every disk.
func TestKeptInDoubtForGoodLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	c := doubtedRig(t, false, func(p *replicaPlants) { p.keptInDoubtForGood = true })
	c.thirdBack(4)
	c.reads("planted: with disk 3 back without W", StatusUnfound, 0)
	c.giveUp(5)
	c.reads("after a give-up", StatusOK, 7)
}

// W reached disk 1 alone, and was kept from its copy there and read, with disk 3 down. Disk 1 goes down as disk 3 comes back: its
// word that no client heard OK is not enough, as one read W, so W is not rolled back to X and waits for disk 1. Nor is it where no
// table records that the interval which served W activated (#590).
func TestAVersionAClientReadIsNotDroppedThoughNeverAcknowledged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ unrecorded, dropsServed, unrecordedIsNever bool }{
		{}, {dropsServed: true}, {unrecorded: true}, {unrecorded: true, unrecordedIsNever: true},
	} {
		c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
		c.plant(func(p *replicaPlants) {
			p.noRecovery, p.dropsServed, p.unrecordedIsNever = true, tc.dropsServed, tc.unrecordedIsNever
		})
		c.interval(2, 0, upAs(1), downAs(2), upAs(3))
		c.wOnPrimary()
		c.drop = nil
		c.s.Partition(0, 2, false)
		if tc.unrecorded {
			heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(2), downAs(3))
			c.untilActive()
		} else {
			c.interval(3, 0, upAs(1), upAs(2), downAs(3))
		}
		c.reads("with W whole on disk 1", StatusOK, 8)
		if tc.unrecorded {
			c.activations = nil
		}
		c.s.Heal(0, 2)
		c.plant(func(p *replicaPlants) { p.noRecovery = false })
		c.interval(4, 0, downAs(1), upAs(2), upAs(3))
		if tc.dropsServed || tc.unrecordedIsNever {
			c.reads("planted: dropped though read", StatusOK, 7)
			continue
		}
		c.reads("with disk 1, which served W, down", StatusUnfound, 0)
		c.interval(5, 0, upAs(1), upAs(2), upAs(3))
		c.reads("with disk 1 back", StatusOK, 8)
	}
}

// W, in doubt, is found on disk 3, which the PG left, and lands on the primary while disk 2 has no room for it. Disk 2 still says that
// nobody read W, which may drop it later, so the primary refuses reads of the chunk for that interval and asks for the next at
// once, which serves it though disk 2 has no copy yet.
func TestAVersionFoundAfterItWasInDoubtIsReadOnlyInTheNextInterval(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newUnfoundRig(t, upAs(1), upAs(2), Member{Disk: 3, Leaving: true})
		c.plant(func(p *replicaPlants) { p.servesUnproved = planted })
		c.until(c.write(pg0, c.ch, core.ChunkSize-core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize)))
		c.interval(2, 0, upAs(1), downAs(2), Member{Disk: 3, Leaving: true})
		c.rotRecord(0, c.wOnPrimary(3)[0])
		c.restart(1)
		c.drop = nil
		heldReplyTable(c.rcluster, 3, false, both...)
		step := func(what string, done func() bool) {
			t.Helper()
			for i := 0; !done(); i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatal(what)
				}
			}
		}
		r := c.reps[0]
		full := func() {
			c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.disk(2).noSpace = max(ctx.Now, 1) })
		}
		step("the chunk is never read from disk 3", func() bool { return len(r.recs) > 0 && r.recs[0].from == 3 })
		full()
		step("the copy never lands on disk 1", func() bool { return len(r.recs) == 0 })
		if c.listed(0, c.ch).Whole != MakeVersion(2, 1) || !c.unserved(2) {
			t.Fatalf("disk 1 holds %+v and disk 2 %+v, want W whole, and listed as never served", c.listed(0, c.ch), c.listed(1, c.ch))
		}
		// Past the restart wait of disk 1, which refuses every read.
		st, from := StatusRefused, c.s.Time()
		for st == StatusRefused && c.s.Time() < from+10_000_000 && c.unserved(2) {
			st, _ = readBlock(c.rcluster, c.ch)
			full()
			c.runFor(RetryAfter)
		}
		if want := map[bool]Status{false: StatusRefused, true: StatusOK}[planted]; st != want {
			t.Fatalf("planted %v: while disk 2 says that W was never served it reads as status %v, want %v", planted, st, want)
		}
		if planted {
			continue
		}
		step("disk 1 never asks for the next interval", func() bool { return r.leads[r.lead(pg0)].asked })
		full()
		c.interval(4, 0, both...)
		if c.unserved(2) || c.listed(1, c.ch).ListedIn != 4 {
			t.Fatalf("disk 2 holds %+v, want W listed, and no more as never served", c.listed(1, c.ch))
		}
		c.reads("in the next interval, disk 2 without a copy", StatusOK, 8)
	}
}

// unserved reports whether disk d lists the chunk for a version its decision says no client was served.
func (c unfoundRig) unserved(d uint32) bool {
	return c.reps[d-1].Store().Index().Unserved(testPool, c.ch, c.listed(int(d-1), c.ch))
}

// Disk 1, alone in interval 3, is the only one whose decision says that W was never served. It finds the record it tore marked in its log at
// each restart, before and after a checkpoint, and still says so.
func TestARestartKeepsThatAVersionInDoubtWasNeverServed(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
		c.interval(2, 0, upAs(1), downAs(2), upAs(3))
		c.rotRecord(0, c.wOnPrimary()[0])
		c.restart(1)
		c.drop = nil
		c.s.Partition(0, 2, false)
		c.publish(c.next(func(t *Table) { t.Pools[0].MinLive = 1 }), true)
		c.interval(3, 0, upAs(1), downAs(2), downAs(3))
		if checkpoint {
			c.passes(0)
		}
		c.restart(1)
		c.restart(1)
		if !c.unserved(1) {
			t.Fatalf("checkpoint %v: restarted, disk 1 no longer says that W was never served", checkpoint)
		}
		c.thirdBack(4)
		c.reads("with disk 3 back without W", StatusOK, 7)
	}
}

// Decision 42 kept 41.8, unfound, and marked its listing on A as of a version never served: what C, back in 43, says decides.
func TestTheKeepRuleOverAVersionNeverServed(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	says := func(whole, doubt uint64) []ChunkPeer {
		return []ChunkPeer{{Chunk: ch, Whole: whole, Logged: whole, Doubt: doubt}}
	}
	marked := []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Listed: true, Kept: v41(8), Doubt: v41(8)}}
	unmarked := []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Listed: true, Kept: v41(8)}}
	older := []ChunkPeer{{Chunk: ch, Whole: MakeVersion(40, 7), Logged: MakeVersion(40, 7), Listed: true, Kept: MakeVersion(40, 8), Doubt: MakeVersion(40, 8)}}
	for _, tc := range []struct {
		name    string
		a, c    peerReply
		kept    uint64
		unfound bool
	}{
		{"C was up in 41 and lacks it", peerReply{chunks: marked}, peerReply{decided: 41, chunks: says(v41(7), 0)}, v41(7), false},
		{"a listing with no mark, as an older build's", peerReply{chunks: unmarked}, peerReply{decided: 41, chunks: says(v41(7), 0)}, v41(8), true},
		{"such a listing, and C was up in 42 and lacks its decision", peerReply{chunks: unmarked}, peerReply{decided: 41, chunks: says(v41(7), 0)}, v41(7), false},
		{"C persisted a decision after the version's interval that kept less", peerReply{chunks: older}, peerReply{decided: 41, chunks: says(MakeVersion(40, 7), 0)}, MakeVersion(40, 7), false},
		{"C persisted none since before 41", peerReply{chunks: marked}, peerReply{decided: 40, chunks: says(MakeVersion(40, 9), 0)}, v41(8), true},
		{"C answers lost", peerReply{chunks: marked}, peerReply{decided: 41, lost: true, chunks: says(v41(7), 0)}, v41(8), true},
		{"C has it in doubt", peerReply{chunks: marked}, peerReply{decided: 41, chunks: says(v41(7), v41(8))}, v41(8), true},
		{"C has an older one in doubt, which may have been acknowledged", peerReply{chunks: marked}, peerReply{decided: 41, chunks: says(v41(6), v41(7))}, v41(8), true},
		{"C holds it", peerReply{chunks: marked}, peerReply{decided: 41, chunks: says(v41(8), 0)}, v41(8), false},
	} {
		tc.a.disk, tc.a.decided, tc.c.disk = 1, 42, 3
		older := tc.name == "a listing with no mark, as an older build's"
		var down []uint32
		if older {
			down = []uint32{3}
		}
		_, got := keep(keepEntry(map[uint32][]uint32{42: down}), []peerReply{tc.a, tc.c}, nil, nil, replicaPlants{})
		if len(got) != 1 || got[0].kept != tc.kept || got[0].unfound != tc.unfound || got[0].unserved && older {
			t.Errorf("%s: decided %+v, want %#x unfound %v", tc.name, got, tc.kept, tc.unfound)
		}
	}
}
