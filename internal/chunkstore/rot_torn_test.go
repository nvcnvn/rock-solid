package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// tearUnsent, once a run, tears a write that its primary logged and no other member holds, while one member of three is down: from a
// random moment the primary's writes to the other are lost for up to a second, and once it logged one it restarts, that member goes down before the next
// peering, and the one that was down comes back. The peering keeps the write, in doubt, for the member that may hold it (#576).
func (rr *rotRun) tearUnsent() {
	r, c := rr.r, rr.r.c
	if rr.tears == nil || rr.torn || c.drop != nil && !rr.tearing {
		return
	}
	ms := r.members()
	down := slices.IndexFunc(ms, func(m Member) bool { return m.Mark == MarkDown })
	if len(ms) != 3 || down <= 0 || slices.ContainsFunc(ms, func(m Member) bool { return m.Leaving || m.Mark == MarkUp && !r.running(m) }) {
		if rr.tearing {
			rr.tearing, c.drop = false, nil
		}
		return
	}
	other := ms[3-down]
	p, o, back := c.node(ms[0].Disk), c.node(other.Disk), c.node(ms[down].Disk)
	if back < 0 || !c.s.Node(uint32(back)).Up() || c.reformat[p] || c.reformat[o] || !c.reps[p].Store().Serving() {
		return
	}
	if !rr.tearing {
		if r.busy() && rr.tears.Chance(1, 200) {
			until := c.s.Time() + 1_000_000
			rr.tearing = true
			c.drop = func(n int, a *core.Action) bool {
				return c.s.Time() < until && n == p && int(a.Peer.Node) == o && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite
			}
		}
		return
	}
	st := c.reps[p].Store()
	for _, ch := range r.chunks {
		ci, ok := st.chunkOf[PoolChunk{testPool, ch}]
		if !ok {
			continue
		}
		for _, oi := range st.chunks[ci].pending {
			w := st.ops[oi].version
			its, last := durableWrites(st, ch, w)
			if !last || w <= c.newest(o, ch) || w <= gatedWhole(c.reps[o].Store(), PoolChunk{testPool, ch}) {
				continue
			}
			it := its[len(its)-1]
			at := it.lba + core.LBA(it.headerBlocks)
			c.s.Node(uint32(p)).Disk(0).StickyBad(at, at, sim.DamageRead)
			c.tape.Record(ch.Hash(), 0, p, "disk %d's record of %v at %s, which no member holds, tears at LBA %d", c.ids[p], ch, ver(w), at)
			c.noteRot(p, ch, uint64(it.entry.First), w)
			rr.regions = append(rr.regions, rotRegion{p, at, at, sim.DamageRead, ch, w, rr.recordOf(p, it.lba), c.ids[p]})
			rr.torn, rr.tearing, c.drop = true, false, nil
			c.s.CrashRandom(uint32(p))
			c.s.CrashFor(uint32(o), core.Tick(1+rr.tears.Below(5))*sim.Heartbeat)
			delete(r.a.down, ms[down].Disk)
			r.a.down[other.Disk], r.tainted[other.Disk] = c.s.Time(), true
			r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{ms[0].Disk, ms[down].Disk, other.Disk}})
			r.publish()
			return
		}
	}
}

func runTorn(t *testing.T, seed uint64, plant *peerPlant) (*primaryRun, error) {
	return runPrimaryRunOn(t, seed, plant, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707), tears: core.NewRand(seed ^ 0x576)})
}

// The rot run reaches a write torn on its primary with the one member that may hold it down, and with peering planted to fix what it
// kept in doubt for good, leaves a chunk unfound that no disk can end.
func TestTheRotRunTearsWritesNoMemberHolds(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 0, seeds.For(21, 100), func(seed uint64) (bool, error) {
		_, err := runTorn(t, seed, &peerPlant{inv: invWaitsForADisk, set: func(r *primaryRun) { r.c.replicaPlants.keptInDoubtForGood = true }})
		return breaks(err, invWaitsForADisk)
	}) {
		t.Errorf("no seed broke %q with keptInDoubtForGood", invWaitsForADisk)
	}
}
