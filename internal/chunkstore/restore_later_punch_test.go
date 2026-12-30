package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Two volumes are being deleted, disks 1 and 2 log disk 1's sweeper's punch of a chunk of volume 1 while disk 3, which lacks it, is away. The sweeper
// gives the punch up after a second, as it does with every silent placement group, and sends one of volume 2, naming it as its oldest. Then a restore
// brings volume 1 back, and volume 2 is listed again, as the export holds it as deleting. Disk 1 heard of it and restarts. The chunk must stay.
func TestASweepersLaterPunchHidesTheOneInDoubt(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone", true: "with a later punch of volume 2"}[later], func(t *testing.T) {
			t.Parallel()
			ch, ch2 := chunkIn(pg0, 1, 0), core.ChunkID{Volume: 2, Inode: 1}
			c := clusterOf(t, 3, 2)
			c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
			c.writeWhole(pg0, ch, 0, 1, 0x11)
			c.writeWhole(pg0, ch2, 0, 1, 0x11)
			del := func(v core.VolumeID, r uint64) DeletingVolume {
				return DeletingVolume{Pool: testPool, Volume: v, Since: r, Round: r}
			}
			c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3, Deleting: []DeletingVolume{del(1, 5), del(2, 5)}}, 0, 1, 2)
			c.s.CrashFor(2, awayFor)
			sweeper := SweeperSession(1)
			punch := func(x core.ChunkID) core.RequestID {
				id := c.update(c.pgFields(pg0), x, 0, nil, core.ChunkSize, func(u *Update) {
					u.Session, u.Shard, u.Term, u.Oldest = sweeper, sweeper&^purgerSessions, u.Incarnation, uint64(u.ID)
				})
				c.runFor(1_100_000)
				if rp, ok := c.cl.replies[id]; ok {
					t.Fatalf("the punch is answered %+v", rp)
				}
				return id
			}
			punch(ch)
			if later {
				punch(ch2)
			}
			c.setSessions(SessionTable{Version: 7, Next: 2, Live: []uint64{1}, Purgers: 4, Deleting: []DeletingVolume{del(2, 7)}}, 0, 1)
			c.runFor(100_000)
			c.s.CrashRandom(0)
			if !c.s.Node(0).Up() {
				c.s.Restart(0)
			}
			c.runFor(1_000_000)
			c.setSessions(c.sessions, 0)
			tbl := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
			c.noteTable(&tbl)
			c.hand(tbl, 0, 1)
			c.runFor(5_000_000)
			t.Logf("disk 2 says %d, serves without disk 3: %v", c.reps[1].stood(pg0, 1, 2), c.active())
			c.back(2)
			c.setSessions(c.sessions, 2)
			c.handUp(func(t *Table) { mark(t, pg0, 3, MarkUp) })
			for d := range 3 {
				if got := c.diskBlock(d, ch, 0); got[0] != 0x11 {
					t.Errorf("disk %d: the restored volume's chunk holds %#x", d+1, got[0])
				}
			}
		})
	}
}

// Two files of one group are deleted. The purger gave the first punch up unanswered, with disk 3 away, and disk 3 is back for the second, which names itself as
// the oldest and is answered, or is away for it too. Disk 1 hears of the restore, which brings both files back, and restarts. Disk 3 lacks the first punch.
func TestAPurgersLaterPunchSpeaksForTheOneItGaveUp(t *testing.T) {
	for _, answered := range []bool{false, true} {
		for _, term := range []uint64{1, 2} {
			t.Run(map[bool]string{false: "unanswered", true: "answered"}[answered]+map[uint64]string{1: "", 2: ", newer term"}[term], func(t *testing.T) {
				t.Parallel()
				ch, ch2 := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
				c := clusterOf(t, 3, 2)
				c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
				c.writeWhole(pg0, ch, 0, 1, 0x11)
				c.writeWhole(pg0, ch2, 0, 1, 0x11)
				c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1, 2)
				cut := func(_ int, a *core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == c.at(2) }
				c.drop = cut
				punch := func(x core.ChunkID, inc uint64, want bool) {
					id := c.update(c.pgFields(pg0), x, 0, nil, core.ChunkSize, func(u *Update) {
						u.Session, u.Shard, u.Term, u.Incarnation, u.Oldest = PurgerSession(3), 3, inc, inc, uint64(u.ID)
					})
					c.runFor(300_000)
					if rp, ok := c.cl.replies[id]; ok != want {
						t.Logf("answered %v, want %v: %+v", ok, want, rp)
					}
				}
				punch(ch, 1, false)
				if answered {
					// Only the first punch's copies stay lost.
					c.drop = func(_ int, a *core.Action) bool {
						var u Update
						return a.Kind == core.ActNetSend && a.Peer == c.at(2) && DecodeUpdate(a.Msg.Inline(), 0, &u) == nil && u.Kind == KindReplicaPunch && u.Chunk == ch
					}
				}
				punch(ch2, term, answered)
				c.s.CrashFor(2, awayFor)
				c.drop = nil
				t.Logf("disk 3 holds %#x and %#x, disk 2 %#x and %#x", c.newest(2, ch), c.newest(2, ch2), c.newest(1, ch), c.newest(1, ch2))
				c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0, 1)
				c.runFor(100_000)
				if c.s.CrashRandom(0); !c.s.Node(0).Up() {
					c.s.Restart(0)
				}
				c.runFor(1_000_000)
				c.setSessions(c.sessions, 0)
				tbl := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
				c.noteTable(&tbl)
				c.hand(tbl, 0, 1)
				c.runFor(5_000_000)
				t.Logf("disk 1 says %d, disk 2 %d, serves without disk 3: %v", c.reps[0].stood(pg0, 1, 2), c.reps[1].stood(pg0, 1, 2), c.active())
				c.back(2)
				c.setSessions(c.sessions, 2)
				c.handUp(func(t *Table) { mark(t, pg0, 3, MarkUp) })
				for d := range 3 {
					if got := c.diskBlock(d, ch, 0); got[0] != 0x11 {
						t.Errorf("disk %d: the first file's chunk holds %#x", d+1, got[0])
					}
				}
			})
		}
	}
}

// The index of a disk in doubt is rebuilt from its log, then the primary restarts: the group still waits for disk 3.
func TestADiskKeepsItsDoubtPastARebuild(t *testing.T) {
	t.Parallel()
	ch := chunkIn(pg0, 1, 0)
	c, _ := punchedAway(t, 3, 1, PurgerSession(3), []core.ChunkID{ch}, 0, false, nil)
	now := SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
	c.setSessions(now, 0, 1)
	c.runFor(100_000)
	c.rebuildIndex(1)
	c.runFor(3_000_000)
	c.setSessions(now, 1)
	c.runFor(100_000)
	if got := c.reps[1].stood(pg0, 1, 2); got != stoodDoubt {
		t.Errorf("disk 2 says %d", got)
	}
	if c.s.CrashRandom(0); !c.s.Node(0).Up() {
		c.s.Restart(0)
	}
	c.runFor(1_000_000)
	c.setSessions(now, 0)
	tbl := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
	c.noteTable(&tbl)
	c.hand(tbl, 0, 1)
	c.runFor(5_000_000)
	if c.active() {
		t.Error("the group does not wait")
	}
	c.back(2)
	c.setSessions(now, 2)
	c.handUp(func(t *Table) { mark(t, pg0, 3, MarkUp) })
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); got[0] != 0x11 {
			t.Errorf("disk %d holds %#x", d+1, got[0])
		}
	}
}
