package chunkstore

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const invPlaces = "a write's place in line ends once its client was not heard of for turnFor, and the line holds at most maxTurns"

// drawnPool is the size of the pool seed's run takes for its nodes', 0 for their own: one so small in one seed of four that its few
// writes, of up to three blocks, pass their share of it, and nearly each beside another waits.
func drawnPool(seed uint64) int {
	if seed%4 != 3 {
		return 0
	}
	return clientShare * core.BlockSize * []int{2, 4}[seed/4%2]
}

func drawShare(seed uint64, set *sim.Settings) {
	if n := drawnPool(seed); n != 0 {
		set.Share = func(frame []byte, _ int) int { return WriteShare(frame, n) }
	}
}

// lined counts the checks of drawLine's runs that found a write in line.
var lined atomic.Int64

// drawLine has the replicas of drawShare's seeds bound what waits by the same share, though every node is in every PG.
func (c *rcluster) drawLine(seed uint64) {
	n := drawnPool(seed)
	if n == 0 {
		return
	}
	c.replicaPlants.share = n / clientShare
	for n := range c.reps {
		c.reps[n].plant = c.replicaPlants
	}
	c.inv.Register(invPlaces, func() error {
		for n, r := range c.reps {
			if len(r.turns) > 0 {
				lined.Add(1)
			}
			nd := c.s.Node(uint32(n))
			now := nd.Context().Now
			for _, t := range r.turns {
				// The retry timer has the replica look once a second.
				if nd.Up() && !nd.Paused() && now > t.at+turnFor+2*RetryAfter {
					return factsf(c.facts(core.ChunkID{}, nil, r.cfg.Disk), "%s: disk %d keeps a place of request %d for %d ms", invPlaces, r.cfg.Disk, t.id, (now-t.at)/1000)
				}
			}
			if len(r.turns) > maxTurns {
				return factsf(c.facts(core.ChunkID{}, nil, r.cfg.Disk), "%s: disk %d has %d writes in line", invPlaces, r.cfg.Disk, len(r.turns))
			}
		}
		return nil
	})
}

// inLine reports whether a write waits in line, whose answer may come as late as its place ends.
func (c *rcluster) inLine() bool {
	return slices.ContainsFunc(c.reps, func(r *Replica) bool { return len(r.turns) > 0 })
}

// Writes to PG 0 that wait at its primary for a table leave room for the writes to PG 1, which waits for nothing, as long as
// theirs too. Late is the placement table that moved PG 0's interval, or the session table that has the writers' new mount.
func TestWritesThatWaitForATableLeaveRoomForOtherPGs(t *testing.T) {
	t.Parallel()
	for _, late := range []string{"placement", "session"} {
		for _, tc := range []struct{ blocks, others int }{{32, 1}, {256, 256}} {
			t.Run(fmt.Sprintf("%s table, %d blocks beside %d", late, tc.blocks, tc.others), func(t *testing.T) {
				s := newShareLoad(t, 0, false, [2]uint32{2, 4}, [2]uint32{2, 3})
				s.add(1, tc.others, 1)
				s.run(sec)
				before, _ := s.total(1, 2)
				if late == "session" {
					s.newer = 9
				} else {
					next := cloneTable(s.table)
					next.Epoch++
					next.Pools[0].PGs[0].Interval++
					s.hand(next, 1, 2, 3)
					s.table = next
				}
				s.add(0, tc.blocks, 1536/tc.blocks)
				was, _ := s.total(1, 2)
				for i := range 4 {
					s.run(sec)
					now, _ := s.total(1, 2)
					if now-was < before*3/4 {
						t.Errorf("PG 1 took %d writes in second %d, and %d in the second before", now-was, i, before)
					}
					was = now
				}
				if len(s.reps[0].parked) == 0 {
					t.Error("no write waits for the table")
				}
			})
		}
	}
}

// answered runs until each of the writes from the n-th on had an answer, a minute at most, and returns how long the last took.
func (s *shareLoad) answered(n int) core.Tick {
	start := s.s.Time()
	for s.s.Time()-start < 60*sec && slices.ContainsFunc(s.reqs[n:], func(q loadReq) bool { return q.done == 0 }) {
		s.run(20_000)
	}
	return s.s.Time() - start
}

// A mount is stopped (SIGSTOP, a frozen container) while its writes wait in line for a slow member: its link stays up and
// it never sends them again. Another mount's writes to the same PG wait for them all together, not for one after another.
func TestAStoppedMountsPlacesDoNotHoldUpTheOthers(t *testing.T) {
	t.Parallel()
	for _, stopped := range []int{0, 32, 64} {
		t.Run(fmt.Sprint(stopped), func(t *testing.T) {
			s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{2, 3})
			s.add(0, 32, 14)
			s.run(200_000)
			s.add(0, 32, stopped)
			s.run(sec)
			if n := len(s.reps[0].turns); n < stopped {
				t.Fatalf("%d writes in line of the %d stopped", n, stopped)
			}
			s.reqs = s.reqs[:2:2]
			s.add(0, 32, 4)
			took := s.answered(2)
			t.Logf("answered within %d ms", took/1000)
			if took > turnFor+2*sec {
				t.Errorf("%d writes of a mount that stopped held another's up for %d ms", stopped, took/1000)
			}
		})
	}
}

// The link of a mount is held each time for nearly as long as a link may be, so what it sends again comes late, while others keep
// the line for a slow member full: its writes keep their places, and take one round of the line and one hold each.
func TestAWriteSentAgainOverAHeldLinkKeepsItsPlace(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	s.add(0, 32, 48)
	s.run(sec)
	n := len(s.reqs)
	s.add(0, 32, 4)
	for i := range s.reqs[n:] {
		s.reqs[n+i].late = 7_900_000
	}
	s.run(60 * sec)
	for _, q := range s.reqs[n:] {
		t.Logf("%d answered, the slowest after %d ms", q.done, q.worst/1000)
		if q.done < 3 || q.worst > 20*sec {
			t.Errorf("%d answered in a minute, the slowest after %d ms", q.done, q.worst/1000)
		}
	}
}

// line is how many writes wait in line at disk 1, those with their data and those told to come again.
func (s *shareLoad) line() (n, data, called int) {
	for _, t := range s.reps[0].turns {
		if t.msg.Buf != core.NoBuf {
			data++
		}
		if t.called {
			called++
		}
	}
	return len(s.reps[0].turns), data, called
}

// Writes in line keep their data for 100 ms and then only their places, though nothing happens at the primary to wake it.
func TestWritesInLineGiveTheirDataBack(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, never, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	s.add(0, 32, 15)
	s.run(turnData / 2)
	if n, data, _ := s.line(); n == 0 || data == 0 {
		t.Fatalf("%d writes in line, %d with their data", n, data)
	}
	s.run(turnData)
	if n, data, _ := s.line(); n == 0 || data != 0 {
		t.Fatalf("%d writes in line, %d with their data, after %d ms", n, data, 3*turnData/2000)
	}
}

// At most maxTurns writes wait in line: one more is refused at once.
func TestTheLineHasABound(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, never, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	const blocks, more = 4, 10
	s.add(0, blocks, 7*(2<<20)/8/(blocks*core.BlockSize)+maxTurns+more)
	s.run(sec)
	if n, _, _ := s.line(); n != maxTurns || s.refused < more {
		t.Fatalf("%d writes in line, %d refused", n, s.refused)
	}
}

// A write larger than the others gets its turn though the smaller ones behind it would fit first.
func TestTheLineIsServedInOrder(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	s.add(0, 32, 40)
	s.add(0, 256, 1)
	s.run(20 * sec)
	if q := s.reqs[40]; q.done < 3 || q.worst > 8*sec {
		t.Errorf("a write of 1 MiB beside 40 of 128 KiB: %d answered in 20 s, the slowest after %d ms", q.done, q.worst/1000)
	}
}

// A slow node that every PG of the disk has leaves no PG to protect: no write waits in line for it.
func TestANodeOfEveryPGBoundsNothing(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{3, 4})
	s.add(0, 32, 24)
	s.add(1, 32, 24)
	for range 50 {
		s.run(20_000)
		if n, _, _ := s.line(); n != 0 || s.refused != 0 {
			t.Fatalf("%d writes in line, %d refused", n, s.refused)
		}
	}
}

// The interval of the PG with the slow member ends while some writes wait in line for it and others were told to come again:
// all their places end with it, and each client is told at once.
func TestTheEndOfAnIntervalEndsItsLine(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	s.add(0, 32, 40)
	called := 0
	for range 5000 {
		if s.run(2_000); called == 0 {
			_, _, called = s.line()
		} else {
			break
		}
	}
	n, _, called := s.line()
	if called == 0 || n == called {
		t.Fatalf("%d writes in line, %d told to come again", n, called)
	}
	was := map[core.RequestID]bool{}
	for _, u := range s.reps[0].turns {
		was[u.id] = u.called
	}
	next := cloneTable(s.table)
	next.Epoch++
	next.Pools[0].PGs[0].Interval++
	s.hand(next, 0)
	if n, _, _ := s.line(); n != 0 {
		t.Errorf("%d writes in line for an interval that ended", n)
	}
	s.runFor(20_000)
	for id, called := range was {
		if rp, ok := s.cl.replies[id]; !called && (!ok || rp.Status != StatusRefused) {
			t.Errorf("the client of write %x in line was told %v %+v", id, ok, rp)
		}
	}
}

// Disk 4 answers nothing and PG 0's writes wait for it, while PG 1's primary cannot peer and keeps its writes for that:
// together they leave PG 2 room, whichever fill their part first.
func TestWritesKeptForPeeringAndForASlowMemberLeaveRoom(t *testing.T) {
	t.Parallel()
	for _, peeringFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("peering first %v", peeringFirst), func(t *testing.T) {
			s := newShareLoad(t, never, false, [2]uint32{2, 4}, [2]uint32{2, 3}, [2]uint32{2, 3}, [2]uint32{2, 3})
			s.add(2, 1, 1)
			s.run(sec)
			before, _ := s.total(2, 3)
			next := cloneTable(s.table)
			next.Epoch++
			next.Pools[0].PGs[1].Interval++
			s.hand(next, 0)
			for i := range 2 {
				if (i == 0) == peeringFirst {
					s.add(1, 32, 16)
				} else {
					s.add(0, 32, 16)
				}
				s.run(300_000)
			}
			was, _ := s.total(2, 3)
			s.run(sec)
			now, _ := s.total(2, 3)
			if held := len(s.reps[0].leads[s.reps[0].lead(core.PGID{Pool: testPool, Index: 1})].held); held == 0 && peeringFirst || len(s.reps[0].vers) == 0 {
				t.Fatalf("%d writes kept for peering, %d wait for disk 4", held, len(s.reps[0].vers))
			}
			if now-was < before*3/4 {
				t.Errorf("PG 2 took %d writes in a second, and %d before", now-was, before)
			}
		})
	}
}

// The seeded runs that draw a line form one, which the bound of the pool's own size does not in them.
func TestTheSeededRunsFormALine(t *testing.T) {
	t.Parallel()
	const seed = 7
	was := lined.Load()
	if _, err := runFaultsOn(t, seed, 2, 24, nil, slotSeed(seed, 16), true, true); err != nil {
		t.Fatal(err)
	}
	if lined.Load() == was {
		t.Fatal("no write waited in line")
	}
}

// A place that ends though its turn never came is answered: a client that waits for its first send's answer is told to send again.
func TestAPlaceThatEndsIsAnswered(t *testing.T) {
	t.Parallel()
	s := newShareLoad(t, never, false, [2]uint32{2, 4}, [2]uint32{2, 3})
	s.add(0, 32, 20)
	s.runFor(sec)
	var ids []core.RequestID
	for _, u := range s.reps[0].turns {
		ids = append(ids, u.id)
	}
	s.runFor(turnFor + 2*RetryAfter)
	for _, id := range ids {
		if rp, ok := s.cl.replies[id]; !ok || rp.Status != StatusRefused {
			t.Errorf("write %x, whose place ended, was answered %v %+v", id, ok, rp)
		}
	}
	if len(ids) == 0 || len(s.reps[0].turns) != 0 {
		t.Errorf("%d writes waited in line, %d still do", len(ids), len(s.reps[0].turns))
	}
}
