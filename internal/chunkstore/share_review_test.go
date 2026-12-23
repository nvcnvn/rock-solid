package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review of #362: disk 3 was down while a chunk of PG 0 was written, and is back with no room for a copy no write waits on. A client
// writes that chunk again. Beside writes to PG 1, whose member disk 4 takes 60 ms for each, the write is refused each time for want of room to keep it,
// which urges no recovery, so nothing ever copies the chunk and the write has no answer for as long as PG 1 is busy.
func TestReviewAWriteToAListedChunkIsAnsweredBesideABusyPG(t *testing.T) {
	t.Parallel()
	for _, noCrowd := range []bool{true, false} {
		for _, busy := range []int{0, 48} {
			t.Run(fmt.Sprintf("bound %v, %d writers to PG 1", !noCrowd, busy), func(t *testing.T) {
				s := newShareLoad(t, 60_000, noCrowd, [2]uint32{2, 3}, [2]uint32{2, 4})
				s.publish(s.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
				ch := chunkIn(pg0, 2, 0)
				w := s.write(pg0, ch, 0, bytes.Repeat([]byte{1}, core.BlockSize))
				s.until(w)
				if rp := s.reply(w); rp.Status != StatusOK {
					t.Fatalf("answered %+v", rp)
				}
				s.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.grantsAsOf = 0 })
				s.publish(s.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
				if l := &s.reps[0].leads[s.reps[0].lead(pg0)]; l.pending(ch) < 0 {
					t.Fatal("the chunk is not listed")
				}
				s.add(1, 32, busy)
				s.run(sec)
				n := len(s.reqs)
				s.add(0, 1, 1)
				s.run(30 * sec)
				q := s.reqs[n]
				t.Logf("%d answered, the slowest after %d ms, %d refusals", q.done, q.worst/1000, s.refused)
				if q.done == 0 {
					t.Error("the write to the listed chunk had no answer in 30 s")
				}
			})
		}
	}
}

// Review of #362: disks 2, 3 and 4 lead PGs disk 1 is a member of, and disk 1 is factor times slower. Their copies may hold twice what a
// client's write may find, so a write of disk 1's own client waits unread, a minute and more.
func TestReviewASlowDisksOwnWritesGoOnBesideItsPeersCopies(t *testing.T) {
	t.Parallel()
	for _, share := range []bool{false, true} {
		for _, factor := range []uint64{20, 50} {
			t.Run(fmt.Sprintf("share %v, disk 1 %d times slower", share, factor), func(t *testing.T) {
				tbl := rtable(4, 2)
				for i, m := range [][3]uint32{{1, 2, 3}, {2, 1, 3}, {3, 1, 4}, {4, 1, 2}} {
					tbl.Pools[0].PGs[i].Members = []Member{{Disk: m[0]}, {Disk: m[1]}, {Disk: m[2]}}
				}
				s := reviewLoad(t, tbl, share, 64<<20)
				s.s.Node(0).Disk(0).SetSlow(factor)
				s.add(0, 1, 4)
				s.run(3 * sec)
				alone, _ := s.total(0, 1)
				for pg := range uint32(3) {
					s.add(pg+1, 32, 96)
				}
				s.run(60 * sec) // the peers' chunks take 4,095 writes an interval
				done, worst := s.total(0, 1)
				peers, peerWorst := s.total(1, 4)
				t.Logf("PG 0 took %d writes alone in 3 s, then %d in 60 s, the slowest %d ms; the others %d, %d ms; disk 1's links to the client lost %d", alone, done-alone, worst/1000, peers, peerWorst/1000, s.lost[[2]core.NodeID{s.loops[0], s.client}])
				if share && factor == 20 && worst > 30*sec {
					t.Errorf("a write of a block to disk 1 waited %d ms", worst/1000)
				}
			})
		}
	}
}

// reviewLoad is a shareLoad on tbl with a session per PG, every disk answering for itself.
func reviewLoad(t *testing.T, tbl Table, share bool, pool int) *shareLoad {
	set := sim.DefaultSettings()
	set.PoolBytes = pool
	if share {
		set.Share = WriteShare
	}
	return reviewLoadWith(t, tbl, share, set, nil)
}

// reviewLoadOn is reviewLoad with the share, on nodes with pools of pool bytes, and records of a storage node's length.
func reviewLoadOn(t *testing.T, tbl Table, pool int) *shareLoad {
	set := sim.DefaultSettings()
	set.PoolBytes = 128 << 20 // the client's too, which has every write in flight
	set.Share = func(frame []byte, _ int) int { return WriteShare(frame, pool) }
	return reviewLoadWith(t, tbl, true, set, nil)
}

func reviewLoadWith(t *testing.T, tbl Table, share bool, set sim.Settings, edit func(*Config)) *shareLoad {
	s := &shareLoad{rcluster: newRClusterWith(t, tbl, sim.New(1, set), edit), ids: map[uint32]core.RequestID{}}
	pgs := uint64(len(tbl.Pools[0].PGs))
	s.sessions = SessionTable{Next: pgs + 1}
	for i := range pgs {
		s.sessions.Live = append(s.sessions.Live, i+1)
	}
	for _, r := range s.reps {
		r.Store().SetSessions(s.sessions)
		r.plant.noCrowd = !share
	}
	s.publish(s.next(func(*Table) {}), true)
	s.cl.detach = func(b core.IOBuf) { s.s.Detach(s.client.Node, b) }
	return s
}

// Review of #362: writes that wait in line arrive on a link so far behind that each send takes delay to be read, longer than a place is
// kept past 13.2 s. The client sends again every 2 s without an answer, as the chunk client does, so copies keep arriving and the place is kept.
// With resends that wait for the send before to be read, as one hold after another would have it, it is lost past about 13 s.
func TestReviewHowLateAResendMayBe(t *testing.T) {
	t.Parallel()
	for _, delay := range []core.Tick{0, 7_900_000, 12_000_000, 15_000_000, 25_000_000} {
		for _, piped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d ms, sends overlap %v", delay/1000, piped), func(t *testing.T) {
				s := newShareLoad(t, 60_000, false, [2]uint32{2, 4}, [2]uint32{2, 3})
				s.add(0, 32, 48)
				s.run(sec)
				n := len(s.reqs)
				s.add(0, 32, 4)
				type arrival struct {
					at core.Tick
					i  int
					id core.RequestID
				}
				var link []arrival
				sent := make([]core.Tick, len(s.reqs))
				for i := range s.reqs[n:] {
					if s.reqs[n+i].late = delay; piped {
						s.reqs[n+i].late = 1 << 50 // the link below sends for it
					}
				}
				for end := s.s.Time() + 120*sec; s.s.Time() < end; {
					s.run(20_000)
					for now := s.s.Time(); piped && len(link) > 0 && link[0].at <= now; link = link[1:] {
						if q := &s.reqs[link[0].i]; q.id == link[0].id {
							s.send(q, true)
						}
					}
					for i := n; piped && i < len(s.reqs); i++ {
						q := &s.reqs[i]
						again := q.due == 0 && s.s.Time()-sent[i] >= ClientResendAfter
						if q.due > 1<<49 { // refused: again after its pause
							again, q.due = true, 0
							delete(s.cl.replies, q.id)
						}
						if again {
							sent[i] = s.s.Time()
							link = append(link, arrival{sent[i] + delay, i, q.id})
						}
					}
				}
				done, worst := 0, core.Tick(0)
				for _, q := range s.reqs[n:] {
					done, worst = done+q.done, max(worst, q.worst)
				}
				t.Logf("4 writers had %d answers in two minutes, the slowest after %d ms", done, worst/1000)
				if done == 0 && piped {
					t.Error("none had an answer")
				}
			})
		}
	}
}

// Review of #362: a client whose mount or table is newer than the primary's is what has the primary fetch the table. Beside enough
// writes that wait for a slow member its write is refused for want of room to keep it, and nothing asks for the table.
func TestReviewAWriteRefusedForRoomStillHasItsTableFetched(t *testing.T) {
	t.Parallel()
	for _, late := range []string{"placement", "session"} {
		for _, busy := range []int{0, 24} {
			t.Run(fmt.Sprintf("%s table, %d writers wait for disk 4", late, busy), func(t *testing.T) {
				s := newShareLoad(t, 60_000, false, [2]uint32{2, 3}, [2]uint32{2, 4})
				s.add(1, 32, busy)
				s.run(sec)
				if late == "session" {
					s.newer = 9
				} else {
					next := cloneTable(s.table)
					next.Epoch++
					next.Pools[0].PGs[0].Interval++
					s.hand(next, 1, 2, 3)
				}
				s.add(0, 1, 1)
				s.run(10 * sec)
				asked := s.sessionAsks[0] != 0 || s.fetch[0] != 0
				t.Logf("asked for session table %d, placement table %d; %d refusals", s.sessionAsks[0], s.fetch[0], s.refused)
				if !asked {
					t.Errorf("the primary asked for no %s table in 10 s", late)
				}
			})
		}
	}
}

// Review of #362: disk 1 is a member of the PGs disks 2, 3 and 4 lead and slower than they are. Its links from them wait while their
// copies fill the share, and what else those links carry waits too: the read leases of those primaries, so their reads are refused.
func TestReviewReadsAtTheOtherPrimariesBesideASlowDisk(t *testing.T) {
	t.Parallel()
	for _, factor := range []uint64{10, 20, 30} {
		for _, share := range []bool{false, true} {
			t.Run(fmt.Sprintf("disk 1 %d times slower, share %v", factor, share), func(t *testing.T) {
				tbl := rtable(4, 2)
				for i, m := range [][3]uint32{{1, 2, 3}, {2, 1, 3}, {3, 1, 4}, {4, 1, 2}} {
					tbl.Pools[0].PGs[i].Members = []Member{{Disk: m[0]}, {Disk: m[1]}, {Disk: m[2]}}
				}
				s := reviewLoad(t, tbl, share, 64<<20)
				s.s.Node(0).Disk(0).SetSlow(factor)
				for pg := range uint32(3) {
					s.add(pg+1, 32, 96)
				}
				s.run(sec)
				reads, refused, late := 0, 0, 0
				for i := range 200 {
					pg := core.PGID{Pool: testPool, Index: uint32(i%3) + 1}
					// A mount of its own reads, over a link with no writes on it.
					s.nextID++
					id := s.nextID
					ev := core.Event{Kind: core.EvNetRecv, Peer: s.client}
					ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendRead(nil, &Read{ID: id, PG: s.pgFields(pg), Chunk: chunkIn(pg, 4, 7), Len: 1})))
					s.call(s.primary(pg), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
					s.run(100_000)
					reads++
					if rp, ok := s.cl.replies[id]; !ok {
						late++
					} else if rp.Status == StatusRefused {
						refused++
					}
				}
				t.Logf("of %d reads at disks 2 to 4 %d were refused and %d had no answer in 100 ms", reads, refused, late)
				if share && refused > 0 {
					t.Errorf("%d of %d reads refused for a slow member's sake", refused, reads)
				}
			})
		}
	}
}
