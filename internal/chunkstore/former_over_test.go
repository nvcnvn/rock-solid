package chunkstore

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// formerOver is what happens once interval 3 read the chunk from disk 3, which the PG left, and holds the refill gated on its primary,
// disk 1: run leads the PG on, and the chunk then reads as a block of want, or as unfound for 0.
type formerOver struct {
	run  func(c unfoundRig)
	want byte
}

var both = []Member{{Disk: 1}, {Disk: 2}}

// onto starts interval k with members and lets interval 3's copy to disk 2, now too late, through.
func (c unfoundRig) onto(k uint32, members ...Member) {
	c.t.Helper()
	heldReplyTable(c.rcluster, k, false, members...)
	c.drop = nil
	c.untilActive()
}

var formerOvers = map[string]formerOver{
	"same-primary": {func(c unfoundRig) { c.onto(4, both...) }, 8},
	"source-restarts": {func(c unfoundRig) {
		c.restart(3)
		c.onto(4, both...)
	}, 8},
	"source-loses-it": {func(c unfoundRig) {
		c.loseTop(3, c.top(3, c.ch))
		c.restart(3)
		c.onto(4, both...)
	}, 8},
	"source-cut-off": {func(c unfoundRig) {
		c.cutOff3()
		c.onto(4, both...)
	}, 8},
	"source-cut-off-other-primary": {func(c unfoundRig) {
		c.cutOff3()
		c.onto(4, Member{Disk: 2}, Member{Disk: 1})
	}, 8},
	"source-cut-off-and-restarted": {func(c unfoundRig) {
		c.cutOff3()
		c.onto(4, both...)
		c.runFor(3 * RetryAfter)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"the-copy-lost-too": {func(c unfoundRig) {
		c.cutOff3()
		c.plant(func(p *replicaPlants) { p.noRecovery = true })
		c.onto(4, both...)
		c.loseTop(1, c.top(1, c.ch))
		c.restart(1)
		c.onto(5, both...)
	}, 0},
	"primary-restarts": {func(c unfoundRig) {
		c.crash(1)
		c.onto(4, both...)
	}, 8},
	"primary-restarts-after": {func(c unfoundRig) {
		c.onto(4, both...)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"a-write-after": {func(c unfoundRig) {
		c.onto(4, both...)
		c.overwrite()
		c.onto(5, both...)
	}, 9},
	"other-primary-writes": {func(c unfoundRig) {
		c.onto(4, Member{Disk: 2}, Member{Disk: 1})
		c.overwrite()
		c.onto(5, both...)
	}, 9},
	"primary-down-for-a-write": {func(c unfoundRig) {
		c.onto(4, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3})
		c.overwrite()
		c.onto(5, both...)
	}, 9},
	"source-back-and-written": {func(c unfoundRig) {
		c.onto(4, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
		c.overwrite()
		c.onto(5, both...)
	}, 9},
	"given-up": {func(c unfoundRig) {
		c.cutOff3()
		c.giveUpGated(4)
	}, 8},
	"given-up-and-restarted": {func(c unfoundRig) {
		c.cutOff3()
		c.giveUpGated(4)
		// Disk 1 meets its lost record again, so its copy counts no more: disk 2 needs its own by then.
		c.runFor(3 * RetryAfter)
		c.restart(1)
		c.onto(5, both...)
	}, 8},
	"twice": {func(c unfoundRig) {
		c.onto(4, both...)
		c.onto(5, Member{Disk: 2}, Member{Disk: 1})
		c.onto(6, both...)
	}, 8},
}

// giveUpGated has an operator give up the chunk in the current interval, as from a report sent before disk 3 was read.
func (c unfoundRig) giveUpGated(k uint32) {
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, GiveUp{Interval: e.Interval, Drop: true, Chunks: []core.ChunkID{c.ch}})
		setInterval(t, pg0, k)
	}), false)
	c.drop = nil
	c.untilActive()
}

// overwrite writes a block of 9s as a client does, again each time the chunk is still unfound or its interval ends.
func (c unfoundRig) overwrite() {
	c.t.Helper()
	for range 20 {
		id := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		if c.reply(id).Status == StatusOK {
			return
		}
		c.runFor(RetryAfter)
	}
	c.t.Fatal("no write of 9s is answered OK")
}

func (c unfoundRig) cutOff3() {
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
}

// formerOverRun has X, a block of 7s, on disks 1 to 3, and Y, of 8s, acknowledged before disk 3 leaves, or after it if stale. Disks 1
// and 2 lose Y in turn. Interval 3 leaves the chunk unfound, reads it from disk 3 and orders the refill, whose copy to disk 2 is lost,
// so disk 1's stays gated.
func formerOverRun(t *testing.T, stale bool, set func(*replicaPlants)) unfoundRig {
	t.Helper()
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Leaving: true}}
	c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
	c.plant(set)
	c.acked(c.ch, 7)
	if !stale {
		c.acked(c.ch, 8)
	}
	noRecovery := func(on bool) { c.plant(func(p *replicaPlants) { p.noRecovery = on }) }
	noRecovery(true)
	k := uint32(2)
	if stale {
		c.onto(k, both...)
		c.acked(c.ch, 8)
		k++
	}
	c.loseTop(1, c.top(1, c.ch))
	c.restart(1)
	c.onto(k, both...)
	c.loseTop(2, c.top(2, c.ch))
	c.restart(2)
	noRecovery(false)
	c.loseCopies()
	heldReplyTable(c.rcluster, k+1, false, both...)
	c.untilGated(0)
	return c
}

// loseCopies loses every recovery write a primary sends.
func (c unfoundRig) loseCopies() {
	c.drop = func(_ int, a *core.Action) bool {
		return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindRecover
	}
}

// untilGated runs the cluster until node n's disk holds a refill of the chunk logged and not mapped.
func (c unfoundRig) untilGated(n int) {
	c.t.Helper()
	gated := func() bool {
		st := c.reps[n].Store()
		ci, ok := st.chunkOf[PoolChunk{testPool, c.ch}]
		return ok && slices.ContainsFunc(st.chunks[ci].pending, func(oi int32) bool {
			return st.ops[oi].req.Recover && st.ops[oi].left == 0 && st.ops[oi].err == nil
		})
	}
	for i := 0; !gated(); i++ {
		if i > 1_000_000 || !c.step() {
			c.t.Fatalf("disk %d never holds the refill gated", n+1)
		}
	}
}

// A primary's refill read from a disk the PG left is on its own log as the interval ends. Whatever happens then, to that disk too, reads
// return the last write acknowledged, as the primary's disk holds Y whole, or the chunk is unfound once that disk lost it (#520, #524). With sourceUnproven and a source that missed Y,
// X is read in Y's place. With lateCopyListed, once disk 3 is cut off, the chunk is unfound though disk 1 holds Y.
func TestARefillFromADiskThePGLeftThatMapsAnIntervalLateServesNothingOlder(t *testing.T) {
	t.Parallel()
	for name, x := range formerOvers {
		c := formerOverRun(t, false, func(*replicaPlants) {})
		x.run(c)
		if st, b := readBlock(c.rcluster, c.ch); st == StatusOK && b[0] != x.want {
			t.Errorf("%s: the chunk reads as byte %d at once, want %d", name, b[0], x.want)
		}
		c.runFor(6 * RetryAfter)
		st, b := readBlock(c.rcluster, c.ch)
		if x.want == 0 && st != StatusUnfound || x.want != 0 && (st != StatusOK || b[0] != x.want) {
			t.Errorf("%s: the chunk reads as status %v, byte %v, want %d", name, st, b[:min(1, len(b))], x.want)
		}
	}
	c := formerOverRun(t, true, func(p *replicaPlants) { p.sourceUnproven = true })
	c.onto(5, both...)
	c.runFor(6 * RetryAfter)
	if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 7 {
		t.Errorf("with sourceUnproven the chunk reads as status %v, byte %v, not X", st, b[:min(1, len(b))])
	}
	c = formerOverRun(t, false, func(p *replicaPlants) { p.lateCopyListed = true })
	formerOvers["source-cut-off"].run(c)
	c.runFor(6 * RetryAfter)
	if st, _ := readBlock(c.rcluster, c.ch); st != StatusUnfound {
		t.Errorf("with lateCopyListed and disk 3 cut off the chunk reads as status %v", st)
	}
}

// The same with the tables the leader computes, for the spec: interval 5 reads disk 3, disk 1 is marked down and up, and interval 7 maps
// the refill. For the spec to reject, CONFORM_PLANTS keeps with sourceUnproven the run whose disk 3 missed the last write, without the
// record that the read found the chunk, so that the copy itself is refused; and with lateCopyListed the run whose copy lands too late.
func TestConformScriptedLateRefill(t *testing.T) {
	t.Parallel()
	plants := strings.Fields(os.Getenv("CONFORM_PLANTS"))
	refuses := false
	// Disk 1 has the table that ends interval 5 first, so it refuses the copy sent again as its link to disk 2 comes back. Disk 2 would
	// ask for the interval that table starts: the spec has no step for the ask, as it has none for a copy refused so.
	refuse := func(c unfoundRig, next Table) {
		if !refuses {
			return
		}
		refuses, c.drop = false, nil
		c.s.Partition(0, 1, false)
		c.runFor(core.PeerTimeout)
		c.plant(func(p *replicaPlants) { p.neverAskOnFail = true })
		c.noteAndSet(next, 0)
		c.s.Heal(0, 1)
		for i := 0; len(c.reps[1].recs) > 0; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("disk 1 never refuses its copy")
			}
		}
	}
	run := func(name string, stale bool, between func(c unfoundRig), drop ...trace.Name) {
		marks := map[uint32]Mark{}
		c, next := lateReportRun(t, lateReport{between: 3, hold: true, stale: stale, marks: marks, before: refuse}, false)
		c.untilGated(1)
		between(c)
		marks[1] = MarkDown
		next(Inputs{Activations: []PGInterval{{pg0, 5}}})
		c.drop, marks[1] = nil, MarkUp
		next(Inputs{})
		conformWrite(t, "scripted-late-refill-"+name, c.rcluster, drop...)
	}
	run("base", false, func(unfoundRig) {})
	run("source-restarts", false, func(c unfoundRig) { c.restart(3) })
	run("source-formatted", false, func(c unfoundRig) {
		c.logs[2], c.reformat[2] = 0xf0f0, true
		c.onFormat = func(int) uint32 { return 4 }
		c.restart(3)
	})
	run("member-refuses", false, func(unfoundRig) { refuses = true })
	if slices.Contains(plants, "sourceUnproven") {
		run("unproven", true, func(unfoundRig) {}, trace.OutFullRead)
	}
	if slices.Contains(plants, "lateCopyListed") {
		run("listed", false, func(c unfoundRig) { c.plant(func(p *replicaPlants) { p.lateCopyListed = true }) })
	}
}
