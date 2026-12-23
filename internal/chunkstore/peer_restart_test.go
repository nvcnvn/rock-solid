package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rep3, min_live 2: X and Y are acknowledged on every member, then Y's record on the primary rots. Z reaches the two other
// members alone, as the primary's own write of it fails and the primary crashes: it holds X whole and Y in doubt. The
// members answer its peering with Z whole; then those in crash restart, their replay gating Z again, before the decision,
// which keeps Z on answers from before the restarts. Whichever members restarted and whichever one disk is lost after, X
// and Y read back, every member serves one answer for Z, and it never changes.
func TestADecisionOnAnswersFromBeforeARestartKeepsAcknowledgedWrites(t *testing.T) {
	t.Parallel()
	for _, crash := range [][]int{{1}, {2}, {1, 2}} {
		for seed := uint64(1); seed <= 2; seed++ {
			for lose := -1; lose < 3; lose++ {
				t.Run(fmt.Sprintf("%v-%d-%d", crash, seed, lose), func(t *testing.T) { decidedThenRestarted(t, seed, crash, lose) })
			}
		}
	}
}

func decidedThenRestarted(t *testing.T, seed uint64, crash []int, lose int) {
	r := seededSoleRun(t, seed, 3, 3)
	c := r.c
	watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	block := func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	c.until(c.write(pg0, ch, 0, block(0x11)))
	c.settle()
	c.until(c.write(pg0, ch, core.BlockSize, block(0x22)))
	c.settle()
	ms := r.members()
	n := []int{c.node(ms[0].Disk), c.node(ms[1].Disk), c.node(ms[2].Disk)}
	y := c.newest(n[0], ch)
	c.rotAt(n[0], ch, 1, sim.DamageRead)
	c.s.Node(uint32(n[0])).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	zid := c.write(pg0, ch, 2*core.BlockSize, block(0x33))
	for c.listed(n[1], ch).Whole == y || c.listed(n[2], ch).Whole == y {
		if !c.step() {
			t.Fatal("the members never held Z")
		}
	}
	z := c.listed(n[1], ch).Whole
	c.s.Crash(uint32(n[0]), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(n[0]))
	answered := func(i int) bool {
		l := c.reps[n[0]].lead(pg0)
		return l >= 0 && c.reps[n[0]].leads[l].peer != nil &&
			slices.ContainsFunc(c.reps[n[0]].leads[l].peer.replies, func(p peerReply) bool { return p.disk == ms[i].Disk })
	}
	end := c.s.Time() + 30_000_000
	for pub := c.s.Time(); !answered(1) || !answered(2); {
		if c.s.Time() >= pub {
			r.publish()
			pub = c.s.Time() + 1_000_000
		}
		if !c.step() || c.s.Time() > end {
			t.Fatal("the members never both answered peering")
		}
	}
	l := c.reps[n[0]].lead(pg0)
	if c.reps[n[0]].leads[l].peer.decided {
		t.Fatal("the primary decided before a member could restart")
	}
	iv := c.reps[n[0]].leads[l].interval
	for _, i := range crash {
		c.s.Crash(uint32(n[i]), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n[i]))
	}
	var kept uint64
	for kept == 0 && c.s.Time() < end {
		if !c.step() {
			c.runFor(1000)
		}
		if i := c.reps[n[0]].lead(pg0); i >= 0 && c.reps[n[0]].leads[i].interval == iv && c.reps[n[0]].leads[i].peer != nil && c.reps[n[0]].leads[i].peer.decided {
			for _, k := range c.reps[n[0]].leads[i].peer.kept {
				if k.chunk == ch {
					kept = k.kept
				}
			}
		}
	}
	if kept != z {
		t.Fatalf("interval %d kept %#x, want Z %#x (Y %#x)", iv, kept, z, y)
	}
	zr, zok := c.cl.replies[zid]
	r.tick(30_000_000)
	read := func(when string) byte {
		rp, data := r.readLen(ch, 3*core.BlockSize)
		if rp.Status != StatusOK || len(data) != 3*core.BlockSize || data[0] != 0x11 || data[core.BlockSize] != 0x22 {
			t.Fatalf("%s: read %+v, %d bytes: an acknowledged write is lost", when, rp, len(data))
		}
		return data[2*core.BlockSize]
	}
	was := read("after the decision")
	if lose >= 0 {
		r.lose(ms[lose].Disk)
		r.tick(30_000_000)
		if now := read("after a disk loss"); now != was {
			t.Fatalf("Z read %#x, then %#x", was, now)
		}
		r.back(ms[lose].Disk)
		r.tick(30_000_000)
		if now := read("after its return"); now != was {
			t.Fatalf("Z read %#x, then %#x", was, now)
		}
	}
	if c.found != nil {
		t.Fatal(c.found)
	}
	t.Logf("kept Z %#x, block reads %#x, Z answered %v %+v", z, was, zok, zr)
}

// rep3, min_live 2: X is acknowledged on every member. The second member logs Y and acknowledges it, then crashes and
// restarts, and the primary answers the client while its replay runs (#283). Once its store serves, holding Y whole and
// listing nothing, it is a source of the acknowledged Y as property 19 counts one: were the other two members to list the
// chunk with it down, it alone would serve Y.
func TestAMemberReplayingAsItsWriteIsAcknowledgedIsItsSource(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	x := watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	bn := c.node(ms[1].Disk)
	y := c.newest(bn, ch) + 1
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	for !x.held[heldAt{PoolChunk{testPool, ch}, y, bn}] {
		if !c.step() {
			t.Fatal("the second member never acknowledged Y")
		}
	}
	c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(bn))
	c.until(id)
	if c.reply(id).Version != y || c.reps[bn].Store().Serving() {
		t.Fatalf("answer %+v, second member serving %v: the shape needs Y acknowledged while its replay runs", c.reply(id), c.reps[bn].Store().Serving())
	}
	c.settle()
	if l := c.listed(bn, ch); max(l.Whole, gatedWhole(c.reps[bn].Store(), PoolChunk{testPool, ch})) != y || l.ListedIn != 0 {
		t.Fatalf("second member %+v: the shape needs it holding Y whole, in its index or gated by its replay, listing nothing", l)
	}
	if !x.canSource(ms[1], pg0, ch, x.acked[PoolChunk{testPool, ch}]) {
		t.Fatalf("the second member, holding acknowledged Y %#x whole and listing nothing, is no source of it", y)
	}
}

// rep3, min_live 2, recovery held back: X is acknowledged on every member, then Y on two with the third cut off. A
// version the third acknowledged while its store did not serve is credited as it serves only as property 19's answer
// test credits one: not Y, which its store serving lacks, listing nothing, nor X once the decision lists the chunk there,
// as it serves or by its persisting that decision.
func TestAServingMemberIsCreditedOnlyForAVersionItHoldsWholeListingNothing(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	x := watchEpochs(c, &r.a.rec)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	tn, k := c.node(ms[2].Disk), diskChunk{ms[2].Disk, PoolChunk{testPool, ch}}
	xv := c.newest(tn, ch)
	r.lose(ms[2].Disk)
	r.publish()
	c.untilActive()
	c.settle()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.until(id)
	y := c.reply(id).Version
	if l := c.listed(tn, ch); l.Whole != xv || l.ListedIn != 0 || y <= xv || !c.reps[tn].Store().Serving() {
		t.Fatalf("third member %+v, Y %#x: the shape needs it serving X whole, listing nothing", l, y)
	}
	x.unread[k] = y
	x.served(tn)
	if x.clean[k] >= y {
		t.Fatalf("the third member, holding X %#x whole, is credited with Y %#x", xv, y)
	}
	r.back(ms[2].Disk)
	r.publish()
	c.untilActive()
	c.settle()
	if l := c.listed(tn, ch); l.Whole != xv || l.ListedIn == 0 {
		t.Fatalf("third member %+v: the shape needs it listing the chunk, holding X whole", l)
	}
	_, e := c.table.entry(pg0)
	if v := x.persisted[persistedAt{k, e.Interval}]; v != 0 {
		t.Fatalf("the third member persisted a decision listing the chunk, credited with %#x", v)
	}
	delete(x.clean, k)
	x.unread[k] = xv
	x.served(tn)
	if x.clean[k] != 0 {
		t.Fatalf("the third member, listing the chunk, is credited with X %#x", xv)
	}
}

// rep3, min_live 2: X is acknowledged on every member, then the second member restarts, its replay gating X. Its store
// then loses X, as a decision settling it away would; it is no source of X once its node goes down again, while its
// store does not serve.
func TestAMemberWhoseStoreDroppedItsCreditedVersionIsNoSourceWhileDown(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	x := watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	bn := c.node(ms[1].Disk)
	xv := x.acked[PoolChunk{testPool, ch}]
	c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(bn))
	c.settle()
	st := c.reps[bn].Store()
	if l := c.listed(bn, ch); !st.Serving() || l.Whole != 0 || gatedWhole(st, PoolChunk{testPool, ch}) != xv || x.clean[diskChunk{ms[1].Disk, PoolChunk{testPool, ch}}] < xv {
		t.Fatalf("second member %+v gated %#x: the shape needs it serving X %#x gated, credited clean", l, gatedWhole(st, PoolChunk{testPool, ch}), xv)
	}
	cs := &st.chunks[st.chunkOf[PoolChunk{testPool, ch}]]
	for _, oi := range cs.pending {
		o := &st.ops[oi]
		o.dropped = true
		cs.version, cs.epoch = min(cs.version, o.prevVer), min(cs.epoch, o.prevEpoch)
	}
	r.tick(1_000_000)
	c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(bn))
	if c.reps[bn].Store().Serving() {
		t.Fatal("the shape needs the second member replaying")
	}
	if x.canSource(ms[1], pg0, ch, xv) {
		t.Fatalf("the second member, whose store lost X %#x, is X's source while it replays", xv)
	}
}

// Disk 1, which left the PG, maps X under Y, which it holds gated, and disk 2, the one member, lists the chunk. A kept X
// counts disk 1 as its source until the epoch model does (#406). Another version it does not map has none, nor has X once disk
// 1 answered without it, and an unfound chunk whose acknowledged version is the gated Y stays an error.
func TestAFormerThatMapsTheKeptVersionUnderAGatedOneIsItsSource(t *testing.T) {
	c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2})
	w := c.newest(0, c.ch)
	x := watchEpochs(c.rcluster, &DiskRecord{})
	c.acked(c.ch, 8)
	pc := PoolChunk{testPool, c.ch}
	xv := x.acked[pc]
	c.s.Partition(0, 1, true)
	c.write(pg0, c.ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
	c.runFor(5_000)
	st := c.reps[0].Store()
	yv := gatedWhole(st, pc)
	if l := c.listed(0, c.ch); l.Whole != xv || l.Version != xv || l.ListedIn != 0 || yv <= xv || w >= xv {
		t.Fatalf("disk 1 has %+v with %#x gated, want X %#x mapped under Y, above %#x", l, yv, xv, w)
	}
	r := c.reps[1]
	r.st.Index().putChunk(testPool, c.ch, Chunk{Version: xv, Whole: xv, Listed: xv, ListedIn: 1})
	r.table = cloneTable(r.table)
	_, e := r.table.entry(pg0)
	e.Members = []Member{{Disk: 2}}
	for _, tc := range []struct {
		name        string
		kept, acked uint64
		unfound     bool
		lacks       uint32
		ok          bool
	}{
		{"X kept", xv, xv, false, 0, true},
		{"X kept, disk 1 answered without it", xv, xv, false, 1, false},
		{"another version kept", w, w, false, 0, false},
		{"X kept and unfound, Y acknowledged", xv, yv, true, 0, false},
	} {
		x.acked[pc] = tc.acked
		l := lead{pg: pg0, interval: e.Interval, active: true, formers: []uint32{1}}
		l.kept = []keptChunk{{chunk: c.ch, kept: tc.kept, unfound: tc.unfound, lacking: true}}
		l.todo = []recoverChunk{{chunk: c.ch, kept: tc.kept, formerLacks: tc.lacks}}
		r.leads = []lead{l}
		if err := x.sources(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// By their replies to a decision keeping v, a member that lists nothing and holds v whole, or as the image under later
// versions it never mapped, could serve v; one that mapped a later version or lists the chunk could not.
func TestADecisionThatListsAMemberThatCouldServeIsNoted(t *testing.T) {
	ch, v, y := chunkIn(pg0, 1, 0), MakeVersion(1, 1), MakeVersion(1, 2)
	kept := []ChunkVersion{{ch, v}}
	for _, tc := range []struct {
		c      ChunkPeer
		images []ChunkVersion
		want   bool
	}{
		{ChunkPeer{Chunk: ch, Whole: v, Logged: y}, nil, true},
		{ChunkPeer{Chunk: ch, Whole: y, Logged: y}, kept, true},
		{ChunkPeer{Chunk: ch, Whole: y, Logged: y}, nil, false},
		{ChunkPeer{Chunk: ch, Whole: v, Logged: v, Listed: true}, kept, false},
	} {
		x := &epochChecks{listedSource: map[keptAt]bool{}}
		x.listed(&lead{pg: pg0, peer: &peering{decided: true, replies: []peerReply{{disk: 2, chunks: []ChunkPeer{tc.c}, images: tc.images, list: kept}}}})
		if got := x.listedSource[keptAt{PoolChunk{testPool, ch}, v}]; got != tc.want {
			t.Errorf("%+v with images %v: noted %v", tc.c, tc.images, got)
		}
	}
}

// stepUntil steps r's cluster until done, handing out a table each millisecond.
func (r *soleRun) stepUntil(what string, done func() bool) {
	c := r.c
	c.t.Helper()
	next := c.s.Time()
	for end := next + 100_000_000; !done(); {
		if c.s.Time() >= next {
			r.publish()
			next = c.s.Time() + 1_000
		}
		if c.s.Time() > end {
			c.t.Fatalf("never: %s", what)
		}
		if !c.step() {
			c.runFor(1_000)
		}
	}
}

// decides reports whether node n's serving store has persisted the decision of PG 0's interval past was.
func (r *soleRun) decides(n int, was uint32) bool {
	_, e := r.c.table.entry(pg0)
	st := r.c.reps[n].Store()
	return e.Interval > was && st.Serving() && st.Index().Decided(testPool, 0, 1) == e.Interval
}

// rep3, min_live 2, the third member down: the second logs W and crashes before it acknowledges it. Back up, it answers
// the next interval's peering, persists its decision, and its store stops, by a write in doubt or a crash, before the
// primary hears so, activates and answers W (#382). W is on two disks: with the primary's lost for good, W reads back
// from the second's alone, whatever became of the write in doubt, and so it does after a crash right on the peering answer.
func TestAWriteAnsweredOnADecisionOfAStoppedStoreIsOnItsDisk(t *testing.T) {
	t.Parallel()
	const crash, onAnswer = -1, -2
	for _, stop := range []struct {
		name    string
		sectors int
	}{{"a crash", crash}, {"a crash on the peering answer", onAnswer}, {"a write in doubt that landed", 8}, {"a write in doubt that did not", 0}, {"a write in doubt that tore", 3}} {
		t.Run(stop.name, func(t *testing.T) {
			r := seededSoleRun(t, 1, 3, 3)
			c := r.c
			x := watchEpochs(c, &r.a.rec)
			ch := chunkIn(pg0, 1, 0)
			pc := PoolChunk{testPool, ch}
			c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
			c.settle()
			ms := r.members()
			bn := c.node(ms[1].Disk)
			r.lose(ms[2].Disk)
			r.publish()
			c.untilActive()
			c.settle()
			_, e := c.table.entry(pg0)
			was, xv := e.Interval, c.newest(bn, ch)
			id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
			for c.newest(bn, ch) == xv {
				if !c.step() {
					t.Fatal("the second member never took W")
				}
			}
			w := c.newest(bn, ch)
			disk := c.s.Node(uint32(bn)).Disk(0)
			restart := func(landed bool) {
				c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return landed })
				c.s.Restart(uint32(bn))
			}
			for disk.Unflushed() == 0 {
				if !c.step() {
					t.Fatal("the second member never wrote W")
				}
			}
			restart(true)
			if stop.sectors == onAnswer {
				r.stepUntil("the second member's peering answer", func() bool {
					i := c.reps[c.node(ms[0].Disk)].lead(pg0)
					if i < 0 {
						return false
					}
					l := &c.reps[c.node(ms[0].Disk)].leads[i]
					return l.interval > was && l.peer != nil && slices.ContainsFunc(l.peer.replies, func(p peerReply) bool { return p.disk == ms[1].Disk })
				})
				if r.decides(bn, was) {
					t.Fatal("the shape needs the crash before the decision is persisted")
				}
				restart(false)
				r.stepUntil("W's answer", func() bool { _, ok := c.cl.replies[id]; return ok })
			} else {
				if x.held[heldAt{pc, w, bn}] {
					t.Fatal("the shape needs the second member down before it acknowledges W")
				}
				if stop.sectors >= 0 {
					c.s.Queue(uint32(bn), uint32(c.node(ms[0].Disk)), 5_000)
				}
				r.stepUntil("the next decision persisted", func() bool { return r.decides(bn, was) })
				if stop.sectors == crash {
					restart(false)
				} else {
					disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
					_, e := c.table.entry(pg0)
					c.call(bn, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) {
						rep.persist(ctx, persistReq{peer: rep.addr(ms[0].Disk), pg: pg0, interval: e.Interval}, 1, nil, nil)
						rep.drain(ctx, out)
					})
				}
				c.until(id)
				if c.reps[bn].Store().Serving() {
					t.Fatal("the shape needs W answered while the second member's store is stopped")
				}
			}
			if rp := c.reply(id); rp.Status != StatusOK || rp.Version != w {
				t.Fatalf("W %#x answered %+v", w, rp)
			}
			if stop.sectors >= 0 {
				if err := c.reps[bn].Store().Err(); !errors.Is(err, ErrInDoubt) || disk.Unflushed() == 0 {
					t.Fatalf("store stopped by %v, %d blocks undecided: the shape needs a write in doubt", err, disk.Unflushed())
				}
				disk.CrashSectors(func(_ int, _ core.LBA, s int) bool { return s < stop.sectors })
				restart(false)
			}
			r.lose(ms[0].Disk)
			r.back(ms[2].Disk)
			r.tick(5_000_000)
			if rp, got := r.read(ch); rp.Status != StatusOK || !bytes.Equal(got[:core.BlockSize], bytes.Repeat([]byte{0x22}, core.BlockSize)) {
				t.Fatalf("with the primary's disk lost, W reads %+v", rp)
			}
		})
	}
}

// format has node n crash and format its disk as it starts again, under a disk ID no table names.
func (r *soleRun) format(n int) {
	c := r.c
	c.logs[n], c.reformat[n] = 0xf0f0, true
	c.onFormat = func(int) uint32 { return 9 }
	c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(n))
}

// rep3, min_live 2, the third member down: the second logs W and crashes before it acknowledges it. Back up, it persists
// the next interval's decision holding W, and its node formats its disk with that answer on its way. The primary counts
// it and answers W, which was durable on two disks, as a plain write whose member is formatted after its acknowledgment.
// The check counts the formatted disk by what it persisted alone: not for an earlier version than W, not for another
// interval, nor once the table names it no up member.
func TestAWriteAnsweredOnADecisionOfADiskFormattedSinceWasOnIt(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	x := watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	pc := PoolChunk{testPool, ch}
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	pn, bn := c.node(ms[0].Disk), c.node(ms[1].Disk)
	r.lose(ms[2].Disk)
	r.publish()
	c.untilActive()
	c.settle()
	_, e := c.table.entry(pg0)
	was, xv := e.Interval, c.newest(bn, ch)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	for c.newest(bn, ch) == xv || c.s.Node(uint32(bn)).Disk(0).Unflushed() == 0 {
		if !c.step() {
			t.Fatal("the second member never wrote W")
		}
	}
	w := c.newest(bn, ch)
	c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return true })
	c.s.Restart(uint32(bn))
	c.s.Queue(uint32(bn), uint32(pn), 5_000)
	r.stepUntil("the next decision persisted", func() bool { return r.decides(bn, was) })
	r.format(bn)
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK || rp.Version != w || c.node(ms[1].Disk) >= 0 || x.held[heldAt{pc, w, bn}] {
		t.Fatalf("W %#x answered %+v, the second member's disk on node %d: the shape needs it formatted before the answer and W never acknowledged by it", w, rp, c.node(ms[1].Disk))
	}
	if c.found != nil {
		t.Fatal(c.found)
	}
	k := persistedAt{diskChunk{ms[1].Disk, pc}, 0}
	for at, v := range x.persisted {
		if at.at == k.at && v == w {
			k.interval = at.interval
		}
	}
	entry := func() *PGEntry { _, e := c.reps[pn].table.entry(pg0); return e }
	up := slices.IndexFunc(entry().Members, func(m Member) bool { return m.Disk == ms[1].Disk })
	for _, tc := range []struct {
		name     string
		set, end func()
	}{
		{"it persisted an earlier version", func() { x.persisted[k] = w - 1 }, func() { x.persisted[k] = w }},
		{"it persisted nothing of it", func() { delete(x.persisted, k) }, func() { x.persisted[k] = w }},
		{"it persisted another interval's decision", func() { delete(x.persisted, k); x.persisted[persistedAt{k.at, k.interval - 1}] = w },
			func() { delete(x.persisted, persistedAt{k.at, k.interval - 1}); x.persisted[k] = w }},
		{"it is marked down", func() { entry().Members[up].Mark = MarkDown }, func() { entry().Members[up].Mark = MarkUp }},
		{"the table names it no more", func() { entry().Members[up].Disk = 77 }, func() { entry().Members[up].Disk = ms[1].Disk }},
	} {
		tc.set()
		if x.copies(pn, pc, w); x.errs[invAckCopies] == nil {
			t.Errorf("%s: W, on the primary's disk alone, passes the check", tc.name)
		}
		tc.end()
		delete(x.errs, invAckCopies)
		if x.copies(pn, pc, w); x.errs[invAckCopies] != nil {
			t.Fatalf("%s, undone: %v", tc.name, x.errs[invAckCopies])
		}
	}
}

// Planted, a primary that answers OK however few copies a chunk has: W is on its disk alone, and the second member
// persists the decision listing the chunk and crashes, or has its disk formatted, before the primary hears so. That
// persisted decision is no copy of W: the check finds the lone one.
func TestADecisionPersistedListingTheChunkIsNoCopy(t *testing.T) {
	t.Parallel()
	for _, formatted := range []bool{false, true} {
		t.Run(fmt.Sprintf("formatted %v", formatted), func(t *testing.T) { listedIsNoCopy(t, formatted) })
	}
}

func listedIsNoCopy(t *testing.T, formatted bool) {
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	x := watchEpochs(c, &r.a.rec)
	c.planted = true
	plantAll(c, func(p *replicaPlants) { p.ackOnLoneCopy = true })
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	second := r.members()[1].Disk
	bn := c.node(second)
	id := r.loneWrite(ch)
	_, e := c.table.entry(pg0)
	r.stepUntil("the decision persisted", func() bool { return r.decides(bn, e.Interval-1) })
	if formatted {
		r.format(bn)
	} else {
		c.s.Crash(uint32(bn), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(bn))
	}
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK || !formatted && c.reps[bn].Store().Serving() || formatted != (c.node(second) < 0) {
		t.Fatalf("W answered %+v, second member serving %v", rp, c.reps[bn].Store().Serving())
	}
	if x.errs[invAckCopies] == nil {
		t.Fatal("W, acknowledged on the primary's disk alone, passes the check")
	}
}
