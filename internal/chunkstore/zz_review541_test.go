package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

var heard541 = SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}

// took541 orders the punch of purger group 3 for a chunk of 0x11 on disk 1 in interval 2, with the last disk not hearing
// it and then away, and has the disks that are up hear that a restore dropped the group. The last disk stays marked up.
func took541(t *testing.T, replicas int) (*rcluster, core.ChunkID, core.RequestID) {
	tbl := rtable(1, uint8(replicas-1))
	p := &tbl.Pools[0]
	p.Replicas = uint8(replicas)
	for i := range p.PGs {
		p.PGs[i].Members = p.PGs[i].Members[:replicas]
	}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	c.writeWhole(pg0, ch, 0, 1, 0x11)
	c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, replicas-2, replicas-1)
	away := replicas - 1
	c.drop = func(_ int, a *core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == c.at(away) }
	id := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = PurgerSession(3), 3, u.Incarnation })
	c.runFor(50_000)
	if v := c.newest(0, ch); v != MakeVersion(2, 2) {
		t.Fatalf("disk 1 holds %#x", v)
	}
	c.s.CrashFor(uint32(away), 3600_000_000)
	c.drop = nil
	c.setSessions(heard541, 0, replicas-2)
	return c, ch, id
}

func (c *rcluster) reboot541(d int) {
	c.s.CrashRandom(uint32(d))
	if !c.s.Node(uint32(d)).Up() {
		c.s.Restart(uint32(d))
	}
	c.runFor(1_000_000)
}

func want541(t *testing.T, c *rcluster, ch core.ChunkID, fill byte) {
	t.Helper()
	if got := c.readNow(pg0, ch, 0, 1); !bytes.Equal(got, []byte{fill}) {
		t.Errorf("the chunk reads %#x, want %#x", got, fill)
	}
}

// The disk heard of the restore long ago, but its group has not peered since: the other copy's node is not marked down
// yet. The disk restarts; then the group peers without that node.
func TestReview541APrimaryRestartedLongAfterItHeardOfTheRestoreKeepsTheChunk(t *testing.T) {
	for _, wait := range []core.Tick{0, 4_000_000, 60_000_000} {
		c, ch, _ := took541(t, 2)
		c.runFor(wait)
		c.reboot541(0)
		c.handUp(func(t *Table) { mark(t, pg0, 2, MarkDown) })
		if got := c.readNow(pg0, ch, 0, 1); got[0] != 0x11 {
			t.Errorf("restarted %d s after it heard: the chunk reads %#x", wait/1_000_000, got)
		}
	}
}

// As above, but the disk peers first, answers itself, and waits for the other one, still marked up.
func TestReview541APrimaryThatAnsweredPeeringAndRestartsBeforeTheDecisionKeepsTheChunk(t *testing.T) {
	c, ch, id := took541(t, 2)
	n := c.next(func(t *Table) { setInterval(t, pg0, 3) })
	c.noteTable(&n)
	c.hand(n, 0)
	c.runFor(4_000_000)
	if v := c.newest(0, ch); v != MakeVersion(2, 1) {
		t.Fatalf("disk 1 did not drop the punch: %#x", v)
	}
	if rp := c.reply(id); rp.Status != StatusRefused {
		t.Fatalf("answered %+v", rp)
	}
	c.reboot541(0)
	c.handUp(func(t *Table) { mark(t, pg0, 2, MarkDown) })
	want541(t, c, ch, 0x11)
}

// Two of three copies are on nodes that stood still. The primary drops the punch, and a client's write behind it, sent
// again once the other of the two leads, is ordered anew and not answered from the dropped one's entry.
func TestReview541AWriteBehindADroppedPunchIsOrderedAgain(t *testing.T) {
	c, ch, _ := oldPunch541(t)
	w := c.updatedWrite
	c.runFor(3_000_000)
	c.handUp(func(t *Table) { // disk 2 leads
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		m := e.Members
		m[0], m[1] = m[1], m[0]
	})
	c.resend(w, pg0, ch, 0, []byte{0x22})
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK || intervalOf(rp.Version) < 3 {
		t.Fatalf("answered %+v", rp)
	}
	if got := c.readNow(pg0, ch, 0, 2); got[0] != 0x22 || got[1] != 0x11 {
		t.Fatalf("reads %x", got)
	}
}

type old541 struct {
	*rcluster
	updatedWrite core.RequestID
}

func oldPunch541(t *testing.T) (*old541, core.ChunkID, core.RequestID) {
	c, ch, ids := oldPunch(t, 3, PurgerSession(3), heard541, false)
	return &old541{c, ids[1]}, ch, ids[0]
}

// The other copy logged the punch, its answer lost; it leads alone, completes the punch, and takes a client's write,
// answered. The first disk, back with a table that ended the purger, drops its own punch and takes both.
func TestReview541ADiskBackFromAwayTakesWhatAnotherPrimaryAnswered(t *testing.T) {
	for _, back := range []bool{false, true} { // whether the disk back leads
		tbl := rtable(1, 1)
		p := &tbl.Pools[0]
		p.Replicas = 2
		p.PGs[0].Members = p.PGs[0].Members[:2]
		c := newRCluster(t, tbl)
		ch := chunkIn(pg0, 1, 0)
		c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
		c.writeWhole(pg0, ch, 0, 1, 0x11)
		c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1)
		cut := true
		c.drop = func(d int, a *core.Action) bool {
			return cut && d == 1 && a.Kind == core.ActNetSend && a.Peer == c.at(0)
		}
		c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = PurgerSession(3), 3, u.Incarnation })
		c.runFor(50_000)
		if a, b := c.newest(0, ch), c.newest(1, ch); a != b || a != MakeVersion(2, 2) {
			t.Fatalf("%#x %#x", a, b)
		}
		n := c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) })
		c.noteTable(&n)
		c.hand(n, 1)
		c.untilActive()
		w := c.write(pg0, ch, core.BlockSize, []byte{0x33})
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("%+v", rp)
		}
		cut = false
		c.setSessions(heard541, 0, 1)
		c.handUp(func(t *Table) {
			mark(t, pg0, 1, MarkUp)
			if !back {
				_, e := t.entry(pg0)
				e.Members[0], e.Members[1] = e.Members[1], e.Members[0]
			}
		})
		c.runFor(3_000_000)
		if got := c.readNow(pg0, ch, core.BlockSize, 1); got[0] != 0x33 {
			t.Errorf("the acknowledged write reads %#x", got)
		}
		for d := range 2 {
			if got := c.diskBlock(d, ch, 1); got[0] != 0x33 {
				t.Errorf("disk %d holds %#x", d+1, got[0])
			}
		}
	}
}

// Two of three copies stood still, and serve with two. The second goes away after both heard of the restore, so the group
// cannot peer, however long; then the primary restarts, and the two peer without the third.
func TestReview541AGroupBelowMinLiveKeepsTheChunkPastARestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		c, ch, _ := took541(t, 3)
		c.s.CrashFor(1, 500_000_000)
		n := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown); mark(t, pg0, 2, MarkDown) })
		c.noteTable(&n)
		c.hand(n, 0)
		c.runFor(600_000_000)
		if restart {
			c.reboot541(0)
		}
		if !c.s.Node(1).Up() {
			c.s.Restart(1)
		}
		c.runFor(1_000_000)
		c.handUp(func(t *Table) { mark(t, pg0, 2, MarkUp) })
		if got := c.readNow(pg0, ch, 0, 1); got[0] != 0x11 {
			t.Errorf("primary restarted %v: the chunk reads %#x", restart, got)
		}
	}
}

// BenchmarkReview541Peering is what 200 groups of a disk cost to answer, with chunks under way in none of them or all.
func BenchmarkReview541Peering(b *testing.B) {
	for _, ended := range []string{"DropEnded", "PeerStateUnresolvedFirst"} {
		for _, n := range []int{10_000, 100_000} {
			b.Run(ended+"/"+itoa541(n), func(b *testing.B) {
				s := &Store{phase: serving}
				s.chunks = make([]chunkState, n)
				s.ops = make([]op, n)
				for i := range s.chunks {
					s.ops[i] = op{kind: opWrite, left: 1, req: Request{Gated: true}}
					s.chunks[i] = chunkState{live: true, pool: testPool, id: core.ChunkID{Volume: 1, Inode: 9, Index: uint32(i)}, pending: []int32{int32(i)}}
				}
				var out Output
				ctx := &core.Context{}
				b.ReportAllocs()
				for b.Loop() {
					for pg := range uint32(256) {
						if ended == "DropEnded" {
							s.DropEnded(ctx, testPool, pg, 256, &out)
						} else if _, _, err := s.PeerState(testPool, pg, 256, nil); err != ErrUnresolved {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func itoa541(n int) string { return map[int]string{10_000: "10k", 100_000: "100k"}[n] }

// Three copies served with two, the third already marked down when the other two stood still: both log the punch, so it is
// committed and answered before either hears of the restore, and neither is the last.
func TestReview541TwoOfThreeCopiesThatStoodStillKeepTheChunk(t *testing.T) {
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	c.writeWhole(pg0, ch, 0, 1, 0x11)
	c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1, 2)
	c.s.CrashFor(2, 60_000_000)
	c.handUp(func(t *Table) { mark(t, pg0, 3, MarkDown) })
	id := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = PurgerSession(3), 3, u.Incarnation })
	c.runFor(50_000)
	c.setSessions(heard541, 0, 1)
	c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
	t.Logf("the punch was answered %+v", c.reply(id))
	want541(t, c, ch, 0x11)
}
