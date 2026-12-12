package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// rebuildIndex starts an index rebuild on disk d's store as a failed run check does, and pumps it as InstallMerge does.
func (c *rcluster) rebuildIndex(d int) {
	c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.indexBroken(ctx, lsm.ErrCheck, &r.sout)
		r.st.pump(ctx, &r.sout)
		r.drain(ctx, out)
	})
}

// A write at a full disk held during the primary's rebuild is answered once the store serves, and its
// pool buffer comes back: an overwrite of live blocks OK, one adding live data NoSpace.
func TestAWriteHeldAtAFullDiskDuringARebuildIsAnsweredOnceServing(t *testing.T) {
	for _, tc := range []struct {
		name string
		off  uint32
		n    int
		want Status
		fill uint64
	}{
		{"overwrite", 3*core.BlockSize + 10, core.BlockSize, StatusOK, 910},
		{"new data", 9 * core.BlockSize, 1, StatusNoSpace, 910},
		{"control not full", 9 * core.BlockSize, 1, StatusOK, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := admitCluster(t, 90)
			ch := chunkIn(pg0, 4, 0)
			c.writeWhole(pg0, ch, 3, 2, 0xaa)
			c.settle()
			p := c.primary(pg0)
			pool := c.s.Node(uint32(p)).Pool()
			settled := pool.Live()
			c.xFills(tc.fill)
			c.rebuildIndex(p)
			st := c.reps[p].Store()
			if st.Serving() {
				t.Fatal("no rebuild")
			}
			id := c.write(pg0, ch, tc.off, make([]byte, tc.n))
			for i := 0; !st.Serving(); i++ {
				if i == 200_000 || !c.step() {
					t.Fatalf("not serving after %d steps", i)
				}
			}
			_, e := c.table.entry(pg0)
			c.publish(c.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), false)
			c.xFills(tc.fill)
			for i := 0; ; i++ {
				if _, ok := c.cl.replies[id]; ok {
					break
				}
				if i == 1_000_000 || !c.step() {
					l := c.reps[p].leads[c.reps[p].lead(pg0)]
					t.Fatalf("serving %v after %d steps, write unanswered; held %d, lead active %v asking %v peer %v", st.Serving(), i, len(l.held), l.active, l.asking, l.peer)
				}
				if i%50_000 == 0 && st.Serving() {
					c.xFills(tc.fill)
				}
			}
			rp := c.cl.replies[id]
			c.settle()
			if rp.Status != tc.want {
				t.Errorf("answered %v, want %v", rp.Status, tc.want)
			}
			if pool.Live() > settled {
				t.Errorf("primary pool live %d buffers after the answer, %d before the rebuild", pool.Live(), settled)
			}
		})
	}
}

// rebuildWhile starts an index rebuild on disk d's store and steps the cluster until it serves again, calling query
// at each step; it returns the first panic query raised and how many steps saw no index.
func (c *rcluster) rebuildWhile(d int, query func(st *Store)) (panicked any, nilIndex int) {
	c.t.Helper()
	st := c.reps[d].Store()
	c.rebuildIndex(d)
	for i := 0; !st.Serving(); i++ {
		if i == 200_000 || st.Err() != nil {
			c.t.Fatalf("not serving %d steps into the rebuild: %v", i, st.Err())
		}
		if st.Index() == nil {
			nilIndex++
		}
		func() {
			defer func() {
				if r := recover(); r != nil && panicked == nil {
					panicked = r
				}
			}()
			query(st)
		}()
		c.step()
	}
	return panicked, nilIndex
}

// Node facts read each member PG's decided interval as r.Store().Decided (node/facts.go members), in any
// phase of the store: an index rebuild must not crash the loop that answers facts.
func TestFactsDecidedDuringARebuildDoesNotPanic(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.writeWhole(pg0, chunkIn(pg0, 4, 0), 2, 1, 0xaa)
	p := c.primary(pg0)
	panicked, nilIndex := c.rebuildWhile(p, func(st *Store) { _ = st.Decided(testPool, pg0.Index, 4) })
	if panicked != nil {
		t.Fatalf("rebuilding (%d steps with no index), facts' Decided panicked: %v", nilIndex, panicked)
	}
}

// Node facts list the blocks left unrepaired (node/facts.go, and RepairStats). While the index rebuilds the list stands
// as it was: no lookup in an index that is missing or half replayed, which maps the rotten block nowhere yet and would
// drop it. Once serving, the rebuilt index decides, as after a restart.
func TestUnrepairedDuringARebuildNeitherPanicsNorForgets(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	for d := range 3 {
		c.rotAt(d, ch, 2, 0)
	}
	p := c.primary(pg0)
	c.until(c.read(pg0, ch, 2*core.BlockSize, core.BlockSize, p))
	c.settle()
	st := c.reps[p].Store()
	if len(st.Unrepaired()) != 1 {
		t.Fatalf("unrepaired %+v, want the rotten block", st.Unrepaired())
	}
	forgot := 0
	panicked, nilIndex := c.rebuildWhile(p, func(st *Store) {
		if len(st.Unrepaired()) != 1 {
			forgot++
		}
	})
	if panicked != nil || forgot > 0 {
		t.Errorf("rebuilding (%d steps with no index), Unrepaired panicked %v and listed the rotten block no more at %d steps", nilIndex, panicked, forgot)
	}
}

// startRebuild fails the next flush's run check and writes chunkC until the store stops serving to rebuild its index.
func (h *harness) startRebuild() {
	h.t.Helper()
	h.s.plant.failCheck = true
	for i := 0; h.s.Serving(); i++ {
		if i == 200 {
			h.t.Fatal("200 writes and no rebuild")
		}
		h.write(chunkC, 0, []byte{byte(i)}, 0)
		h.step()
	}
}

// A give-up dropping every chunk of PG 0 reaches a disk while its index rebuilds, before the manifest loads: once the store serves, the disk queues
// and sends the drop of the chunk it holds of the given-up interval, rather than a drop list read from no index or a
// half-replayed one, which the next table would never revisit.
func TestAGiveUpAdoptedDuringARebuildDropsOnceTheStoreServes(t *testing.T) {
	h := newRecoveryHarness(t)
	g := core.ChunkID{Volume: 1, Inode: 7, Index: 9}
	h.sync(h.memberWrite(g, 0, 1, MakeVersion(3, 1), 1))
	h.startRebuild()
	for h.s.Index() != nil {
		if !h.step() {
			t.Fatal("the rebuild never drops the index")
		}
	}
	r := &Replica{st: h.s, table: Table{Epoch: 2, Pools: []PoolTable{{ID: testPool, PGs: []PGEntry{{Interval: 5,
		GiveUps: []GiveUp{{Interval: 4, All: true, Drop: true}}}}}}}}
	r.noteDrops(&Table{}, &r.table)
	for steps := 0; h.step() || !h.s.Serving(); steps++ {
		if steps == 100_000 {
			t.Fatalf("no serving after %d steps: %v", steps, h.s.Err())
		}
		r.dropGivenUp(&h.ctx)
	}
	r.dropGivenUp(&h.ctx)
	if i := slices.IndexFunc(r.drops, func(d giveUpDrop) bool { return d.chunk == g }); i < 0 || r.drops[i].id == 0 {
		t.Fatalf("drops %+v: the given-up chunk's drop is not sent", r.drops)
	}
}
