package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// readStatus reads a byte of ch through pg's primary and returns the reply's status.
func (c *rcluster) readStatus(pg core.PGID, ch core.ChunkID) Status {
	c.t.Helper()
	id := c.read(pg, ch, 0, 1, c.primary(pg))
	c.until(id)
	return c.reply(id).Status
}

// A grantor that adopted a newer table refuses to renew a holder that reports an older one, so the holder's lease on it lapses within a lease and its primary serves no reads, while it still takes writes; once the holder holds the table, the grantor renews and reads resume.
func TestAPrimaryReadsOnlyWithALeaseFromEveryUpMember(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read with every lease: %v", st)
	}
	newer := c.next(func(t *Table) {})
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, newer, out) })
	c.runFor(lease.DefaultConfig.Lease + 100_000)
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read without disk 3's lease: %v", st)
	}
	if c.fetch[0] != newer.Epoch {
		t.Fatalf("the refused holder fetched epoch %d", c.fetch[0])
	}
	w := c.write(pg0, ch, 0, []byte{7})
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("a write without disk 3's lease: %+v", rp)
	}
	c.publish(newer, false)
	c.runFor(lease.DefaultConfig.Heartbeat + 200_000)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read once the holder holds the table: %v", st)
	}
}

// A member marked down in a new interval is no longer a grantor the primary needs once it has re-peered.
func TestAMemberMarkedDownGrantsNoLeaseThePrimaryNeeds(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 2, false)
	c.runFor(lease.DefaultConfig.Lease + 100_000)
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read with disk 3 cut off and up: %v", st)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read once disk 3 is down: %v", st)
	}
}

// A primary serves no reads in an interval with fewer than min_live live members, though it needs no lease there; maintenance counts as live.
func TestAPrimaryBelowMinLiveServesNoReads(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown); mark(t, pg0, 3, MarkMaint) }), true)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read with a member in maintenance: %v", st)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read with one live member under min_live 2: %v", st)
	}
}

// A primary stopped in place with its clocks frozen sees no Resumed; the heartbeats queued for it arrive ahead of a read sent after them, trip the step check and end its leases, so the read is refused rather than served on a lease its grantors no longer keep.
func TestHeartbeatsQueuedBehindAFrozenPauseEndTheLeasesBeforeAReadBehindThem(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read before the pause: %v", st)
	}
	c.s.Pause(0, clock.PauseFrozen, 8_000_000, false)
	c.runFor(7_000_000)
	id := c.read(pg0, ch, 0, 1, 0)
	c.until(id)
	if st := c.reply(id).Status; st != StatusRefused {
		t.Fatalf("a read queued behind the heartbeats: %v", st)
	}
	c.runFor(lease.DefaultConfig.RateGap + 50_000)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read after the new window's bound: %v", st)
	}
}

// A node that restarts grants nothing until both its clocks show one lease, so its PGs' primaries lose their leases on it until then; Resumed ends every lease a primary holds, and it reads again about rate_gap later.
func TestTheRestartWaitAndResumedStopReads(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.CrashRandom(1)
	c.s.Restart(1)
	c.runFor(lease.DefaultConfig.Lease - 10_000)
	if !c.reps[1].grantor.Waiting(lease.Now(&core.Context{Now: c.s.Node(1).Context().Now, Raw: c.s.Node(1).Context().Raw})) {
		t.Fatal("the restarted node's wait is over before a lease")
	}
	c.runFor(30_000)
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read leaning on the restarted node's forgotten grant: %v", st)
	}
	c.runFor(lease.DefaultConfig.Heartbeat + 200_000)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read after the restart wait: %v", st)
	}
	c.s.Node(0).Feed(c.loops[0], core.Event{Kind: core.EvResumed})
	if st := c.readStatus(pg0, ch); st != StatusRefused {
		t.Fatalf("a read after Resumed: %v", st)
	}
	c.runFor(lease.DefaultConfig.RateGap + 10_000)
	if st := c.readStatus(pg0, ch); st != StatusOK {
		t.Fatalf("a read rate_gap after Resumed: %v", st)
	}
}

// A restarted primary asks for no lease until both its clocks show one lease since it started, so
// the grants its old run held lapse as after a crash; it asks once its wait is over.
func TestARestartedPrimaryAsksForNoLeaseDuringItsRestartWait(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.s.CrashRandom(0)
	c.s.Restart(0)
	var during, after int
	c.onPass = func(d int, acts []core.Action) {
		if d != 0 {
			return
		}
		ctx := c.s.Node(0).Context()
		waiting := c.reps[0].grantor.Waiting(lease.Now(&core.Context{Now: ctx.Now, Raw: ctx.Raw}))
		for i := range acts {
			if a := &acts[i]; a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindLeaseRequest {
				if waiting {
					during++
				} else {
					after++
				}
			}
		}
	}
	c.runFor(lease.DefaultConfig.Lease + 500_000)
	if during != 0 || after == 0 {
		t.Fatalf("%d lease requests during the restart wait, %d after", during, after)
	}
}

// Interval 2 of PG 0 keeps disk 1 as primary, and disk 3's acknowledgments of its missing list are
// lost, so disk 1 does not activate: it holds a write but goes on serving reads of committed versions,
// answering a chunk the last peering found unfound as unfound.
func TestAPrimaryThatKeepsLeadingServesReadsWhileItPeers(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch, lost := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	l := &c.reps[0].leads[c.reps[0].lead(pg0)]
	l.kept = []keptChunk{{chunk: lost, kept: MakeVersion(1, 9), unfound: true}}
	c.drop = func(d int, a *core.Action) bool {
		return d == 2 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersistAck
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(RetryAfter)
	if c.reps[0].leads[c.reps[0].lead(pg0)].active {
		t.Fatal("disk 1 activated interval 2")
	}
	if got := c.readNow(pg0, ch, 0, 1); got[0] != 1 {
		t.Fatalf("read %v", got)
	}
	unfound := c.read(pg0, lost, 0, 1, 0)
	c.until(unfound)
	if rp := c.reply(unfound); rp.Status != StatusUnfound {
		t.Fatalf("the unfound chunk read %+v", rp)
	}
	if rp, ok := c.cl.replies[w]; ok {
		t.Fatalf("the write was answered %+v", rp)
	}
}

// Disk 1 adopts a table while it still places disk 3 at disk 2's loop, then learns disk 3's loop:
// it asks disk 3's loop for leases from then on and goes on serving reads.
func TestAPrimaryAsksAMemberLearnedAfterItsTableForALease(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	newer := c.next(func(*Table) {})
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetAddr(3, c.loops[1])
		r.SetTable(ctx, newer, out)
		r.SetAddr(3, c.loops[2])
	})
	c.publish(newer, false)
	c.runFor(lease.DefaultConfig.Lease + 500_000)
	if st := c.readStatus(pg0, chunkIn(pg0, 4, 0)); st != StatusOK {
		t.Fatalf("a read: %v", st)
	}
}

// A primary that adopts a table giving its PG to another member tells the disks peering asks so, though it leads no PG after it:
// they join the new interval at once rather than wait for the lease they granted it to run out, and the PG takes a write well
// within a heartbeat, whether the old primary stays a member, is marked down while it runs, or leaves for another disk, and
// with another table on the heels of the first, or the pool split in the same one.
func TestAPlannedPrimaryChangeWaitsForNoLease(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(e *PGEntry){
		"stays":  func(e *PGEntry) { e.Members[0], e.Members[1] = e.Members[1], e.Members[0] },
		"down":   func(e *PGEntry) { e.Members[0].Mark = MarkDown },
		"leaves": func(e *PGEntry) { e.Members = e.Members[1:] },
	} {
		for _, with := range []string{"alone", "another table after it", "its pool split in it"} {
			c := newRCluster(t, rtable(1, 2))
			c.runFor(lease.DefaultConfig.Heartbeat + 200_000)
			moved := c.s.Time()
			next, pgs := cloneTable(c.table), uint32(1)
			if with == "its pool split in it" {
				next, pgs = split(next), 2
				for i := range next.Pools[0].PGs {
					e := &next.Pools[0].PGs[i]
					e.Members = slices.Clone(e.Members)
					move(e)
				}
			} else {
				next.Epoch++
				_, e := next.entry(pg0)
				setInterval(&next, pg0, e.Interval+1)
				move(e)
			}
			c.publish(next, with != "another table after it")
			if with == "another table after it" {
				c.publish(c.next(func(*Table) {}), true)
			}
			id := c.write(pg0, chunkIn(pg0, pgs, 0), 0, []byte{7})
			c.until(id)
			if rp := c.reply(id); rp.Status != StatusOK {
				t.Fatalf("%s, %s: a write after the change: %+v", name, with, rp)
			}
			if waited := c.s.Time() - moved; waited > lease.DefaultConfig.Heartbeat/2 {
				t.Errorf("the old primary %s, %s: the PG took no write for %d µs after a table moved its primary", name, with, waited)
			}
		}
	}
}

// Every heartbeat names a table its sender adopted, not a newer one it only heard of: members take the epoch as proof.
func TestAHeartbeatNamesOnlyAnAdoptedTable(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	beats := 0
	c.onPass = func(d int, acts []core.Action) {
		for i := range acts {
			a := &acts[i]
			var hb Heartbeat
			if a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindHeartbeat || DecodeHeartbeat(a.Msg.Inline(), 0, &hb) != nil {
				continue
			}
			beats++
			if hb.Epoch > c.reps[d].table.Epoch {
				t.Errorf("disk %d heartbeats table %d and holds %d", d+1, hb.Epoch, c.reps[d].table.Epoch)
			}
		}
	}
	c.hand(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), 0)
	c.runFor(3 * lease.DefaultConfig.Heartbeat)
	if beats < 4 {
		t.Fatalf("%d heartbeats", beats)
	}
}

// Two edits on each other's heels move a PG's primary from disk 1 to disk 2, and on to disk 3 before disk 2's interval
// activates. Disks 1 and 2 both stop leading, and each member that granted either a read lease hears so, rather than wait
// for the lease to run out: the PG takes a write well within a heartbeat (#401).
func TestAPrimaryMovedTwiceAtOnceWaitsForNoLease(t *testing.T) {
	t.Parallel()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 3
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	c := newRCluster(t, tbl)
	c.runFor(lease.DefaultConfig.Heartbeat + 200_000)
	moved := c.s.Time()
	for k, order := range [][]Member{{{Disk: 2}, {Disk: 1}, {Disk: 3}}, {{Disk: 3}, {Disk: 1}, {Disk: 2}}} {
		c.publish(c.next(func(t2 *Table) {
			setInterval(t2, pg0, uint32(2+k))
			_, e := t2.entry(pg0)
			e.Members = order
		}), k == 1)
	}
	id := c.write(pg0, chunkIn(pg0, 1, 0), 0, []byte{7})
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("a write after the two moves: %+v", rp)
	}
	if waited := c.s.Time() - moved; waited > lease.DefaultConfig.Heartbeat/2 {
		t.Fatalf("the PG took no write for %d µs after its primary moved twice", waited)
	}
}

// readUnder reads the first byte of ch from node to, under table t.
func (c *rcluster) readUnder(t Table, pg core.PGID, ch core.ChunkID, to int) (Status, byte) {
	c.t.Helper()
	now := c.table
	c.table = t
	id := c.read(pg, ch, 0, 1, to)
	c.table = now
	c.until(id)
	rp := c.reply(id)
	if rp.Status != StatusOK {
		return rp.Status, 0
	}
	return rp.Status, c.cl.data[id][0]
}

// A grantor's news of the table a holder's earlier run adopted says nothing of the table its next run holds.
func TestAHeartbeatOfAnEarlierRunDoesNotEndTheNextRunsLease(t *testing.T) {
	t.Parallel()
	restartsOnAnOlderTable(t, 1)
}

// The same with a second PG the disk keeps leading, whose lease requests carry the news without the heartbeat.
func TestALeaseRequestOfAnEarlierRunDoesNotEndTheNextRunsLease(t *testing.T) {
	t.Parallel()
	restartsOnAnOlderTable(t, 4)
}

// restartsOnAnOlderTable has disk 1, of pgs PGs, adopt table 3, which takes pg0 from it, restart onto table 1, and lead pg0 again under
// table 2 before the others adopt 3: once they acknowledge a write it serves no older byte.
func restartsOnAnOlderTable(t *testing.T, pgs uint32) {
	c := newRCluster(t, rtable(pgs, 2))
	ch := chunkIn(pg0, pgs, 0)
	t1 := c.table
	t2 := c.next(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		e.Members[1], e.Members[2] = e.Members[2], e.Members[1]
	})
	c.table = t2
	t3 := c.next(func(t *Table) { t.Epoch += 2; mark(t, pg0, 1, MarkDown) }) // After the one that records t2's interval.
	c.hand(t3, 0)
	c.runFor(lease.DefaultConfig.Heartbeat + 200_000)
	c.table = t1
	c.s.CrashRandom(0)
	c.s.Restart(0)
	c.runFor(lease.DefaultConfig.Lease + 500_000)
	c.publish(t2, true)
	c.runFor(500_000)
	id := c.write(pg0, ch, 0, []byte{1})
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the first write: %+v", rp)
	}
	if st, b := c.readUnder(t2, pg0, ch, 0); st != StatusOK || b != 1 {
		t.Fatalf("the old primary's read before the move: %v, %d", st, b)
	}
	c.hand(t3, 1, 2)
	moved := c.s.Time()
	for range 60 {
		c.runFor(100_000)
		id = c.write(pg0, ch, 0, []byte{2})
		c.until(id)
		if c.reply(id).Status == StatusOK {
			break
		}
	}
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the second write: %+v", rp)
	}
	t.Logf("the new primary took a write %d µs after the move", c.s.Time()-moved)
	if err := c.oneReader(1); err != nil {
		t.Error(err)
	}
	if st, b := c.readUnder(t2, pg0, ch, 0); st == StatusOK && b != 2 {
		t.Errorf("the old primary served byte %d after 2 was acknowledged", b)
	}
}
