package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// landRig is rottedRun stopped at the refill's order: its own records may still be on their way to disk 1.
func landRig(t *testing.T, set func(*replicaPlants)) unfoundRig {
	t.Helper()
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Leaving: true}}
	c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
	c.plant(set)
	c.acked(c.ch, 7)
	c.acked(c.ch, 8)
	c.plant(func(p *replicaPlants) { p.noRecovery = true })
	c.rotAt(0, c.ch, 0, sim.DamageRead)
	c.restart(1)
	c.onto(2, both...)
	c.loseTop(2, c.top(2, c.ch))
	c.restart(2)
	c.plant(func(p *replicaPlants) { p.noRecovery = false })
	c.loseCopies()
	heldReplyTable(c.rcluster, 3, false, both...)
	return c
}

func (c unfoundRig) inFlight() bool {
	st := c.reps[0].Store()
	ci, ok := st.chunkOf[PoolChunk{testPool, c.ch}]
	return ok && slices.ContainsFunc(st.chunks[ci].pending, func(oi int32) bool { return st.ops[oi].req.Recover && st.ops[oi].left > 0 })
}

func (c unfoundRig) untilInFlight() {
	c.t.Helper()
	for i := 0; !c.inFlight(); i++ {
		if i > 1_000_000 || !c.step() {
			c.t.Fatal("the refill's own records are never on their way")
		}
	}
}

// checkpoint1 has disk 1 take a checkpoint, which ends as later writes follow it. The chunk's held copy keeps the replay before it.
func (c unfoundRig) checkpoint1() {
	c.t.Helper()
	st := c.reps[0].Store()
	n := st.log.DurableLSN()
	for i := range uint32(6) {
		c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
		c.until(c.write(pg0, chunkIn(pg0, 1, 1+i), 0, bytes.Repeat([]byte{0x44}, core.BlockSize)))
		c.runFor(200_000)
	}
	if ci, ok := st.chunkOf[PoolChunk{testPool, c.ch}]; st.replayLSN < n && !(ok && len(st.chunks[ci].pending) > 0) {
		c.t.Fatalf("a checkpoint has the replay start past %d, not past %d", st.replayLSN, n)
	}
}

func (c unfoundRig) rebuild1() {
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.indexBroken(ctx, lsm.ErrCheck, &r.sout)
		r.st.pump(ctx, &r.sout)
		r.drain(ctx, out)
	})
}

func (c unfoundRig) serve1() {
	c.t.Helper()
	for i := 0; c.reps[0].Store().phase != serving; i++ {
		if i > 1_000_000 || !c.step() {
			c.t.Fatal("disk 1 does not serve again")
		}
	}
}

func (c unfoundRig) write1() {
	c.t.Helper()
	id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of block 1 answered %+v", rp)
	}
	c.settle()
}

// each order ends with disk 3, which the PG left, cut off; want is block 0 with disk 1 leading, then with disk 2, 0 for no answer.
var landOrders = map[string]struct {
	run  func(c unfoundRig)
	want byte
}{
	"not-durable": {func(c unfoundRig) {
		c.untilInFlight()
		c.cutOff3()
		c.onto(4, both...)
	}, 8},
	"not-durable-two-intervals": {func(c unfoundRig) {
		c.untilInFlight()
		c.cutOff3()
		heldReplyTable(c.rcluster, 4, false, both...)
		heldReplyTable(c.rcluster, 5, false, Member{Disk: 2}, Member{Disk: 1})
		c.drop = nil
		c.untilActive()
	}, 8},
	"not-durable-given-up": {func(c unfoundRig) {
		c.untilInFlight()
		c.cutOff3()
		c.giveUpGated(4)
		c.runFor(3 * RetryAfter)
		c.write1()
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"table-twice": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		was := cloneTable(c.table)
		heldReplyTable(c.rcluster, 4, false, both...)
		for _, tb := range []Table{was, c.table} {
			c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, tb, out) })
		}
		c.drop = nil
		c.untilActive()
	}, 8},
	"checkpoint-while-gated": {func(c unfoundRig) {
		c.untilGated(0)
		c.checkpoint1()
		c.cutOff3()
		c.onto(4, both...)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"checkpoint-after-landing": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.onto(4, both...)
		c.checkpoint1()
		c.write1()
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"rebuild-while-gated": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.rebuild1()
		c.serve1()
		c.onto(4, both...)
	}, 8},
	"rebuild-while-gated-given-up": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.rebuild1()
		c.giveUpGated(4)
		c.runFor(3 * RetryAfter)
		c.serve1()
		c.write1()
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"rebuild-in-flight": {func(c unfoundRig) {
		c.untilInFlight()
		c.cutOff3()
		c.rebuild1()
		c.serve1()
		c.onto(4, both...)
	}, 8},
	"rebuild-after-landing": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.onto(4, both...)
		c.write1()
		c.rebuild1()
		c.serve1()
		c.onto(5, both...)
	}, 8},
	"write-held": {func(c unfoundRig) {
		c.untilGated(0)
		id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
		c.runFor(RetryAfter / 2)
		c.cutOff3()
		c.onto(4, both...)
		c.until(id)
		c.runFor(3 * RetryAfter)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"punch-held": {func(c unfoundRig) {
		c.untilGated(0)
		id := c.update(c.pgFields(pg0), c.ch, core.BlockSize, nil, core.BlockSize, nil)
		c.runFor(RetryAfter / 2)
		c.cutOff3()
		c.onto(4, both...)
		c.until(id)
		c.runFor(3 * RetryAfter)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"punched-after": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.onto(4, both...)
		c.until(c.update(c.pgFields(pg0), c.ch, 0, nil, core.ChunkSize, nil))
		c.settle()
		c.overwrite()
		c.restart(1)
		c.onto(5, both...)
	}, 9},
	"snapshot-after": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.onto(4, both...)
		c.runFor(3 * RetryAfter)
		y := c.newest(0, c.ch)
		c.until(c.update(c.pgFields(pg0), c.ch, 0, bytes.Repeat([]byte{9}, core.BlockSize), 0, func(u *Update) { u.Snapshot = 5 }))
		c.settle()
		c.restart(1)
		c.onto(5, both...)
		c.runFor(3 * RetryAfter)
		for d := range 2 {
			if e, ok := c.reps[d].Store().Index().LookupAt(testPool, c.ch, 0, 4); !ok || e.Version != y {
				c.t.Errorf("disk %d: the snapshot maps block 0 at %+v, not at Y %#x", d+1, e, y)
			}
		}
	}, 9},
	"stale-primary-back-after-a-write": {func(c unfoundRig) {
		c.untilGated(0)
		c.s.Partition(0, 1, false)
		c.s.Partition(0, 2, false)
		t := c.next(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, 4)
			e.Members = []Member{{Disk: 2}, {Disk: 3}}
		})
		c.table, c.drop = t, nil
		for d := 1; d < 3; d++ {
			c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, t, out) })
		}
		c.untilActive()
		c.runFor(6 * RetryAfter)
		c.overwrite()
		c.s.Heal(0, 1)
		c.onto(5, both...)
		c.cutOff3()
	}, 9},
	"split": {func(c unfoundRig) {
		c.untilGated(0)
		c.cutOff3()
		c.publish(splitLeft(c.next(func(*Table) {})), false)
		c.drop = nil
		c.untilActive()
	}, 8},
}

// splitLeft is split, each half naming the disks its parent left, as placement has it.
func splitLeft(t Table) Table {
	s := cloneTable(split(t))
	for i := range s.Pools[0].PGs {
		s.Pools[0].PGs[i].Left = slices.Clone(t.Pools[0].PGs[i/2].Left)
	}
	return s
}

func (c unfoundRig) half() core.PGID {
	return core.PGID{Pool: testPool, Index: core.PGIndexOf(c.ch.Hash(), uint32(len(c.table.Pools[0].PGs)))}
}

func (c unfoundRig) block0() (Status, byte) {
	c.t.Helper()
	pg := c.half()
	id := c.read(pg, c.ch, 0, core.BlockSize, c.primary(pg))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		return rp.Status, 0
	}
	return StatusOK, c.cl.data[id][0]
}

func TestReviewACopyLandsWhateverEndsItsInterval(t *testing.T) {
	t.Parallel()
	for name, x := range landOrders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := landRig(t, func(*replicaPlants) {})
			x.run(c)
			c.runFor(6 * RetryAfter)
			st, b := c.block0()
			if b != x.want {
				t.Errorf("block 0 reads as status %v, byte %d, want %d; disk 1 holds %+v", st, b, x.want, c.listed(0, c.ch))
			}
			pg := c.half()
			c.publish(c.next(func(t *Table) {
				_, e := t.entry(pg)
				setInterval(t, pg, e.Interval+1)
				e.Members = []Member{{Disk: 2}, {Disk: 1}}
			}), false)
			c.untilActive()
			c.runFor(6 * RetryAfter)
			if st, b := c.block0(); b != x.want {
				t.Errorf("with disk 2 leading block 0 reads as status %v, byte %d, want %d", st, b, x.want)
			}
		})
	}
}

// The log fails the refill's own records, or the node dies before they are durable: nothing is mapped, and the chunk ends unfound
// or as Y once disk 3 is back, never as X.
func TestReviewACopyThatNeverGotDurableIsNotServed(t *testing.T) {
	t.Parallel()
	for _, crash := range []bool{false, true} {
		c := landRig(t, func(*replicaPlants) {})
		if !crash {
			for i := 0; len(c.reps[0].recs) == 0; i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatal("no recovery")
				}
			}
			c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
		}
		c.untilInFlight()
		c.cutOff3()
		heldReplyTable(c.rcluster, 4, false, both...)
		c.drop = nil
		if !crash {
			c.runFor(RetryAfter)
		}
		c.restart(1)
		heldReplyTable(c.rcluster, 5, false, both...)
		c.untilActive()
		c.runFor(6 * RetryAfter)
		if st, b := c.block0(); st == StatusOK {
			t.Errorf("crash %v: reads byte %d though no disk holds Y", crash, b)
		}
		c.s.Heal(0, 2)
		c.s.Heal(1, 2)
		c.runFor(12 * RetryAfter)
		if st, b := c.block0(); b != 8 {
			t.Errorf("crash %v: with disk 3 back block 0 reads as status %v, byte %d", crash, st, b)
		}
	}
}

// A build before the fix gave the chunk up beside the held copy, wrote block 1 and took a checkpoint or not. The new build's first
// restart then replays that log. want is whether both disks read block 0 alike afterwards.
func TestReviewALogOfAnOlderBuildAfterAGiveUp(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		c := landRig(t, func(p *replicaPlants) { p.lateCopyListed = true })
		c.untilGated(0)
		c.cutOff3()
		c.giveUpGated(4)
		c.runFor(6 * RetryAfter)
		c.write1()
		if checkpoint {
			c.checkpoint1()
		}
		c.plant(func(p *replicaPlants) { p.lateCopyListed = false })
		c.restart(1)
		c.onto(5, both...)
		c.runFor(6 * RetryAfter)
		_, first := c.block0()
		c.onto(6, Member{Disk: 2}, Member{Disk: 1})
		c.runFor(6 * RetryAfter)
		_, second := c.block0()
		if alike := first == second; alike != checkpoint {
			t.Errorf("checkpoint %v: block 0 reads %d with disk 1 leading, %d with disk 2", checkpoint, first, second)
		}
	}
}

// A failover with a hundred chunks still to refill takes no longer than with the copies left held: the interval after waits for the
// records on their way alone, which are one chunk's a target.
func TestReviewAFailoverAmongAHundredRefills(t *testing.T) {
	t.Parallel()
	run := func(late bool, primary uint32) (took core.Tick, flying int) {
		tbl := rtable(1, 1)
		tbl.Pools[0].Replicas = 2
		tbl.Pools[0].PGs[0].Members = []Member{{Disk: 2}, {Disk: 3}}
		c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
		c.plant(func(p *replicaPlants) { p.lateCopyListed = late })
		for i := range uint32(100) {
			c.writeWhole(pg0, chunkIn(pg0, 1, i), 0, 16, 7)
		}
		c.loseCopies()
		heldReplyTable(c.rcluster, 2, false, Member{Disk: 1}, Member{Disk: 2})
		st := c.reps[0]
		for i := 0; len(st.recs) == 0 || st.recs[0].req == 0; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("no refill is ordered")
			}
		}
		flying = len(st.recs)
		c.drop = nil
		at := c.s.Time()
		heldReplyTable(c.rcluster, 3, false, Member{Disk: primary}, Member{Disk: 3 - primary})
		c.untilActive()
		return c.s.Time() - at, flying
	}
	for _, primary := range []uint32{1, 2} {
		now, n := run(false, primary)
		was, _ := run(true, primary)
		t.Logf("disk %d leading: active after %d us with %d refills under way, %d us with their copies left held", primary, now, n, was)
		if now > was+was/10 {
			t.Errorf("landing the copies makes the interval start after %d us, not %d", now, was)
		}
	}
}

// The landed copy of a whole chunk lies in several records of disk 1, and one of them is lost at a restart: before the interval after
// decided, or after it, with a write since or not. Disk 1 then proves nothing of the chunk, and no block reads as X, 7, whichever disk
// leads. Without a write since, disk 2 was not refilled.
func TestReviewALandedCopyThatLostAPartServesNothingOld(t *testing.T) {
	t.Parallel()
	served, refused := 0, 0
	for _, b := range []uint16{0, 300, 600, 1023, core.BlocksPerChunk} {
		none := b == core.BlocksPerChunk
		for mode := range 4 {
			decided, written := mode&1 != 0, mode&2 != 0
			if written && !decided {
				continue
			}
			tbl := rtable(1, 1)
			tbl.Pools[0].Replicas = 2
			tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Leaving: true}}
			c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
			whole := func(fill byte) {
				for i := range 4 {
					c.writeWhole(pg0, c.ch, uint16(i)*256, 256, fill)
				}
			}
			noRecovery := func(on bool) { c.plant(func(p *replicaPlants) { p.noRecovery = on }) }
			whole(7)
			noRecovery(true)
			c.onto(2, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3, Leaving: true})
			whole(8)
			c.loseTop(2, c.top(2, c.ch))
			c.restart(2)
			noRecovery(false)
			c.loseCopies()
			heldReplyTable(c.rcluster, 3, false, both...)
			c.untilGated(0)
			if x := c.listed(0, c.ch); x.ListedIn == 0 {
				t.Fatalf("disk 1 lacks nothing: %+v", x)
			}
			c.cutOff3()
			k := uint32(4)
			noRecovery(true)
			if decided {
				c.onto(k, both...)
				k++
			} else {
				heldReplyTable(c.rcluster, k, false, both...)
				k++
			}
			if written {
				noRecovery(false)
				c.until(c.write(pg0, c.ch, 5*core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize)))
				c.settle()
			}
			if !none {
				e, ok := c.reps[0].Store().Index().Lookup(testPool, c.ch, b)
				if !ok || e.Header == 0 {
					t.Fatalf("mode %d: disk 1 maps no block %d", mode, b)
				}
				c.loseTop(1, e)
			}
			c.restart(1)
			for _, lead := range [][]Member{both, {{Disk: 2}, {Disk: 1}}} {
				c.onto(k, lead...)
				k++
				noRecovery(false)
				c.runFor(6 * RetryAfter)
				for _, rb := range []uint32{0, 299, 300, 600, 1023} {
					id := c.read(pg0, c.ch, rb*core.BlockSize, core.BlockSize, c.primary(pg0))
					c.until(id)
					if rp := c.reply(id); rp.Status != StatusOK {
						refused++
						if none {
							t.Errorf("nothing lost, decided %v, written %v: block %d is refused as status %v", decided, written, rb, rp.Status)
						}
					} else if served++; c.cl.data[id][0] != 8 {
						t.Errorf("record of block %d lost, decided %v, written %v: block %d reads %d with no error", b, decided, written, rb, c.cl.data[id][0])
					}
				}
			}
		}
	}
	t.Logf("%d reads served, %d refused", served, refused)
}
