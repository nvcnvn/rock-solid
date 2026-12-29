package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A primary whose interval no table records yet answers nobody. It reports the interval again every RetryAfter, as its report or the table may be lost, and at once
// to a new leader. The table that records it has it answer what waited, and the same table once more changes nothing.
func TestAPrimaryReportsItsIntervalUntilATableRecordsIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.unrecorded = true
	c.publish(c.next(func(tbl *Table) { setInterval(tbl, pg0, 2) }), false)
	reported := func() bool {
		return slices.ContainsFunc(c.activations, func(a PGReport) bool { return a.PG == pg0 && a.Interval == 2 })
	}
	for i := 0; !reported(); i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("interval 2 never reported")
		}
	}
	id := c.write(pg0, chunkIn(pg0, 1, 0), 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.activations = nil
	c.runFor(RetryAfter + 100_000)
	if !reported() {
		t.Error("the report, lost, is not sent again")
	}
	c.activations = nil
	c.call(c.primary(pg0), func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetAuthority(ctx, core.NodeID{Node: 9}, out)
	})
	if !reported() {
		t.Error("a new leader hears of the interval only with the next retry")
	}
	if _, ok := c.cl.replies[id]; ok || c.active() {
		t.Fatal("interval 2 serves before a table records it")
	}
	next := cloneTable(c.table)
	next.Epoch++
	next.Entry(pg0).Activated = 2
	c.publish(next, true)
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write that waited is answered %+v", rp)
	}
	c.activations = nil
	c.publish(next, false)
	c.runFor(3 * RetryAfter)
	if !c.active() || reported() {
		t.Errorf("after the same table again: active %v, reported again %v", c.active(), reported())
	}
}

// V, 8s, is acknowledged on disks 1 and 3 in interval 2, which a table records active. Interval 3, of the same two, persists its decision and reports it, and serves nobody:
// the report reaches the leader only once interval 4 began, of disks 1 and 2, with disk 3 cut off. Disk 1 restarted and forgot decision 3 without a word (#587). The
// table that records 3 comes once interval 4's peering heard 0, 1 or both of the answers it asks for, the last before it decides. No table shows then that disk 1's answer is short of a decision but the one interval 4
// decides by, so the PG waits for disk 3. With judgedOnArrival (epoch's neg-judged-on-arrival) disk 1's answer stands, and V is gone from every disk.
func TestATableBetweenAnAnswerAndTheDecisionTakesNoAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		forgets   bool
		heard     int
		onArrival bool
	}{{true, 0, false}, {true, 1, false}, {true, 2, false}, {false, 1, false}, {false, 2, false}, {true, 1, true}, {true, 2, true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			tbl := rtable(1, 2)
			tbl.Pools[0].Replicas = 2
			tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
			c := unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.Plants.DecisionDropped = tc.forgets }), ch: chunkIn(pg0, 1, 0)}
			c.plant(func(p *replicaPlants) { p.judgedOnArrival = tc.onArrival })
			until := func(what string, ok func() bool) {
				t.Helper()
				for i := 0; !ok(); i++ {
					if i > 1_000_000 || !c.step() {
						t.Fatalf("never: %s", what)
					}
				}
			}
			c.acked(c.ch, 7)
			c.interval(2, 0, upAs(1), downAs(2), upAs(3))
			c.acked(c.ch, 8)
			c.publish(c.next(func(*Table) {}), true)
			c.unrecorded = true
			heldReplyTable(c.rcluster, 3, false, upAs(1), downAs(2), upAs(3))
			until("interval 3 reported", func() bool {
				return slices.ContainsFunc(c.activations, func(a PGReport) bool { return a.PG == pg0 && a.Interval == 3 })
			})
			if tc.forgets {
				c.tearNewest(1, 2, disklog.EntryDecision)
			}
			c.restart(1)
			c.s.Partition(0, 2, false)
			c.s.Partition(1, 2, false)
			late := c.activations
			if tc.heard > 0 {
				c.activations = nil
			}
			if tc.heard == 1 {
				c.unsent(KindPeerReply, 2, 1)
			}
			heldReplyTable(c.rcluster, 4, false, upAs(1), upAs(2), downAs(3))
			if tc.heard > 0 {
				until("the answers", func() bool { return c.hears(c.reps[0], 1) && (tc.heard == 1 || c.hears(c.reps[0], 2)) })
				if pr := c.reps[0].leads[c.reps[0].lead(pg0)].peer; pr.heard != (tc.heard == 2) || pr.decided {
					t.Fatalf("every answer heard: %v, decided: %v", pr.heard, pr.decided)
				}
				c.activations = append(late, c.activations...)
				c.publish(c.next(func(*Table) {}), false)
				c.drop = nil
			}
			if e := c.table.Entry(pg0); e.Activated != 3 || e.Interval != 4 {
				t.Fatalf("the table is %+v, want interval 3 recorded in 4", e)
			}
			c.unrecorded = false
			c.runFor(40 * RetryAfter)
			if waits := tc.forgets && !tc.onArrival; c.active() == waits {
				t.Errorf("with disk 3 down interval 4 is active: %v", c.active())
			}
			c.s.Heal(0, 2)
			c.s.Heal(1, 2)
			heldReplyTable(c.rcluster, 5, true, upAs(1), upAs(2), upAs(3))
			c.runFor(100 * RetryAfter)
			if st, b := readBlock(c.rcluster, c.ch); (st != StatusOK || b[0] != 8) != tc.onArrival {
				t.Errorf("V, acknowledged as 8s, reads %v %v with every disk up; want it lost: %v", st, b[:min(1, len(b))], tc.onArrival)
			}
		})
	}
}

// W, 2s, is on both up members of interval 2 and each said so, but waits behind 1s, whose word from disk 3 was lost; 3s is on disk 1 alone. Interval 3 decides to keep 3s and never activates. Interval 4 keeps 3s too and
// lists disk 3, and answers W as it activates. The table it waited for no longer names interval 2, whose members say that W is on two disks: the check of
// acknowledged copies remembers them. The clients of 1s and 3s, which no other disk is known to hold, are refused.
func TestAWriteEveryMemberLoggedIsAnsweredOnceTheTableRecordsALaterInterval(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	write := func(fill byte) core.RequestID {
		id := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{fill}, core.BlockSize))
		c.runFor(RetryAfter / 4)
		return id
	}
	var first, said uint64
	c.drop = func(n int, a *core.Action) bool {
		var rp Response
		if n != 2 || a.Kind != core.ActNetSend || a.Peer.Node != 0 || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindAck || DecodeResponse(a.Msg.Inline(), 0, &rp) != nil {
			return false
		}
		if first == 0 {
			first = rp.Version
		}
		said = max(said, rp.Version)
		return rp.Version == first
	}
	ones, w := write(1), write(2)
	c.s.Partition(0, 2, false)
	threes := write(3)
	_, answered := c.cl.replies[w]
	if said != first+1 || answered {
		t.Fatalf("disk 3 acknowledged up to %#x after %#x, W answered %v", said, first, answered)
	}
	c.unsent(KindPersistAck, 2, 1)
	c.idles(3, upAs(1), upAs(2), downAs(3))
	c.s.Heal(0, 2)
	heldReplyInterval(c.rcluster, 4, upAs(1), downAs(2), upAs(3))
	if got := [3]Status{c.reply(ones).Status, c.reply(w).Status, c.reply(threes).Status}; got != [3]Status{StatusRefused, StatusOK, StatusRefused} {
		t.Fatalf("1s, W and 3s are answered %v", got)
	}
	if err := x.errs[invAckCopies]; err != nil {
		t.Error(err)
	}
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 3 {
		t.Errorf("the block reads %v %v, want the 3s interval 4 kept", st, b[:min(1, len(b))])
	}
}
