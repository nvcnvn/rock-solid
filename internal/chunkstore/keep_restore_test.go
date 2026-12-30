package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Every node is stopped for a metadata restore (docs/operator/how-to/backup.md), with disk 3 out and a purger's or sweeper's punch
// logged by disk 2 and not by disk 1, its primary, whose node died; a client's change may lie on the punch. Disk 2 took a
// checkpoint since, or replay would hold the punch back and the disk serve the version below as its image. Started again, disk 1
// answers but is marked down, and disk 3 is back. The restore brought the file back, and its chunk keeps its bytes on every
// disk. Planted, the punch takes the place of the version that only disk 1 holds.
func TestAPunchAStoppedDiskLoggedBeforeARestoreFreesNoChunkADownDiskHolds(t *testing.T) {
	t.Parallel()
	for _, o := range []struct {
		name                  string
		session               uint64
		write, split, planted bool
	}{
		{name: "purger", session: PurgerSession(3)},
		{name: "purger, a client's change on its punch", session: PurgerSession(3), write: true},
		{name: "purger, whose next punch is in the other half of a split", session: PurgerSession(3), split: true},
		{name: "purger, planted", session: PurgerSession(3), planted: true},
		{name: "purger, a client's change on its punch, planted", session: PurgerSession(3), write: true, planted: true},
		{name: "purger, whose next punch is in the other half of a split, planted", session: PurgerSession(3), split: true, planted: true},
		{name: "sweeper", session: SweeperSession(1)},
		{name: "sweeper, planted", session: SweeperSession(1), planted: true},
	} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			c := clusterOf(t, 3, 2)
			half := func(h uint32) core.ChunkID {
				ch := chunkIn(pg0, 1, 0)
				for core.PGIndexOf(ch.Hash(), 2) != h {
					ch.Index++
				}
				return ch
			}
			ch := half(0)
			c.handUp(func(t *Table) { setInterval(t, pg0, 2); mark(t, pg0, 3, MarkDown) })
			c.writeWhole(pg0, ch, 0, 2, 0x11)
			acked := c.newest(1, ch)
			was := SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}
			if sweeps(o.session) {
				was.Deleting = []DeletingVolume{{Pool: testPool, Volume: ch.Volume, Since: 5, Round: 5}}
			}
			c.setSessions(was, 0, 1, 2)
			c.s.Node(0).Disk(0).SetSlow(1000)
			id := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) {
				u.Session, u.Shard, u.Term = o.session, o.session&^purgerSessions, u.Incarnation
			})
			last := acked + 1
			for end := c.s.Time() + 5_000_000; c.newest(1, ch) != last; {
				if !c.step() || c.s.Time() > end {
					t.Fatalf("disk 2 never logged the punch: %+v", c.cl.replies[id])
				}
			}
			c.s.Crash(0, func(int, int, core.LBA) bool { return false })
			c.runFor(100_000)
			if o.write {
				last++
				c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
					r.st.Punch(ctx, Request{ID: 1 << 40, Pool: testPool, Chunk: ch, Off: 5 * core.BlockSize, Len: core.BlockSize, Version: last, Session: 1, Incarnation: 1, Request: 1 << 20, Oldest: 1 << 20, PGs: 1}, &r.sout)
					r.drain(ctx, out)
				})
				c.runFor(100_000)
			}
			if o.split {
				c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
					r.st.Punch(ctx, Request{ID: 1<<40 + 1<<20, Pool: testPool, Chunk: half(1), Len: core.ChunkSize, Version: MakeVersion(4, 1), Session: o.session, Incarnation: 1, Request: uint64(id) + 1, Oldest: uint64(id) + 1, PGs: 2}, &r.sout)
					r.drain(ctx, out)
				})
				c.runFor(100_000)
			}
			at := c.reps[1].st.log.DurableLSN()
			for i := uint32(1); i < 3000; i++ {
				c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
					if !r.st.checkpointing && i%200 == 1 {
						r.st.beginCheckpoint(ctx, true, &r.sout)
					}
					r.st.Punch(ctx, Request{ID: 1<<40 + uint64(i), Pool: testPool, Chunk: chunkIn(pg0, 1, 100), Len: core.BlockSize, Version: MakeVersion(3, 100+i)}, &r.sout)
					r.drain(ctx, out)
				})
				c.runFor(2_000)
			}
			if c.reps[1].st.replayLSN < at {
				t.Fatal("disk 2 took no checkpoint past the punch")
			}
			for d := range 3 {
				if c.s.Node(uint32(d)).Up() {
					c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
				}
			}
			c.s.Node(0).Disk(0).SetSlow(1)
			// A started store's first table is the restored group's.
			c.sessions = SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
			for d := range 3 {
				if !c.s.Node(uint32(d)).Up() {
					c.s.Restart(uint32(d))
				}
			}
			c.setSessions(c.sessions, 0, 1, 2)
			c.runFor(1_000_000)
			if c.newest(0, ch) != acked || c.newest(1, ch) != last {
				t.Fatal("not the state the test is about")
			}
			if rp, ok := c.cl.replies[id]; ok && rp.Status == StatusOK {
				t.Fatalf("the punch is answered %+v", rp)
			}
			if c.reps[1].Store().Stood(testPool, 0, 1) {
				t.Fatal("disk 2 says its node stood still, though it was stopped")
			}
			for _, r := range c.reps {
				r.plant.heldAboveEnded = o.planted
			}
			late := c.s.Time() + 15_000_000
			c.drop = func(d int, a *core.Action) bool { return a.Kind == core.ActNetSend && d == 2 && c.s.Time() < late }
			c.handUp(func(t *Table) {
				if o.split {
					*t = cloneTable(split(*t))
				} else {
					_, e := t.entry(pg0)
					setInterval(t, pg0, e.Interval+1)
				}
				for i := range t.Pools[0].PGs {
					pg := core.PGID{Pool: testPool, Index: uint32(i)}
					mark(t, pg, 1, MarkDown)
					mark(t, pg, 3, MarkUp)
				}
			})
			c.handUp(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, 1, MarkUp)
			})
			for d := range 3 {
				if o.split && c.reps[d].Store().ix.decidedBeforeSplit(testPool, 0, 2) {
					t.Errorf("disk %d still withholds, though it decided for its half", d+1)
				}
				for b := range uint16(2) {
					if got := c.diskBlock(d, ch, b); (got[0] == 0x11) == o.planted {
						t.Errorf("disk %d holds %#x in block %d", d+1, got[0], b)
					}
				}
			}
		})
	}
}

// Disk 2 holds an ended purger's punch back over 41.8, and disk 1, down, holds 41.8 as its newest. Disk 2 withholds the punch
// alone, so it serves 41.8 and nothing waits for disk 1.
func TestADiskThatWithholdsAPunchServesTheVersionBelowIt(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	chunks := []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(9)}}
	replies := []peerReply{
		{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8)}}},
		{disk: 2, decided: 41, chunks: chunks, images: withholdEnded(chunks, []ChunkVersion{{Chunk: ch, Version: v41(8)}, {Chunk: ch, Version: v41(9)}})},
		{disk: 3, decided: 40},
	}
	if _, got := keep(keepEntry(map[uint32][]uint32{41: {3}, 43: {1}}), replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != v41(8) || got[0].unfound {
		t.Errorf("decided %+v, want %#x, served", got, v41(8))
	}
}

// A disk withholds for a purger's punch once a restore ended the purger, and only while the punch's interval is the one it last
// decided: a live purger's, or one of an interval before, leaves a chunk to be served as any other.
func TestADiskWithholdsForAPunchOnlyOnceEndedAndInItsInterval(t *testing.T) {
	t.Parallel()
	c := clusterOf(t, 3, 2)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	live := SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}
	c.setSessions(live, 1)
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.Punch(ctx, Request{ID: 1 << 40, Pool: testPool, Chunk: chunkIn(pg0, 1, 0), Len: core.ChunkSize, Version: MakeVersion(2, 1), Session: PurgerSession(3), Incarnation: 1, Request: 1, Oldest: 1, PGs: 1}, &r.sout)
		r.drain(ctx, out)
	})
	c.runFor(100_000)
	st := c.reps[1].Store()
	if st.holdsEnded(testPool, 0, 1, 2) {
		t.Error("a live purger's punch counts as ended")
	}
	ended := live
	ended.Version, ended.Purgers = 6, 4
	c.setSessions(ended, 1)
	if !st.holdsEnded(testPool, 0, 1, 2) {
		t.Error("an ended purger's punch does not count")
	}
	if st.holdsEnded(testPool, 0, 1, 3) {
		t.Error("an ended purger's punch counts in a later interval")
	}
}
