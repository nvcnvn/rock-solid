package chunkstore

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// storageLoopPool is a storage node's pool for a disk's loop, poolBytes of cmd/rock-solid.
const storageLoopPool = 64 << 20

// roomLoad is, on up to 600 MiB of pools, so that its tests run one after another, mounts' writes to the PGs of a cluster of four storage nodes, all from one node. Each goes
// again as the chunk client's: once answered, after a pause once refused, and after ClientResendAfter with no answer.
type roomLoad struct {
	*rcluster
	reqs    []loadReq
	ids     map[uint32]core.RequestID
	refused int
	// newer is the session PG 0's writes name instead of theirs.
	newer uint64
	// per is how long disk 4's acknowledgments take to reach disk 1, one after the other, 0 for as sent.
	per  core.Tick
	free core.Tick
	acks []lateAck
	// data is what every write holds.
	data []byte
}

type lateAck struct {
	ev core.Event
	at core.Tick
}

// loadReq is one writer: its write, when it first and last went, when it goes again, 0 for not, the pause before that, and how many were answered and the slowest.
type loadReq struct {
	pg         core.PGID
	ch         core.ChunkID
	blocks, n  int
	id         core.RequestID
	first, due core.Tick
	last       core.Tick
	pause      core.Tick
	done       int
	worst      core.Tick
}

// newRoomLoad has a PG led by disk 1, 2, 3 and so on for each of members, on nodes with the pool of a storage node.
func newRoomLoad(t *testing.T, members ...[3]uint32) *roomLoad {
	runtime.GC() // the pools of the load before
	tbl := rtable(uint32(len(members)), 2)
	for i, m := range members {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: m[0]}, {Disk: m[1]}, {Disk: m[2]}}
	}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolOn = storageLoopPool, map[uint32]int{4: 256 << 20} // the client's, which has every write in flight
	set.LinkQueue = 0                                                         // one node sends for many mounts, whose links are their own
	set.Use = MsgUse
	set.KeepFree[0], set.KeepFree[1] = PoolKeeps(storageLoopPool)
	s := &roomLoad{rcluster: newRClusterOn(t, tbl, sim.New(1, set)), ids: map[uint32]core.RequestID{}, data: bytes.Repeat([]byte{4}, core.ChunkSize)}
	s.sessions = SessionTable{Next: uint64(len(members)) + 1}
	for i := range members {
		s.sessions.Live = append(s.sessions.Live, uint64(i)+1)
	}
	for _, r := range s.reps {
		r.Store().SetSessions(s.sessions)
	}
	s.publish(s.next(func(*Table) {}), true)
	s.cl.detach = func(b core.IOBuf) { s.s.Detach(s.client.Node, b) }
	s.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if s.per != 0 && d == 0 && ev.Kind == core.EvNetRecv && ev.Peer == s.loops[3] {
			if frame, _ := Frame(ctx.Pool, &ev.Msg); Kind(frame[1]) == KindAck {
				s.free = max(s.free, ctx.Now) + s.per
				s.acks = append(s.acks, lateAck{*ev, s.free})
				return true
			}
		}
		return false
	}
	return s
}

// readEvery sends n reads of a block, one every d, in turn to the primaries of PGs from to to, each over a link with no
// writes on it, and reports how many were refused.
func (s *roomLoad) readEvery(d core.Tick, n int, from, to uint32) (refused int) {
	for i := range n {
		pg := core.PGID{Pool: testPool, Index: from + uint32(i)%(to-from)}
		s.nextID++
		id := s.nextID
		ev := core.Event{Kind: core.EvNetRecv, Peer: s.client}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendRead(nil, &Read{ID: id, PG: s.pgFields(pg), Chunk: chunkIn(pg, uint32(len(s.table.Pools[0].PGs)), 7), Len: 1})))
		s.call(s.primary(pg), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
		s.run(d)
		if s.cl.replies[id].Status == StatusRefused {
			refused++
		}
	}
	return refused
}

func (s *roomLoad) add(pg uint32, blocks, writers int) {
	id := core.PGID{Pool: testPool, Index: pg}
	for range writers {
		s.reqs = append(s.reqs, loadReq{pg: id, ch: chunkIn(id, uint32(len(s.table.Pools[0].PGs)), 0), blocks: blocks, n: len(s.reqs)})
		s.send(&s.reqs[len(s.reqs)-1], false)
	}
}

// send sends q's next write, or the same again, naming the oldest with no answer as the chunk client does. The writes to each PG are a client's of its own.
func (s *roomLoad) send(q *loadReq, again bool) {
	if !again {
		s.ids[q.pg.Index]++
		q.id, q.first, q.pause = core.RequestID(q.pg.Index+1)<<40+s.ids[q.pg.Index], s.s.Time(), 0
	}
	q.due, q.last = 0, s.s.Time()
	delete(s.cl.replies, q.id)
	if b, ok := s.cl.sent[q.id]; ok {
		s.s.Node(s.client.Node).Call(s.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			s.cl.detach(b)
			ctx.Pool.Free(b)
			return acts
		})
	}
	oldest := q.id
	for i := range s.reqs {
		if s.reqs[i].pg == q.pg {
			oldest = min(oldest, s.reqs[i].id)
		}
	}
	off := uint32((q.n+q.done)%(core.BlocksPerChunk/q.blocks)*q.blocks) * core.BlockSize
	s.update(s.pgFields(q.pg), q.ch, off, s.data[:q.blocks*core.BlockSize], 0, func(u *Update) {
		u.Session, u.ID, u.Oldest = uint64(q.pg.Index)+1, q.id, uint64(oldest)
		if s.newer != 0 && q.pg.Index == 0 {
			u.Session = s.newer
		}
	})
}

func (s *roomLoad) run(d core.Tick) {
	s.t.Helper()
	for end := s.s.Time() + d; s.s.Time() < end; s.runFor(2_000) {
		now := s.s.Time()
		for len(s.acks) > 0 && s.acks[0].at <= now {
			ev := s.acks[0].ev
			s.acks = s.acks[1:]
			s.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
		}
		for i := range s.reqs {
			q := &s.reqs[i]
			q.worst = max(q.worst, now-q.first)
			rp, ok := s.cl.replies[q.id]
			switch {
			case !ok && now-q.last >= ClientResendAfter:
				s.send(q, true)
			case !ok:
			case rp.Status == StatusOK:
				q.done++
				s.send(q, false)
			case rp.Status != StatusRefused:
				s.t.Fatalf("a write to PG %d answered %+v", q.pg.Index, rp)
			case q.due == 0:
				s.refused++
				q.pause = min(max(2*q.pause, ClientRetryAfter), ClientRetryMax)
				q.due = now + q.pause
			case q.due <= now:
				s.send(q, true)
			}
		}
	}
}

// total is the writes answered to PGs pg on and the slowest one.
func (s *roomLoad) total(from, to uint32) (done int, worst core.Tick) {
	for _, q := range s.reqs {
		if q.pg.Index >= from && q.pg.Index < to {
			done, worst = done+q.done, max(worst, q.worst)
		}
	}
	return done, worst
}

// Every disk leads a PG whose clients have more writes out than its pool holds, and is a member of two others. Reads find a buffer,
// every writer has its answers, and loops full of their clients' writes that owe each other copies go on.
func TestReadsAndWritesAreAnsweredThoughWritesWouldFillEveryPool(t *testing.T) {
	for _, tc := range []struct{ blocks, writers int }{{32, 280}, {512, 25}, {1024, 13}} {
		t.Run(fmt.Sprintf("%d writers of %d KiB a disk", tc.writers, tc.blocks*4), func(t *testing.T) {
			s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 3, 4}, [3]uint32{3, 4, 1}, [3]uint32{4, 1, 2})
			for pg := range uint32(4) {
				s.add(pg, tc.blocks, tc.writers)
			}
			s.run(sec / 2)
			refused := s.readEvery(50_000, 40, 0, 4)
			s.run(sec)
			none := 0
			for _, q := range s.reqs {
				if q.done == 0 {
					none++
				}
			}
			done, worst := s.total(0, 4)
			t.Logf("%d writes, the slowest %d ms, %d refused; %d reads refused", done, worst/1000, s.refused, refused)
			if refused > 0 || none > 0 {
				t.Errorf("%d of 40 reads were refused, and %d of %d writers had no answer in 3.5 s", refused, none, len(s.reqs))
			}
		})
	}
}

// The measure of issue #362: a store on a storage loop's pool with more writes to send than it holds, each beside the buffer its
// members are sent. A read of 128 KiB every 5 ms finds a buffer, whatever the writes' length: one longer than a log record is stored in several, each in a buffer of its own.
func TestReadsFindBuffersBesideMoreWritesThanThePoolHolds(t *testing.T) {
	for _, blocks := range []int{32, 256, 1024} {
		t.Run(fmt.Sprintf("writes of %d KiB", blocks*4), func(t *testing.T) {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 256}, storageLoopPool, 40, blocks, 0)
			l.pool.KeepFree(PoolKeeps(storageLoopPool))
			open, reads := map[uint64]core.IOBuf{}, map[uint64]bool{}
			answered, refused, failed, most := 0, 0, 0, 0
			for start, next := l.ctx.Now, core.Tick(0); l.ctx.Now-start < second || len(open)+len(reads) > 0; {
				for l.ctx.Now-start < second {
					buf, err := l.pool.AllocFor(blocks*core.BlockSize, core.UseWrite)
					if err != nil {
						break
					}
					id := l.id()
					if open[id], err = l.pool.AllocFor(blocks*core.BlockSize, core.UseWork); err != nil {
						t.Fatalf("a write taken in finds no buffer for its members' copy: %v", err)
					}
					off := uint32(l.r.Below(uint64(core.BlocksPerChunk/blocks))) * uint32(blocks) * core.BlockSize
					l.s.Write(&l.ctx, Request{ID: id, Pool: testPool, Chunk: chunk(uint32(l.r.Below(40))), Off: off, Len: uint32(blocks * core.BlockSize), Buf: buf}, &l.out)
					l.take()
				}
				most = max(most, l.pool.Used())
				if l.ctx.Now-start < second && l.ctx.Now >= next {
					next = l.ctx.Now + 5_000
					reads[l.read(chunk(uint32(l.r.Below(40))), 0, 32*core.BlockSize)] = true
				}
				if !l.step() {
					l.tick(1_000)
					l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
					l.take()
				}
				for id, copied := range open {
					if rp, ok := l.replies[id]; ok {
						if rp.Err != nil {
							failed++
						}
						l.pool.Free(copied)
						delete(open, id)
					}
				}
				for id := range reads {
					if rp, ok := l.replies[id]; ok {
						if answered++; rp.Err != nil {
							refused++
						} else {
							freeBuf(&l.ctx, rp.Buf)
						}
						delete(reads, id)
					}
				}
			}
			if most < storageLoopPool/2 {
				t.Fatalf("the case shows nothing: the writes held %d bytes at most", most)
			}
			if refused+failed > 0 || answered < 50 {
				t.Errorf("%d of %d reads and %d writes found no buffer, up to %d MiB of the pool held", refused, answered, failed, most>>20)
			}
		})
	}
}

// Disk 1 is 20 times slower than its peers and a member of the PGs they lead. Its own clients' writes go on beside the copies that wait
// for it, and its peers' reads too, though the leases those need travel on the links the copies wait on.
func TestADiskSlowerThanItsPeersStarvesNeitherItsClientsNorTheirReads(t *testing.T) {
	s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 1, 3}, [3]uint32{3, 1, 4}, [3]uint32{4, 1, 2})
	s.s.Node(0).Disk(0).SetSlow(20)
	s.add(0, 1, 4)
	for pg := range uint32(3) {
		s.add(pg+1, 32, 96)
	}
	s.run(sec)
	refused := s.readEvery(100_000, 200, 1, 4)
	s.run(10 * sec)
	done, worst := s.total(0, 1)
	t.Logf("disk 1's clients had %d answers, the slowest after %d ms; %d reads at the others refused", done, worst/1000, refused)
	if refused > 0 {
		t.Errorf("%d of 200 reads at the other disks were refused", refused)
	}
	if done < 16 || worst > 10*sec {
		t.Errorf("disk 1's own clients had %d answers in 31 s, the slowest after %d ms", done, worst/1000)
	}
}

// Reads in flight at disk 1 hold 52 of its pool's 64 MiB. Its clients' writes go on: what is kept from writes counts what writes hold, not what is free.
func TestReadsInFlightKeepNoWriteWaiting(t *testing.T) {
	s := newRoomLoad(t, [3]uint32{1, 2, 3})
	pool := s.s.Node(0).Pool()
	for range 52 {
		if _, err := pool.Alloc(1 << 20); err != nil {
			t.Fatal(err)
		}
	}
	s.add(0, 32, 8)
	s.run(3 * sec)
	if done, worst := s.total(0, 1); done < 100 || worst > sec {
		t.Errorf("%d writes answered in 3 s beside the reads, the slowest after %d ms", done, worst/1000)
	}
}

// Disk 3 was down while a chunk of PG 0 was written and is back with no room for a copy no write waits for. A write to that chunk has its
// answer beside PG 1, whose member disk 4 is slow.
func TestAWriteToAChunkThatWaitsForRecoveryIsAnsweredBesideABusyPG(t *testing.T) {
	s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{1, 2, 4})
	s.per = 60_000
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
		t.Fatal("the chunk waits for no recovery")
	}
	s.add(1, 32, 100)
	s.run(sec)
	n := len(s.reqs)
	s.add(0, 1, 1)
	s.run(5 * sec)
	if q := s.reqs[n]; q.done == 0 || q.worst > 2*sec {
		t.Errorf("%d answers in 5 s, the slowest after %d ms", q.done, q.worst/1000)
	}
}

// A client whose mount or table is newer than the primary's is what has the primary fetch the table, also beside writes that wait for a slow member.
func TestAWriteFromANewMountHasItsTableFetchedBesideABusyPG(t *testing.T) {
	for _, late := range []string{"placement", "session"} {
		t.Run(late, func(t *testing.T) {
			s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{1, 2, 4})
			s.per = 60_000
			s.add(1, 32, 100)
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
			s.run(2 * sec)
			if s.sessionAsks[0] == 0 && s.fetch[0] == 0 {
				t.Errorf("the primary asked for no %s table in 2 s", late)
			}
		})
	}
}

// drawRoom has one seed in four of a fault run, whose writes are longest blocks at most, find room for one such write and its work, or for
// two, so that many wait on their links and what is made of some finds none. It draws nothing from the run's source, so the other seeds keep their schedules.
func drawRoom(seed uint64, set *sim.Settings, longest int) {
	if seed%4 != 3 {
		return
	}
	size, room := max(set.PoolBytes, storePoolBytes), longest*core.BlockSize*2<<(seed/4%2)
	if size > storePoolBytes {
		room = 2 * core.ChunkSize
	}
	set.Use, set.KeepFree = MsgUse, [2]int{size - room, size - 2*room}
}
