package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Clients' writes may hold an eighth of a pool, members' copies of them a quarter, and no other message is bounded: with
// one bound for both, two loops full of their clients' writes would each keep out the other's copies.
func TestWriteShareIsAnEighthForClientsAndAQuarterForMembers(t *testing.T) {
	const size = 64 << 20
	for kind := range Kind(64) {
		want := map[Kind]int{KindWrite: size / 8, KindReplicaWrite: size / 4}[kind]
		if got := WriteShare(appendHead(nil, kind, 1), size); got != want {
			t.Errorf("kind %d: %d bytes, want %d", kind, got, want)
		}
	}
}

const never = core.Tick(1) << 62

// shareLoad is mounts' writes to PGs disk 1 leads, all over one link as a mount's are, on a node that takes them in
// within their share of its pool. Each goes again as the chunk client's: once answered, after a pause once refused, and after ClientResendAfter with no answer.
type shareLoad struct {
	*rcluster
	reqs    []loadReq
	ids     map[uint32]core.RequestID
	refused int
	// newer is the session PG 0's writes name instead of theirs.
	newer uint64
	// per is how long disk 4 takes for each copy, one after the other, never for no answer at all.
	per  core.Tick
	free core.Tick
	acks []lateAck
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
	// late is how much longer each send but the first takes, on a link the node does not read.
	late  core.Tick
	pause core.Tick
	done  int
	worst core.Tick
}

// newShareLoad has disk 1 lead a PG for each of members, on it and those disks.
func newShareLoad(t *testing.T, per core.Tick, noCrowd bool, members ...[2]uint32) *shareLoad {
	tbl := rtable(uint32(len(members)), 2)
	for i, m := range members {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: m[0]}, {Disk: m[1]}}
	}
	set := sim.DefaultSettings()
	set.PoolBytes, set.Share = 16<<20, WriteShare
	s := &shareLoad{rcluster: newRClusterOn(t, tbl, sim.New(1, set)), per: per, ids: map[uint32]core.RequestID{}}
	s.sessions = SessionTable{Next: uint64(len(members)) + 1}
	for i := range members {
		s.sessions.Live = append(s.sessions.Live, uint64(i)+1)
	}
	for _, r := range s.reps {
		r.Store().SetSessions(s.sessions)
	}
	s.publish(s.next(func(*Table) {}), true)
	s.reps[0].plant.noCrowd = noCrowd
	s.cl.detach = func(b core.IOBuf) { s.s.Detach(s.client.Node, b) }
	s.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if per != 0 && d == 0 && ev.Kind == core.EvNetRecv && ev.Peer == s.loops[3] {
			if frame, _ := Frame(ctx.Pool, &ev.Msg); Kind(frame[1]) == KindAck {
				if per != never {
					s.free = max(s.free, ctx.Now) + per
					s.acks = append(s.acks, lateAck{*ev, s.free})
				}
				return true
			}
		}
		return false
	}
	return s
}

func (s *shareLoad) add(pg uint32, blocks, writers int) {
	id := core.PGID{Pool: testPool, Index: pg}
	for range writers {
		s.reqs = append(s.reqs, loadReq{pg: id, ch: chunkIn(id, uint32(len(s.table.Pools[0].PGs)), 0), blocks: blocks, n: len(s.reqs)})
		s.send(&s.reqs[len(s.reqs)-1], false)
	}
}

// send sends q's next write, or the same again, naming the oldest with no answer as the chunk client does. The writes to each PG are a client's of its own.
func (s *shareLoad) send(q *loadReq, again bool) {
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
	s.update(s.pgFields(q.pg), q.ch, off, bytes.Repeat([]byte{4}, q.blocks*core.BlockSize), 0, func(u *Update) {
		u.Session, u.ID, u.Oldest = uint64(q.pg.Index)+1, q.id, uint64(oldest)
		if s.newer != 0 && q.pg.Index == 0 {
			u.Session = s.newer
		}
	})
}

func (s *shareLoad) run(d core.Tick) {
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
			case !ok && now-q.last >= ClientResendAfter+q.late:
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
				q.due = now + q.pause + q.late
			case q.due <= now:
				s.send(q, true)
			}
		}
	}
}

// total is the writes answered to PGs pg on and the slowest one.
func (s *shareLoad) total(from, to uint32) (done int, worst core.Tick) {
	for _, q := range s.reqs {
		if q.pg.Index >= from && q.pg.Index < to {
			done, worst = done+q.done, max(worst, q.worst)
		}
	}
	return done, worst
}

// Disk 4 is slow, or answers nothing, and disk 1 leads PGs with it and one without. Writes to that one go on
// beside more to the others than the share of the pool takes, though all come over one link, and the slow disk stays busy.
func TestWritesThatWaitForASlowMemberLeaveRoomForOtherPGs(t *testing.T) {
	const run = 30 * sec
	slow, well := [2]uint32{2, 4}, [2]uint32{2, 3}
	for _, tc := range []struct {
		name    string
		per     core.Tick
		blocks  int
		writers int
		// least is the writes disk 4 must take: a pause of the client's goes by after each when one is all there is room for.
		least   int
		members [][2]uint32
	}{
		{"one PG", 60_000, 32, 48, 490, [][2]uint32{slow, well}},
		{"one PG, long writes", 480_000, 256, 6, 48, [][2]uint32{slow, well}},
		{"three PGs of four", 60_000, 32, 16, 490, [][2]uint32{slow, slow, slow, well}},
		{"it answers nothing", never, 32, 48, 0, [][2]uint32{slow, well}},
	} {
		for _, noCrowd := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, bound %v", tc.name, !noCrowd), func(t *testing.T) {
				s := newShareLoad(t, tc.per, noCrowd, tc.members...)
				last := uint32(len(tc.members) - 1)
				for pg := range last {
					s.add(pg, tc.blocks, tc.writers)
				}
				s.add(last, 1, 1)
				s.run(run)
				done, worst := s.total(last, last+1)
				slowDone, slowWorst := s.total(0, last)
				t.Logf("PG %d took %d writes, the slowest %d ms; those with disk 4 %d, the slowest %d ms; %d refusals, links lost %d", last, done, worst/1000, slowDone, slowWorst/1000, s.refused, s.lost[[2]core.NodeID{s.loops[0], s.client}])
				if noCrowd {
					if done > 100 {
						t.Errorf("the case shows nothing: %d writes to the PG without disk 4 with no bound", done)
					}
					return
				}
				if done < 5000 || worst > sec {
					t.Errorf("the PG without disk 4 took %d writes, the slowest %d ms", done, worst/1000)
				}
				if tc.per == never {
					s.publish(s.next(func(t *Table) { mark(t, core.PGID{Pool: testPool}, 4, MarkDown) }), true)
					s.run(3 * sec)
					if after, _ := s.total(0, last); after < 1000 {
						t.Errorf("%d writes to the PG disk 4 left in 5 s", after)
					}
				} else if slowDone < tc.least || slowWorst > 5*sec {
					t.Errorf("disk 4 took %d writes of the %d it could, the slowest %d ms", slowDone, run/tc.per, slowWorst/1000)
				}
				// A lost link takes the turns of the writes that came over it, and their room.
				s.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
					r.OnEvent(ctx, &core.Event{Kind: core.EvPeerLost, Peer: s.client}, out)
				})
				if n := len(s.reps[0].turns); n != 0 {
					t.Errorf("%d writes of a lost link still wait", n)
				}
			})
		}
	}
}

// With every disk well and more writes than the share takes, few are refused: the bound costs a busy loop little.
func TestTheBoundOnStuckWritesCostsAWellClusterLittle(t *testing.T) {
	for _, blocks := range []int{1, 32, 256} {
		var took [2]int
		for i, noCrowd := range []bool{true, false} {
			s := newShareLoad(t, 0, noCrowd, [2]uint32{2, 3}, [2]uint32{3, 4}, [2]uint32{4, 2}, [2]uint32{3, 2})
			for pg := range uint32(4) {
				s.add(pg, blocks, max(2, 96/blocks))
			}
			s.run(3 * sec)
			var worst core.Tick
			took[i], worst = s.total(0, 4)
			t.Logf("%d blocks, bound %v: %d writes, the slowest %d ms, %d refusals", blocks, !noCrowd, took[i], worst/1000, s.refused)
		}
		if took[1] < took[0]*95/100 {
			t.Errorf("%d blocks: %d writes with the bound, %d without", blocks, took[1], took[0])
		}
	}
}
