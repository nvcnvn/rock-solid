package node

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// overdue reports whether a process still at its job had callsWithin to end it, from from or, if later, from when its
// file's PG last served no call for a disk the leader holds down by design (heldDown). Placement refills that disk's
// member degraded_refill_after from its mark, so the wait ends. So does a call on a chunk whose one source is a failed disk
// that waits out its minute (waitsNormal).
func (w *swarmRun) overdue(from core.Tick) bool {
	l, now := w.nodesRun.leader(), w.s.Time()
	for _, m := range w.mounts {
		for _, p := range m.procs {
			if p.closed && !p.p.Busy() {
				continue
			}
			if l >= 0 && w.heldStopped(w.vs[l].h.Control(), p) {
				p.heldAt = now
			}
			if now-max(from, p.heldAt) >= callsWithin {
				return true
			}
		}
	}
	return false
}

// heldStopped reports whether c holds a disk down of a PG that serves no call, the PG of p's file, which is one chunk, or down as failed while it alone can serve that chunk.
func (w *swarmRun) heldStopped(c *meta.Control, p *swarmProc) bool {
	ino, ok := w.inos[p.fileName()]
	if !ok {
		return false
	}
	pt := c.Table().Pools[0]
	pg := core.PGID{Pool: runPool, Index: core.PGIndexOf(core.ChunkID{Volume: 1, Inode: core.InodeID(ino)}.Hash(), uint32(len(pt.PGs)))}
	held, failed, up := false, false, 0
	now := w.s.Node(uint32(w.nodesRun.leader()) + firstVoter).Clock().Read(w.s.Time()).Boot
	for _, m := range pt.PGs[pg.Index].Members {
		held, failed = held || heldDown(c.Detector(), m.Disk), failed || waitsNormal(c.Detector(), m.Disk, now)
		if m.Mark != chunkstore.MarkDown {
			up++
		}
	}
	ld := c.Lead(pg)
	return held && (up < int(pt.MinLive) || ld == nil || !ld.Active) || failed && w.unfoundIn(ino, 0)
}

// meets514 reports whether a process still at its job waits as issue #514 has it: its file's PG serves with a chunk unfound while the leader
// holds a disk of the PG down.
func (w *swarmRun) meets514() bool {
	l := w.nodesRun.leader()
	if l < 0 {
		return false
	}
	c := w.vs[l].h.Control()
	pt := c.Table().Pools[0]
	for _, m := range w.mounts {
		for _, p := range m.procs {
			ino, ok := w.inos[p.fileName()]
			if p.closed && !p.p.Busy() || !ok {
				continue
			}
			pg := core.PGID{Pool: runPool, Index: core.PGIndexOf(core.ChunkID{Volume: 1, Inode: core.InodeID(ino)}.Hash(), uint32(len(pt.PGs)))}
			if ld := c.Lead(pg); ld != nil && ld.Active && ld.Unfound > 0 &&
				slices.ContainsFunc(pt.PGs[pg.Index].Members, func(m chunkstore.Member) bool { return heldDown(c.Detector(), m.Disk) }) {
				return true
			}
		}
	}
	return false
}

// heldDraw has a storage node go down flap_count times, so that its disks are held down though it runs again.
func heldDraw(node int) swarmDraw {
	d := swarmDraw{jobs: [...]int{jobSync, jobLog, jobSync, jobLog, jobSync, jobFile}, disk: runDisk{replicas: 2}, writeBack: swarmWriteBack}
	for i := range chunkstore.FlapCount {
		d.plan = append(d.plan, fault{at: 14_000_000 + core.Tick(i)*10_000_000, kind: faultStore, target: node, down: chunkstore.NodeDownAfter + 2*Interval})
	}
	return d
}

// The calls on the PGs of a disk held down wait for the refill of its members: the run waits with them, and then asks
// each to return as ever, within callsWithin of when its PG serves again: at seed 11 that is just before the others'
// time is up. Whether a call is at such a PG as callsWithin ends is the seed's draw, so one run of a few shows it.
// A run that meets issue #514, where the disk held down answers peering without a write that an up member holds whole and a call at that chunk
// waits for the disk, is taken again on another seed: 1 in 10 or so does.
func TestTheSwarmRunWaitsOutADiskHeldDown(t *testing.T) {
	var waited core.Tick
	for _, c := range []struct {
		seed uint64
		node int
	}{{0, firstStore + 1}, {5, firstStore + 1}, {6, firstStore + 1}, {11, firstStore + 2}} {
		seeds.Find(t, c.seed, 5, "a run that does not meet issue #514", func(seed uint64) bool {
			w := newSwarmRun(t, seed, heldDraw(c.node), nil)
			if err := w.run(); err != nil && w.meets514() {
				t.Logf("seed %d, node %d meets issue #514: %v", seed, c.node, err)
				return false
			} else if err != nil {
				t.Fatalf("seed %d, node %d: %v", seed, c.node, err)
			}
			t.Logf("seed %d, node %d: waited %d us", seed, c.node, w.waitedHeld)
			waited += w.waitedHeld
			return true
		})
	}
	if waited == 0 {
		t.Fatal("no run waited for a disk held down, so its case never came")
	}
}

// A disk held down excuses no bug beside it: the run fails when placement never refills the disk's members, when the
// refilled ones never get their chunks, and when a PG with no such disk stops for as long as the wait may take.
func TestADiskHeldDownHidesNoOtherStop(t *testing.T) {
	for name, plant := range map[string]func(w *swarmRun){
		"no refill": func(w *swarmRun) {
			l := w.nodesRun.leader()
			if l < 0 {
				return
			}
			det, now := w.vs[l].h.Control().Detector(), w.s.Node(uint32(l)+firstVoter).Context().Now
			for _, d := range w.vs[l].h.Control().Disks() {
				if heldDown(det, d.ID) {
					det.SetDownSince(d.ID, now)
				}
			}
		},
		"no recovery": eachReplica((*chunkstore.Replica).PlantNoRecovery),
		"another PG stops": func(w *swarmRun) {
			if at := w.begun + swarmFor; w.started && len(w.cuts) == 0 && w.s.Time() > at+swarmQuiet-Interval && w.s.Time() < at+swarmQuiet {
				w.cutLink(firstStore, firstStore+1, callsWithin+10*Interval)
			}
		},
	} {
		w := newSwarmRun(t, 1, heldDraw(firstStore+2), plant)
		if err := w.run(); err == nil || !strings.Contains(err.Error(), "a call had not returned") {
			t.Errorf("%s: the run ends with %v", name, err)
		}
	}
}
