package chunkstore

import (
	"bytes"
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

// volSweep deletes the client run's volume while its second writer still writes: at stop the
// session table lists the volume, and once every disk marked up acknowledges that table a newer one
// marks the round acknowledged and a sweeper of the volume starts per disk, each under its
// disk's SweeperSession, which passes only while its store holds that table and acknowledges the round
// itself (Store.Sweeps), and restarts one not yet swept a random time later, its client and the
// punches it has not sent lost.
type volSweep struct {
	plant   sweepPlants
	stop    core.Tick
	started bool
	crashAt core.Tick
	crashed bool
	ws      []*clientWriter
	punched map[core.RequestID]core.ChunkID
	kill    *sweepKill
	// gaveUp counts the chunks giveUp gave up.
	gaveUp int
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
	if _, ok := c.reps[w.disk].Store().Sweeps(testPool, 1); !c.s.Node(uint32(w.disk)).Up() || !ok {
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
	sw := NewSweeper(testPool, 1, 0)
	sw.plant = v.plant
	w := &clientWriter{n: n, i: i, node: c.client, rng: n.r.rng.Fork(), start: c.s.Time(), stop: math.MaxInt64, ops: map[uint64]faultOp{}, left: map[uint64]uint32{},
		parts: map[core.RequestID]clientPart{}, reissued: true, sw: sw, disk: disk}
	w.cl = NewClient(ClientConfig{Session: SweeperSession(uint32(disk)), Incarnation: inc, IDBase: core.RequestID(i+1) * clientIDSpan})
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
	if v.kill != nil {
		v.kill.tend(r, n)
	}
	switch {
	case now < v.stop || c.sessions.Version == 0:
	case c.sessions.Version == 1:
		c.sessions = SessionTable{Version: 2, Next: 3, Live: c.sessions.Live, Deleting: []DeletingVolume{{Pool: testPool, Volume: 1, Since: 2, Round: 2, Next: 3}}}
		for n := range r.due {
			r.due[n] = now + core.Tick(r.rng.Below(uint64(RetryAfter)))
		}
	case !v.started && r.fenced(true):
		v.started, v.crashAt = true, now+core.Tick(r.rng.Below(3_000_000))
		acked := c.sessions.Deleting[0]
		acked.Acked = true
		c.sessions = SessionTable{Version: 3, Next: 3, Live: c.sessions.Live, Deleting: []DeletingVolume{acked}}
		for n := range r.due {
			r.due[n] = now + core.Tick(r.rng.Below(uint64(RetryAfter)))
		}
		for k := range c.reps {
			v.ws = append(v.ws, v.sweeper(n, k, 1))
		}
	case v.started && !v.crashed && now >= v.crashAt:
		v.crashed = true
		var open []int
		for k, w := range v.ws {
			if !w.swept {
				open = append(open, k)
			}
		}
		if len(open) > 0 {
			k := open[r.rng.Below(uint64(len(open)))]
			v.ws[k].stop = now
			v.ws[k] = v.sweeper(n, k, 2)
		}
	}
}

// giveUp gives up, as an operator does, each chunk a primary counts unfound at a version no disk holds whole: a punch of
// one waits for that, so its sweep ends no sooner. One that a disk does hold is left, for the run to fail on.
func (v *volSweep) giveUp(r *readRun) {
	c := r.d.rcluster
	p := c.table.pool(testPool)
	for i := range p.PGs {
		pg, e := core.PGID{Pool: testPool, Index: uint32(i)}, &p.PGs[i]
		d, ok := e.primary()
		if !ok {
			continue
		}
		rep := c.reps[c.node(d)]
		lead, ok := rep.Lead(pg, e.Interval)
		if !ok {
			continue
		}
		for _, k := range rep.UnfoundKept(pg, nil) {
			if !slices.ContainsFunc(c.ids, func(d uint32) bool { return c.listed(c.node(d), k.Chunk).Whole == k.Version }) {
				lead.Chunks = append(lead.Chunks, k.Chunk)
			}
		}
		if g, err := CheckGiveUp(pg, e, func(uint32) bool { return false }, &lead); err == nil {
			r.d.a.giveUps = append(r.d.a.giveUps, g)
			v.gaveUp += len(g.Chunks)
		}
	}
}

func (v *volSweep) done() bool {
	return v.kill == nil && v.started && !slices.ContainsFunc(v.ws, func(w *clientWriter) bool { return !w.swept })
}

// check reports a disk whose sweep did not end, or a chunk of the volume that holds data in its
// newest version on any disk.
func (v *volSweep) check(c *rcluster) error {
	if !v.done() {
		var st []string
		for _, w := range v.ws {
			st = append(st, fmt.Sprintf("node %d swept %v, %d punches unanswered, pass at PG %d found %v, acknowledges the listing %v", w.disk, w.swept, w.sw.sent, w.sw.pg, w.sw.found, c.reps[w.disk].Store().Acknowledges(testPool, 1)))
		}
		return fmt.Errorf("%s: the sweep did not end: %s", invVolumeSwept, strings.Join(st, "; "))
	}
	pgs := uint32(len(c.table.pool(testPool).PGs))
	for k, rep := range c.reps {
		for pg := range pgs {
			for _, ch := range volumeChunks(rep.Store().Index(), 1, pg, pgs) {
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

// volumeChunks is every chunk of volume v in PG pg of the test pool's pgs whose live map holds a
// block in x.
func volumeChunks(x *Index, v core.VolumeID, pg, pgs uint32) []core.ChunkID {
	budget := math.MaxInt
	got, _ := x.VolumeChunks(nil, testPool, v, pg, pgs, nil, &budget)
	return got
}

func runSweepRun(t *testing.T, seed uint64, plant sweepPlants) error {
	return runDeleteRun(t, seed, plant, plants{})
}

// runDeleteRun is the volume sweep run with plant in each sweeper and stores in each store.
func runDeleteRun(t *testing.T, seed uint64, plant sweepPlants, stores plants) error {
	return runReadRun(t, seed, true, true, &readPlant{set: func(r *readRun) {
		r.sweep = &volSweep{plant: plant, punched: map[core.RequestID]core.ChunkID{}}
		r.d.storePlants = stores
	}})
}

// Model voldel's NoChunkOfDeletedVolume on the client run: once the session table lists the volume,
// while writer 2 still writes, every disk sweeps it while primaries change, nodes are cut off,
// paused and rebooted, and one sweeper restarts mid-sweep; once each disk reported, no chunk of
// the volume holds data in its newest version on any disk.
func TestNoChunkOfADeletedVolumeOutlivesItsSweep(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runSweepRun(t, seed, sweepPlants{}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Seed 94 of TestNoChunkOfADeletedVolumeOutlivesItsSweep: disk 2's reboot left writer 2's
// acknowledged 7.15 of a chunk among the versions its replay gated, and disk 2 was paused before it
// persisted a decision, so marked down; the next primary, whose other members logged the dropped
// 7.16 and list the chunk, calls it unfound. Disk 2 is its source: its peering report counts the
// gated versions whole.
func TestSweepRunSeed94GatedCopyIsASource(t *testing.T) {
	t.Parallel()
	if err := runSweepRun(t, 94, sweepPlants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 281 of TestNoChunkOfADeletedVolumeOutlivesItsSweep: writer 2's read, its answer held up on
// the way back, is sent again to the PG's next primary, which answers it at a later version before
// the first answer arrives. A read sent again is read again: only a write's answers must agree.
func TestSweepRunSeed281ReadSentAgainIsReadAgain(t *testing.T) {
	t.Parallel()
	if err := runSweepRun(t, 281, sweepPlants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 3571 of TestNoChunkOfADeletedVolumeOutlivesItsSweep: a writer's read reaches its primary,
// which takes it under its lease at 1.89 and stands still, restored with frozen clocks, for 6 s.
// The writer sends the read again meanwhile, and the next interval acknowledges a write at 2.1; the
// primary answers 1.89 once it resumes. The answer may be to any send, so the read is one
// operation from its first.
func TestSweepRunSeed3571ReadAnsweredAfterAPauseIsReadAtItsFirstSend(t *testing.T) {
	t.Parallel()
	if err := runSweepRun(t, 3571, sweepPlants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 13246 of TestNoChunkOfADeletedVolumeOutlivesItsSweep: disk 2, marked down five times within
// FlapWindow, is held down by flap damping until a FlapWindow of normal heartbeats has passed, its
// replayed versions of volume 1 gated meanwhile, so its store acknowledges the listing and its
// sweep reports only after it rejoins; the run waits for it.
func TestSweepRunSeed13246DampedDiskSweepsOnItsReturn(t *testing.T) {
	t.Parallel()
	if err := runSweepRun(t, 13246, sweepPlants{}); err != nil {
		t.Fatal(err)
	}
}

// Model voldel's neg-done-on-send:a disk reported swept at the end of a pass that sent its
// punches, its sweeper stopped there, loses a punch its primary never ordered.
func TestPlantedSweepBugLeavesAChunk(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(4, 99); !seeds.Catch(t, &budget, 77, n, func(seed uint64) (bool, error) {
		return breaks(runSweepRun(t, seed, sweepPlants{sweptOnSend: true}), invVolumeSwept)
	}) {
		t.Fatalf("the planted sweep broke no %q in %d seeds from 77", invVolumeSwept, n)
	}
}

// Model voldel's neg-write-after-deleting and neg-ack-before-answered on the sweep run: a store that
// orders the listed volume's writes lands writer 2's chunks after the sweep passed them (seed 0),
// and one that acknowledges the listing at once lets a sweep start while a write ordered before the
// listing is still unanswered, which lands behind it (seed 336).
func TestPlantedListingBugsLeaveAChunk(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		plants
	}{
		{"writes of a listed volume ordered", 0, seeds.For(99, 99), plants{writeAfterDeleting: true}},
		{"listing acknowledged at once", 336, seeds.For(1, 100), plants{ackBeforeAnswered: true}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			return breaks(runDeleteRun(t, seed, sweepPlants{}, p.plants), invVolumeSwept)
		}) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, invVolumeSwept)
		}
	}
}

// Model voldel's neg-up-disks-only on the Sweeper: a disk the table marks down in a PG still holds
// that PG's chunks. At min_live 1, W lands on disk 1 alone, then disk 1 is cut off and the others
// come back to a PG that waits for it. Every disk sweeps volume 1, disk 1 under the table that
// marks it down; once all three reported swept, disk 1's return must not bring W back, as it does
// when the sweep skips the PGs that mark the disk down.
func TestADiskMarkedDownIsNotSweptPastItsChunks(t *testing.T) {
	t.Parallel()
	if markedDownSweepKeeps(t, sweepPlants{}) {
		t.Fatal("every disk reported its sweep of volume 1, disk 1 marked down, and W reads back from it once it returns")
	}
	if !markedDownSweepKeeps(t, sweepPlants{upMembersOnly: true}) {
		t.Fatal("the planted sweep of up members only left no W on disk 1's return")
	}
}

// A disk marked down in the PG where it alone holds W's chunk finds it again on every pass until it
// is marked up and recovered, while the up members answer its punch at once: it punches the chunk
// once per placement table, not once per pass.
func TestADiskMarkedDownPunchesOncePerTable(t *testing.T) {
	t.Parallel()
	r, ch, d1 := markedDownWithW(t)
	c := r.c
	k := c.node(d1)
	sw := NewSweeper(testPool, 1, 0)
	cl := NewClient(ClientConfig{Session: SweeperSession(uint32(k)), Incarnation: 1})
	for range 50 {
		before := sw.token
		c.call(k, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			var out ClientOutput
			if swept, err := sw.Next(ctx, rep, cl, &out); swept || err != nil {
				t.Fatalf("disk %d holding %v reported swept %v, %v", d1, ch, swept, err)
			}
		})
		for range sw.token - before {
			sw.Answered()
		}
	}
	if sw.token != 1 {
		t.Fatalf("disk %d, marked down under one table, punched %v %d times over 50 calls", d1, ch, sw.token)
	}
	tbl := c.table
	next := func() {
		c.call(k, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			var out ClientOutput
			_, _ = sw.Next(ctx, rep, cl, &out)
		})
	}
	publish := func() {
		tbl.Epoch++
		c.call(k, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, tbl, out) })
	}
	publish()
	next()
	if sw.token != 2 {
		t.Fatalf("disk %d punched %v %d times once a newer table came, not twice", d1, ch, sw.token)
	}
	publish()
	sw.Answered()
	next()
	next()
	if sw.token != 3 {
		t.Fatalf("disk %d punched %v %d times, not again under the table that came while its punch was out", d1, ch, sw.token)
	}
}

// markedDownWithW runs the story up to disk 1 marked down holding W's chunk of volume 1 alone, the
// others back, and returns the run, the chunk and disk 1.
func markedDownWithW(t *testing.T) (*soleRun, core.ChunkID, uint32) {
	r := newSoleRun(t, 3, 1, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	ms := r.members()
	d1, d2, d3 := ms[0].Disk, ms[1].Disk, ms[2].Disk
	r.lose(d2)
	r.publish()
	c.untilActive()
	c.settle()
	r.lose(d3)
	r.publish()
	w := bytes.Repeat([]byte{0x22}, core.BlockSize)
	if rp, ok := r.answered(c.write(pg0, ch, 0, w), 100_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("W on disk %d alone answered %+v, %v", d1, rp, ok)
	}
	r.lose(d1)
	r.back(d2)
	r.back(d3)
	r.tick(2_000_000)
	if !slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == d1 && m.Mark == MarkDown }) {
		t.Fatalf("disk %d is not a member marked down: %v", d1, r.members())
	}
	tbl := c.table
	c.call(c.node(d1), func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, tbl, out) })
	if got := volumeChunks(c.reps[c.node(d1)].Store().Index(), 1, 0, 1); !slices.Contains(got, ch) {
		t.Fatalf("disk %d holds %v of volume 1, not W's chunk %v", d1, got, ch)
	}
	return r, ch, d1
}

// markedDownSweepKeeps runs TestADiskMarkedDownIsNotSweptPastItsChunks' story and reports whether
// every disk reported swept and W reads back once disk 1 returns.
func markedDownSweepKeeps(t *testing.T, plant sweepPlants) bool {
	r, ch, d1 := markedDownWithW(t)
	c := r.c
	w := bytes.Repeat([]byte{0x22}, core.BlockSize)
	for k := range c.reps {
		cl := NewClient(ClientConfig{Session: SweeperSession(uint32(k)), Incarnation: 1})
		sw := NewSweeper(testPool, 1, 0)
		sw.plant = plant
		var swept bool
		var err error
		c.call(k, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			var out ClientOutput
			swept, err = sw.Next(ctx, rep, cl, &out)
		})
		if err != nil {
			t.Fatal(err)
		}
		if !swept {
			return false
		}
	}
	r.back(d1)
	r.tick(5_000_000)
	rp, got := r.read(ch)
	return rp.Status == StatusOK && bytes.Equal(got, w)
}

// A pass over more chunk keys than a call reads spreads over calls, each but the last asking to be
// called again at once, and punches each chunk of the volume once and no other volume's. A chunk
// of the volume that lands behind where the pass reads, as only a recovery copy can once the store
// acknowledges the round, is left to the next pass: this one punched, so it does not report.
func TestASweepPassReadsALargeIndexOverCalls(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(2, 2))
	write := func(ch core.ChunkID) {
		c.writeWhole(core.PGID{Pool: testPool, Index: core.PGIndexOf(ch.Hash(), 2)}, ch, 0, 1, 0x11)
	}
	var want []core.ChunkID
	for i := range uint32(24) {
		ch := core.ChunkID{Volume: 2, Inode: 7, Index: i}
		if i%4 == 0 {
			ch.Volume = 1
			want = append(want, ch)
		}
		write(ch)
	}
	sw := NewSweeper(testPool, 1, 0)
	sw.scan = 5
	cl := NewClient(ClientConfig{Session: SweeperSession(1), Incarnation: 1})
	for d := range uint32(3) {
		cl.SetAddr(d+1, core.NodeID{Node: d + 1})
	}
	var got []core.ChunkID
	next := func() (swept bool) {
		c.call(0, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			var out ClientOutput
			var err error
			cl.SetTable(ctx, c.table, &out)
			if swept, err = sw.Next(ctx, rep, cl, &out); err != nil {
				t.Fatal(err)
			}
			for _, a := range out.Actions {
				var u Update
				if k, err := Peek(a.Msg.Inline()); err == nil && k == KindPunch && DecodeUpdate(a.Msg.Inline(), 0, &u) == nil {
					got = append(got, u.Chunk)
				}
			}
		})
		return swept
	}
	if next() || !sw.More() || len(sw.at) == 0 {
		t.Fatalf("the first call of a pass over 24 chunk keys, 5 a call, stopped at %x, asking again at once %v", sw.at, sw.More())
	}
	late := core.ChunkID{Volume: 1, Inode: 8}
	for bytes.Compare(appendChunkPrefix(nil, testPool, late), sw.at) >= 0 {
		late.Index++
	}
	write(late)
	calls := 1
	for ; sw.More(); calls++ {
		if next() {
			t.Fatal("a pass that punched reported the disk swept")
		}
	}
	slices.SortFunc(got, compareChunk)
	slices.SortFunc(want, compareChunk)
	if calls < 5 || !slices.Equal(got, want) {
		t.Fatalf("a pass over 24 chunk keys, 5 a call, took %d calls and punched %v, not %v", calls, got, want)
	}
	for range got {
		sw.Answered()
	}
	got = got[:0]
	for next(); sw.More() || len(got) == 0; next() {
	}
	if !slices.Contains(got, late) {
		t.Fatalf("the pass after the one %v landed behind punched %v", late, got)
	}
}
