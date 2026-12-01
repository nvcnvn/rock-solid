package chunkstore

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// invVolumeSwept is the volume sweep run's check, property NoChunkOfDeletedVolume of the volume deletion model.
const invVolumeSwept = "once every disk swept a deleted volume, none of its chunks holds data in its newest version"

// volSweep deletes the client run's volume once its writers stopped: it fences the second session
// at its stop, and once every disk marked up holds that fence starts a sweeper of the volume per
// disk, each under a purger session of its own, and restarts one of them a random time later, its
// client and the punches it has not sent lost.
type volSweep struct {
	plant   sweepPlants
	stop    core.Tick
	started bool
	crashAt core.Tick
	crashed bool
	ws      []*clientWriter
	punched map[core.RequestID]core.ChunkID
}

// punch is the chunk of sweeper punch id; a run without a sweep has none.
func (v *volSweep) punch(id core.RequestID) (core.ChunkID, bool) {
	if v == nil {
		return core.ChunkID{}, false
	}
	ch, ok := v.punched[id]
	return ch, ok
}

// sweep hands the writer's Sweeper its next call; one that sent nothing tries again 50 ms later.
func (w *clientWriter) sweep(ctx *core.Context, acts []core.Action) []core.Action {
	c := w.n.r.d.rcluster
	if !c.s.Node(uint32(w.disk)).Up() {
		w.idle = c.s.Time() + 50_000
		return acts
	}
	before := w.sw.token
	var swept bool
	var err error
	acts = w.call(ctx, acts, nil, func(ctx *core.Context, o *ClientOutput) {
		swept, err = w.sw.Next(ctx, c.reps[w.disk], w.cl, o)
	})
	for t := before + 1; t <= w.sw.token; t++ {
		w.left[t] = core.ChunkSize
	}
	if err != nil {
		w.n.err = fmt.Errorf("%s: disk %d's sweeper: %v", invVolumeSwept, w.disk, err)
	}
	if swept {
		w.swept = true
		if w.sw.plant.sweptOnSend {
			w.stop = c.s.Time()
		}
	} else if w.sw.token == before {
		w.idle = c.s.Time() + 50_000
	}
	return acts
}

// sweeper adds node disk's sweeper of incarnation inc, starting now.
func (v *volSweep) sweeper(n *clientNode, disk int, inc uint64) *clientWriter {
	c := n.r.d.rcluster
	i := len(n.ws)
	sw := NewSweeper(testPool, 1)
	sw.plant = v.plant
	w := &clientWriter{n: n, i: i, rng: n.r.rng.Fork(), start: c.s.Time(), stop: math.MaxInt64, ops: map[uint64]faultOp{}, left: map[uint64]uint32{},
		parts: map[core.RequestID]clientPart{}, reissued: true, sw: sw, disk: disk}
	w.cl = NewClient(ClientConfig{Session: PurgerSession(uint64(100 + disk)), Incarnation: inc, IDBase: core.RequestID(i+1) * clientIDSpan})
	if x := c.hist; x != nil {
		w.hist = x.clients
		x.clients++
	}
	n.ws = append(n.ws, w)
	c.s.Node(c.client.Node).AddActor(c.client, w)
	return w
}

func (v *volSweep) tend(r *readRun, n *clientNode) {
	c, now := r.d.rcluster, r.d.s.Time()
	switch {
	case now < v.stop || c.sessions.Version == 0:
	case c.sessions.Version == 1:
		c.sessions = SessionTable{Version: 2, Next: 3}
	case !v.started && r.fenced():
		v.started, v.crashAt = true, now+core.Tick(r.rng.Below(3_000_000))
		for k := range c.reps {
			v.ws = append(v.ws, v.sweeper(n, k, 1))
		}
	case v.started && !v.crashed && now >= v.crashAt:
		v.crashed = true
		k := int(r.rng.Below(uint64(len(v.ws))))
		if old := v.ws[k]; !old.swept {
			old.stop = now
			v.ws[k] = v.sweeper(n, k, 2)
		}
	}
}

func (v *volSweep) done() bool {
	return v.started && !slices.ContainsFunc(v.ws, func(w *clientWriter) bool { return !w.swept })
}

// check reports a disk whose sweep did not end, or a chunk of the volume that holds data in its
// newest version on any disk.
func (v *volSweep) check(c *rcluster) error {
	if !v.done() {
		var st []string
		for _, w := range v.ws {
			st = append(st, fmt.Sprintf("node %d swept %v, %d punches unanswered, pass at PG %d found %v", w.disk, w.swept, w.sw.sent, w.sw.pg, w.sw.found))
		}
		return fmt.Errorf("%s: the sweep did not end: %s", invVolumeSwept, strings.Join(st, "; "))
	}
	pgs := uint32(len(c.table.pool(testPool).PGs))
	for k, rep := range c.reps {
		for pg := range pgs {
			for _, ch := range rep.Store().Index().VolumeChunks(nil, testPool, 1, pg, pgs) {
				mine, _ := rep.Store().Index().Chunk(testPool, ch)
				if !slices.ContainsFunc(c.reps, func(o *Replica) bool {
					theirs, _ := o.Store().Index().Chunk(testPool, ch)
					return theirs.Version > mine.Version
				}) {
					return fmt.Errorf("%s: node %d holds %v live at %#x, its newest version", invVolumeSwept, k, ch, mine.Version)
				}
			}
		}
	}
	return nil
}

func runSweepRun(t *testing.T, seed uint64, plant sweepPlants) error {
	return runReadRun(t, seed, true, true, &readPlant{set: func(r *readRun) { r.sweep = &volSweep{plant: plant, punched: map[core.RequestID]core.ChunkID{}} }})
}

// Model voldel's NoChunkOfDeletedVolume on the client run: once its writers' sessions are fenced,
// every disk sweeps the volume while primaries change, nodes are cut off, paused and rebooted, and
// one sweeper restarts mid-sweep; once each disk reported, no chunk of the volume holds data in its
// newest version on any disk.
func TestNoChunkOfADeletedVolumeOutlivesItsSweep(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runSweepRun(t, seed, sweepPlants{}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Model voldel's neg-done-on-send: a disk reported swept at the end of a pass that sent its
// punches, its sweeper stopped there, loses a punch its primary never ordered.
func TestPlantedSweepBugLeavesAChunk(t *testing.T) {
	t.Parallel()
	err := runSweepRun(t, 0, sweepPlants{sweptOnSend: true})
	if err == nil || !strings.Contains(err.Error(), invVolumeSwept) {
		t.Fatalf("the planted sweep at seed 0: %v", err)
	}
}
