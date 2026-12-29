package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// decisionRot is rotDecision's draws, its disks' log plants and how far it is: cut while member out is cut off from the primary's writes, and
// ch and version the write it lacks once it is out of the PG, with gap set to wait until a table records the next interval active.
type decisionRot struct {
	rng      *core.Rand
	log      disklog.Plants
	cut, gap bool
	until    core.Tick
	out      uint32
	ch       core.ChunkID
	version  uint64
	rots     int
}

// maxDecisionRots bounds the decision records rotDecision rots in a run.
const maxDecisionRots = 3

func (rr *rotRun) logPlants() disklog.Plants {
	switch {
	case rr != nil && rr.decision != nil:
		return rr.decision.log
	case rr != nil && rr.header != nil:
		return rr.header.log
	}
	return disklog.Plants{}
}

// rotDecision rots the header of a disk's newest record while it is the decision that kept an acknowledged write one member of three lacks, and
// restarts the disk with that member back and the other one down, so nobody but the disk can say what the decision kept (#583). One sector rots,
// which the header's others rebuild, or, once a table records the interval active and so proves the decision, its parity too.
func (rr *rotRun) rotDecision() {
	if rr.decision == nil || rr.decision.rots >= maxDecisionRots {
		return
	}
	x, r, c := rr.decision, rr.r, rr.r.c
	now, ms := c.s.Time(), r.members()
	if len(ms) != 3 || x.cut && (now >= x.until || !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == x.out })) || slices.ContainsFunc(ms, func(m Member) bool {
		n := c.node(m.Disk)
		return m.Leaving || m.Mark != MarkUp && (m.Disk != x.out || x.version == 0) || n < 0 || !c.s.Node(uint32(n)).Up() || !c.reps[n].Store().Serving()
	}) {
		rr.endCut()
		return
	}
	if !x.cut {
		o := ms[1+x.rng.Below(2)]
		if c.drop != nil || !r.busy() || !x.rng.Chance(1, 200) {
			return
		}
		x.cut, x.gap, x.until, x.out = true, x.rng.Chance(1, 2), now+2_000_000, o.Disk
		from, to, until := c.node(ms[0].Disk), c.node(o.Disk), x.until
		c.drop = func(n int, a *core.Action) bool {
			return c.s.Time() < until && n == from && int(a.Peer.Node) == to && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite
		}
		return
	}
	_, e := c.table.entry(pg0)
	both := slices.DeleteFunc(slices.Clone(ms), func(m Member) bool { return m.Disk == x.out })
	p, q := c.node(both[0].Disk), c.node(both[1].Disk)
	whole := func(n int, ch core.ChunkID) uint64 { return c.reps[n].Store().newestWhole(testPool, ch) }
	if x.version == 0 {
		for _, ch := range r.chunks {
			w := whole(p, ch)
			if intervalOf(w) == e.Interval && whole(q, ch) == w && c.newest(c.node(x.out), ch) < w && gatedWhole(c.reps[c.node(x.out)].Store(), PoolChunk{testPool, ch}) < w {
				x.ch, x.version, rr.quiet = ch, w, true
				r.a.down[x.out], r.tainted[x.out] = now, true
				r.publish()
				return
			}
		}
		return
	}
	i := c.reps[p].lead(pg0)
	if i < 0 || !c.reps[p].leads[i].active || c.reps[p].leads[i].interval != e.Interval || e.Interval == intervalOf(x.version) || x.gap && e.Activated != e.Interval {
		return
	}
	for k, m := range both {
		n, other := c.node(m.Disk), both[1-k].Disk
		disk := c.s.Node(uint32(n)).Disk(0)
		at, h := newestRecord(disk, uint64(c.reps[n].Store().sb.SegmentBlocks))
		if whole(n, x.ch) != x.version || h.Layout.DataBlocks != 0 || !slices.ContainsFunc(h.Entries, func(e disklog.Entry) bool { return e.Kind == disklog.EntryDecision }) {
			continue
		}
		sectors := 1
		if x.gap {
			sectors = 2
		}
		tear(disk, at, h, sectors)
		c.tape.Record(x.ch.Hash(), 0, n, "disk %d's record of decision %d, its newest, at LBA %d loses %d sectors of its header", m.Disk, e.Interval, at, sectors)
		x.rots, x.version = x.rots+1, 0
		x.cut, rr.quiet, c.drop = false, false, nil
		if x.gap {
			// A record after this one, once it lands, vouches for it, and a disk with a hole under a vouched header does not start.
			c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		} else {
			r.a.acts = len(c.activations) // No table heard that the interval is active.
			c.s.CrashRandom(uint32(n))
		}
		c.s.CrashFor(uint32(c.node(other)), core.Tick(1+x.rng.Below(5))*sim.Heartbeat)
		delete(r.a.down, x.out)
		r.a.down[other], r.tainted[other] = now, true
		r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{m.Disk, x.out, other}})
		r.publish()
		return
	}
	rr.endCut()
}

// endCut ends the cut with nothing rotted. The member restarts, as one whose connection dropped would have the primary send it all it lacks.
func (rr *rotRun) endCut() {
	if rr == nil || rr.decision == nil || !rr.decision.cut {
		return
	}
	x, c := rr.decision, rr.r.c
	x.cut, x.version, rr.quiet, c.drop = false, 0, false, nil
	if n := c.node(x.out); n >= 0 && c.s.Node(uint32(n)).Up() {
		c.s.CrashRandom(uint32(n))
	}
}

func runDecisionRot(t *testing.T, seed uint64, plant *peerPlant, log disklog.Plants) (*primaryRun, error) {
	return runPrimaryRunOn(t, seed, plant, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707), decision: &decisionRot{rng: core.NewRand(seed ^ 0x583), log: log}})
}

// The rot run loses an acknowledged write where recovery drops a decision's damaged record without a word, and where peering takes the older
// decision of a disk that a table proves lost one at its word.
func TestTheRotRunRotsTheDecisionThatKeptAWrite(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]struct {
		log disklog.Plants
		set func(*primaryRun)
	}{
		"DecisionDropped": {disklog.Plants{DecisionDropped: true}, func(*primaryRun) {}},
		"gapVouches":      {disklog.Plants{}, func(r *primaryRun) { r.c.replicaPlants.gapVouches = true }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !seeds.Catch(t, nil, 0, seeds.For(6, 60), func(seed uint64) (bool, error) {
				_, err := runDecisionRot(t, seed, &peerPlant{inv: invKeptWritten, set: p.set}, p.log)
				return breaks(err, invKeptWritten)
			}) {
				t.Errorf("no seed broke %q", invKeptWritten)
			}
		})
	}
}
