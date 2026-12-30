package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// awayFor is how long the holder of the chunk's other copy is away.
const awayFor core.Tick = 60_000_000

// handUp gives the disks that are up the next table, edited by edit, and the interval after it for a primary that asks for
// one, as after its restart, and runs until the group is active and recovered.
func (c *rcluster) handUp(edit func(t *Table)) {
	t := c.next(edit)
	c.noteTable(&t)
	var up []int
	for d := range c.reps {
		if c.s.Node(uint32(d)).Up() {
			up = append(up, d)
		}
	}
	c.hand(t, up...)
	c.untilActive()
	c.runFor(1_000_000)
	r := c.reps[c.primary(pg0)]
	if l := r.lead(pg0); l >= 0 && r.leads[l].asking {
		c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
	}
}

// clusterOf is a cluster of one placement group with that many copies.
func clusterOf(t *testing.T, replicas int, minLive uint8) *rcluster {
	tbl := rtable(1, minLive)
	p := &tbl.Pools[0]
	p.Replicas = uint8(replicas)
	for i := range p.PGs {
		p.PGs[i].Members = p.PGs[i].Members[:replicas]
	}
	return newRCluster(t, tbl)
}

// back starts disk d's node, unless it is up, once every node is done being away.
func (c *rcluster) back(d int) {
	if !c.s.Node(uint32(d)).Up() {
		c.runFor(awayFor)
	}
	if !c.s.Node(uint32(d)).Up() {
		c.s.Restart(uint32(d))
	}
	c.runFor(1_000_000)
}

// oldPunch is orderedBefore, after which the group peers in its next interval with the disk that is away marked down.
func oldPunch(t *testing.T, replicas int, session uint64, ended SessionTable, planted bool) (*rcluster, core.ChunkID, []core.RequestID) {
	c, ch, ids := orderedBefore(t, replicas, uint8(replicas-1), session, ended, planted, nil)
	c.handUp(func(t *Table) { mark(t, pg0, uint32(replicas), MarkDown) })
	return c, ch, ids
}

// orderedBefore has the primary of a chunk order a punch of session's with the last disk crashed, then hear table ended, as
// a node that stood still through a metadata restore does. It returns the cluster, with that disk still away and not
// marked down, the chunk, and the requests of the punch and, for a purger, of a client's write behind it.
func orderedBefore(t *testing.T, replicas int, minLive uint8, session uint64, ended SessionTable, planted bool, plant func(r *Replica)) (c *rcluster, ch core.ChunkID, ids []core.RequestID) {
	ch = chunkIn(pg0, 1, 0)
	c, ids = punchedAway(t, replicas, minLive, session, []core.ChunkID{ch}, 0, planted, plant)
	c.setSessions(ended, 0, replicas-2)
	return c, ch, ids
}

// punchedAway is orderedBefore up to the crash, before any disk hears a newer table, with chunks written and the one at punched punched.
func punchedAway(t *testing.T, replicas int, minLive uint8, session uint64, chunks []core.ChunkID, punched int, planted bool, plant func(r *Replica)) (c *rcluster, ids []core.RequestID) {
	c = clusterOf(t, replicas, minLive)
	for _, r := range c.reps[:replicas] {
		r.Store().plant.endedCompletes = planted
		if plant != nil {
			plant(r)
		}
	}
	ch := chunks[punched]
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	was := SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}
	for _, x := range chunks {
		c.writeWhole(pg0, x, 0, 1, 0x11)
	}
	if sweeps(session) {
		was.Deleting = []DeletingVolume{{Pool: testPool, Volume: ch.Volume, Since: 5, Round: 5}}
	}
	c.setSessions(was, 0, replicas-2, replicas-1)
	away := replicas - 1
	c.drop = func(_ int, a *core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == c.at(away) }
	ids = append(ids, c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = session, session&^purgerSessions, u.Incarnation }))
	if !sweeps(session) {
		ids = append(ids, c.update(c.pgFields(pg0), ch, 0, []byte{0x22}, 0, nil))
	}
	last := MakeVersion(2, uint32(1+len(ids)))
	for end := c.s.Time() + 2_000_000; (c.newest(0, ch) != last || c.newest(replicas-2, ch) != last) && c.s.Time() < end; {
		c.step()
	}
	if v, w := c.newest(0, ch), c.newest(replicas-2, ch); v != last || w != last {
		t.Fatalf("the disks not away hold %#x and %#x, want %#x", v, w, last)
	}
	c.s.CrashFor(uint32(away), awayFor)
	c.drop = nil
	c.runFor(10_000)
	for _, id := range ids {
		if rp, ok := c.cl.replies[id]; ok && rp.Status == StatusOK {
			t.Fatalf("request %d is answered %+v with disk %d away", id, rp, away+1)
		}
	}
	return c, ids
}

// A machine that stood still through a metadata restore leads a placement group when it wakes, and orders the punch of its
// own old purger or sweeper before it hears of the restore. The other copy's node is away, so nobody is answered, and the
// group peers without it once the session table has ended whoever sent the punch: the chunk keeps its bytes, on every disk,
// also past a restart of the disks and once the node that was away is back. With two of three copies on machines
// that stood still, the one that logged the punch second takes the chunk's bytes from the primary. One the table did not
// end frees the chunk, as every punch did, planted, whoever sent it.
func TestAPunchOrderedBeforeItsNodeHeardOfARestoreFreesNothing(t *testing.T) {
	for _, c := range []struct {
		name    string
		session uint64
		ended   SessionTable
		frees   bool
	}{
		{"purger", PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false},
		{"sweeper", SweeperSession(1), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false},
		{"purger of now", PurgerSession(4), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, true},
		{"sweeper of a listed volume", SweeperSession(1), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4, Deleting: []DeletingVolume{{Pool: testPool, Volume: 1, Since: 6, Round: 6}}}, true},
	} {
		for _, planted := range []bool{false, true} {
			for _, replicas := range []int{2, 3} {
				t.Run(c.name+map[bool]string{true: "/planted"}[planted]+map[int]string{2: "/2 copies", 3: "/3 copies"}[replicas], func(t *testing.T) {
					t.Parallel()
					r, ch, ids := oldPunch(t, replicas, c.session, c.ended, planted)
					for _, id := range ids {
						if rp := r.reply(id); !c.frees && !planted && rp.Status != StatusRefused {
							t.Errorf("request %d is answered %+v", id, rp)
						}
					}
					want := fill(core.BlockSize, 0x11)
					if c.frees || planted {
						want = make([]byte, core.BlockSize)
						if !sweeps(c.session) {
							want[0] = 0x22
						}
					}
					check := func(when string, disks int) {
						t.Helper()
						for d := range disks {
							if got := r.diskBlock(d, ch, 0); !bytes.Equal(got, want) {
								t.Errorf("%s disk %d holds %x, want %x", when, d+1, got[:4], want[:4])
							}
						}
						if got := r.readNow(pg0, ch, 0, core.BlockSize); !bytes.Equal(got, want) {
							t.Errorf("%s the chunk reads %x, want %x", when, got[:4], want[:4])
						}
					}
					check("peered,", replicas-1)
					for d := range replicas - 1 {
						r.s.CrashRandom(uint32(d))
						if !r.s.Node(uint32(d)).Up() {
							r.s.Restart(uint32(d))
						}
						r.runFor(1_000_000)
					}
					r.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
					check("restarted,", replicas-1)
					if r.s.Node(uint32(replicas - 1)).Up() {
						t.Fatal("the node that was away is back already")
					}
					r.runFor(awayFor)
					if !r.s.Node(uint32(replicas - 1)).Up() {
						r.s.Restart(uint32(replicas - 1))
					}
					r.handUp(func(t *Table) { mark(t, pg0, uint32(replicas), MarkUp) })
					check("with every node back", replicas)
				})
			}
		}
	}
}

// A machine that stood still through a metadata restore ordered or logged such a punch, heard of the restore, and one more
// disk fails: the one that ordered it restarts, which knows no longer that nobody was answered, or goes away from a group
// that serves with one copy, which leaves another that cannot tell. The placement group waits for the disk that lacks the punch,
// and the chunk keeps its bytes on every disk once it is back. A plant that decides without it, or keeps no record of the restore,
// frees the chunk.
func TestAPunchOfARestoredChunkWaitsForTheDiskThatLacksIt(t *testing.T) {
	now := SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
	next := func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }
	for _, o := range []struct {
		name     string
		replicas int
		minLive  uint8
		leaves   bool // the primary goes away, and the other disk that logged the punch leads
		plant    string
	}{
		{"the primary restarts, 2 copies", 2, 1, false, ""},
		{"the primary restarts, 3 copies", 3, 2, false, ""},
		{"the primary goes away, 3 copies that serve with one", 3, 1, true, ""},
		{"decided unheld, 2 copies", 2, 1, false, "unheld"},
		{"decided unheld, 3 copies that serve with one", 3, 1, true, "unheld"},
		{"the restore forgotten, 2 copies", 2, 1, false, "forgotten"},
	} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			away := o.replicas - 1
			plant := func(r *Replica) {
				r.plant.stoodUnheld = o.plant == "unheld"
				r.Store().plant.stoodForgotten = o.plant == "forgotten"
			}
			c, ch, _ := orderedBefore(t, o.replicas, o.minLive, PurgerSession(3), now, false, plant)
			c.runFor(100_000)
			if o.leaves {
				c.s.CrashFor(0, awayFor)
			} else if c.s.CrashRandom(0); !c.s.Node(0).Up() {
				c.s.Restart(0)
			}
			c.runFor(1_000_000)
			if !o.leaves {
				plant(c.reps[0])
			}
			gone := func(t *Table) {
				if next(t); o.leaves {
					mark(t, pg0, 1, MarkDown)
				}
				mark(t, pg0, uint32(o.replicas), MarkDown)
			}
			if o.plant != "" {
				c.handUp(gone)
			} else {
				tbl := c.next(gone)
				c.noteTable(&tbl)
				first, up := 0, []int{}
				for d := range o.replicas {
					if c.s.Node(uint32(d)).Up() {
						up = append(up, d)
					}
				}
				if o.leaves {
					first = 1
				}
				c.hand(tbl, up...)
				c.runFor(5_000_000)
				_, e := tbl.entry(pg0)
				if got := c.reps[first].PeeringHeld(pg0, e.Interval); !slices.Contains(got, uint32(away+1)) {
					t.Fatalf("the peering waits for %v, want disk %d", got, away+1)
				}
			}
			for d := range o.replicas {
				c.back(d)
			}
			c.handUp(func(t *Table) {
				for d := range o.replicas {
					mark(t, pg0, uint32(d+1), MarkUp)
				}
			})
			for d := range o.replicas {
				if got := c.diskBlock(d, ch, 0); (got[0] == 0x11) != (o.plant == "") {
					t.Errorf("disk %d holds %#x", d+1, got[0])
				}
			}
		})
	}
}

// What is left open (#546; models/voldel's neg-restore-open-restart and neg-restore-open-all): the disk that ordered the punch
// crashes before it heard of the restore, or every copy not marked down is on a machine that stood still, so the punch is
// answered. A case that keeps the chunk is closed: take it out here, in the model and in docs/design/safe-operations.md.
func TestAPunchOrderedBeforeItsNodeHeardOfARestoreStillFreesAChunkUnheardOrAnswered(t *testing.T) {
	now := SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
	freed := func(t *testing.T, c *rcluster, ch core.ChunkID, disks int) {
		t.Helper()
		for d := range disks {
			c.back(d)
		}
		c.handUp(func(t *Table) {
			for d := range disks {
				mark(t, pg0, uint32(d+1), MarkUp)
			}
		})
		for d := range disks {
			if got := c.diskBlock(d, ch, 0); got[0] == 0x11 {
				t.Errorf("disk %d holds %#x, want the chunk freed", d+1, got[0])
			}
		}
	}
	t.Run("the primary crashes before it hears", func(t *testing.T) {
		t.Parallel()
		c, ch, _ := orderedBefore(t, 2, 1, PurgerSession(3), SessionTable{}, false, nil)
		if c.s.CrashRandom(0); !c.s.Node(0).Up() {
			c.s.Restart(0)
		}
		c.runFor(1_000_000)
		c.setSessions(now, 0)
		c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1); mark(t, pg0, 2, MarkDown) })
		freed(t, c, ch, 2)
	})
	for _, replicas := range []int{2, 3} {
		t.Run(map[int]string{2: "the other copy was down before, 2 copies", 3: "the third copy was down before, 3 copies"}[replicas], func(t *testing.T) {
			t.Parallel()
			c := clusterOf(t, replicas, uint8(replicas-1))
			ch := chunkIn(pg0, 1, 0)
			c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
			c.writeWhole(pg0, ch, 0, 1, 0x11)
			c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, replicas-2, replicas-1)
			c.s.CrashFor(uint32(replicas-1), awayFor)
			c.handUp(func(t *Table) { mark(t, pg0, uint32(replicas), MarkDown) })
			c.until(c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = PurgerSession(3), 3, u.Incarnation }))
			c.setSessions(now, 0, replicas-2)
			freed(t, c, ch, replicas)
		})
	}
}
