package meta

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// mib is n MiB in blocks.
func mib(n uint64) uint64 { return n << 20 / core.BlockSize }

// gb is n × 10⁹ bytes in blocks.
func gb(n float64) uint64 { return uint64(n * 1e9 / core.BlockSize) }

// grantRun is a ctlRun with pool 1 committed and sessions started, each a daemon on node i % 5.
type grantRun struct {
	*ctlRun
	in              ControlInputs
	blocks, reserve uint64
	live            []uint64
	sess            []*sessClient
	// flushed is each session's last cumulative flush count, which rounds sends again, and from
	// the issuer of its last answer.
	flushed []uint64
	from    []Issuer
}

// recovered reports every PG recovered until the table is Recovered(): a report of an interval
// whose members are down records nothing, and the step after it may mark them up in a new one.
func (r *grantRun) recovered() {
	r.t.Helper()
	for range 3 {
		if r.ctl.Table().Pools[0].Recovered() {
			return
		}
		r.recover()
	}
	r.t.Fatalf("pool 1 not recovered: %+v", r.ctl.Table().Pools[0].PGs)
}

// opened sends each disk's node's report of it opened, with its size and log reserve.
func (r *grantRun) opened() {
	for i := range r.live {
		n := uint32(i)
		r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Blocks: r.blocks, Reserve: r.reserve, Class: r.classOf(n)}}})
	}
}

func (r *grantRun) inputs() *ControlInputs {
	r.in.Now, r.in.Raw, r.in.Leased = r.now, r.raw, true
	return &r.in
}

// fills sends each disk's fill and steps the leader until it proposes nothing.
func (r *grantRun) fills() {
	for n := range uint32(5) {
		if nr, ok := r.reports[n]; ok {
			r.heartbeat(&nr)
		}
	}
	for i, l := range r.live {
		r.event(uint32(i), chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: logOf(uint32(i)), Fill: l}}}))
	}
	for r.settle(r.inputs()) {
	}
}

// beat is session i's heartbeat naming pb's pool, pool 1 if none, answered at once; it returns the grant.
func (r *grantRun) beat(i int, pb PoolBeat) uint64 {
	r.t.Helper()
	g, ok := r.send(i, pb)
	if !ok {
		r.t.Fatal("no answer under the leader lease")
	}
	return g
}

// send is session i's heartbeat naming pb's pool, pool 1 if none; it returns the grant and whether the leader answered.
func (r *grantRun) send(i int, pb PoolBeat) (uint64, bool) {
	c := r.sess[i]
	c.req++
	pb.Pool = cmp.Or(pb.Pool, 1)
	r.flushed[i] = pb.Flushed
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Request: c.req, Sent: r.raw, Answered: c.answered, Arrived: c.arrived, Issuer: r.from[i], Pools: []PoolBeat{pb}}, &a) {
		return 0, false
	}
	c.answered, c.arrived, r.from[i] = a.Request, r.raw, a.Issuer
	return a.Grants[0].Grant, true
}

// rounds steps the leader and sends every session's heartbeat, asking asks[i] with buffered[i],
// echoing its last grant, n times, and returns the last grants.
func (r *grantRun) rounds(n int, asks, buffered []uint64) []uint64 {
	gs := make([]uint64, len(r.sess))
	for range n {
		for r.settle(r.inputs()) {
		}
		for i := range r.sess {
			gs[i] = r.beat(i, PoolBeat{Ask: asks[i], Buffered: buffered[i], Held: gs[i], Flushed: r.flushed[i]})
		}
	}
	return gs
}

func equal(t *testing.T, what string, got, want []uint64) {
	t.Helper()
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v MiB, want %v MiB", what, inMiB(got), inMiB(want))
		}
	}
}

func inMiB(bs []uint64) []float64 {
	out := make([]float64, len(bs))
	for i, b := range bs {
		out[i] = float64(b*core.BlockSize) / (1 << 20)
	}
	return out
}

func sum(bs []uint64) uint64 {
	var s uint64
	for _, b := range bs {
		s += b
	}
	return s
}

// roomy is a disk of 1 TB at 50% under a 90% write_limit, with an 8-segment reserve of 64 MiB.
func roomy(t *testing.T, n int) *grantRun {
	return newGrantRun(t, gb(1000), 8*mib(64), 90, n, gb(500))
}

// availableOf is a disk under a 90% write_limit whose available figure is a: 40 GB, room a.
func availableOf(t *testing.T, a uint64, n int) *grantRun {
	b := gb(40)
	return newGrantRun(t, b, 8*mib(16), 90, n, b*90/100-a)
}

// G1, G2, G2b: with room everywhere each node gets its ask, at most writeback_buffer, and an idle
// node's grant comes back to the pool once a heartbeat echoes it.
func TestGrantsMeetEveryAskWithRoom(t *testing.T) {
	r := roomy(t, 4)
	all := []uint64{mib(256), mib(256), mib(256), mib(256)}
	gs := r.rounds(1, all, make([]uint64, 4))
	equal(t, "G1", gs, all)
	if g := r.Granted(); g != mib(1024) {
		t.Fatalf("G1: Σ %v MiB, want 1024", inMiB([]uint64{g}))
	}
	if g := r.beat(0, PoolBeat{Ask: mib(300) + mib(1024), Buffered: mib(300), Held: gs[0]}); g != mib(256) {
		t.Fatalf("G2: granted %v MiB", inMiB([]uint64{g}))
	}
	r.beat(1, PoolBeat{Held: gs[1]})
	r.beat(1, PoolBeat{})
	if g := r.Granted(); g != mib(768) {
		t.Fatalf("G2b: Σ %v MiB after an idle node's echo, want 768", inMiB([]uint64{g}))
	}
}

func (r *grantRun) Granted() uint64 { return r.ctl.Granted(1) }

// G3 to G3d: a cap of half of available is divided by water-filling with buffered floors, and a
// reply never carries more than the room under the cap: floors above it are counted, not granted.
func TestGrantsAreWaterFilledUnderHalfOfAvailable(t *testing.T) {
	r := availableOf(t, mib(1024), 4)
	equal(t, "G3", r.rounds(4, []uint64{mib(256), mib(256), mib(256), mib(256)}, make([]uint64, 4)), []uint64{mib(128), mib(128), mib(128), mib(128)})
	asks := []uint64{mib(256), mib(256), mib(64), mib(16)}
	equal(t, "G3b", r.rounds(4, asks, make([]uint64, 4)), []uint64{mib(216), mib(216), mib(64), mib(16)})
	equal(t, "G3b buffered 200", r.rounds(4, asks, []uint64{mib(200), 0, 0, 0}), []uint64{mib(216), mib(216), mib(64), mib(16)})
	equal(t, "G3c", r.rounds(4, asks, []uint64{mib(250), 0, 0, 0}), []uint64{mib(250), mib(182), mib(64), mib(16)})

	asks = []uint64{mib(256), mib(256), mib(256), mib(256)}
	r = availableOf(t, mib(2048), 4)
	equal(t, "G3d before", r.rounds(2, asks, make([]uint64, 4)), asks)
	r.live[0] += mib(1024)
	r.tick(FillCover)
	r.fills()
	equal(t, "G3d", r.rounds(4, asks, []uint64{mib(200), mib(200), mib(200), 0}), []uint64{mib(112), mib(112), mib(112), 0})
	if g := r.Granted(); g != mib(600) {
		t.Fatalf("G3d: Σ %v MiB with 600 MiB buffered", inMiB([]uint64{g}))
	}
}

// G4, G5: the grants total at most g_d ÷ (1 + k), which binds before half of available at 80%
// under a 90% write_limit, with no disk write rate.
func TestTheGapCapsGrants(t *testing.T) {
	asks := make([]uint64, 10)
	for i := range asks {
		asks[i] = mib(256)
	}
	r := newGrantRun(t, gb(100), 8*mib(16), 90, 10, gb(80))
	gs := r.rounds(3, asks, make([]uint64, 10))
	equal(t, "G4", gs, asks)
	if lim, gap := r.ctl.limit(r.ctl.poolGrant(1)), gb(100)-gb(100)*90/100-8*mib(16); lim != gap/3 {
		t.Fatalf("G4: the pool's cap is %d blocks, want g_d ÷ 3 = %d", lim, gap/3)
	}
	r = newGrantRun(t, gb(32), 8*mib(4), 90, 10, gb(25.6))
	gs = r.rounds(4, asks, make([]uint64, 10))
	gap := gb(32) - gb(32)*90/100 - 8*mib(4)
	if s := sum(gs); s > gap/3 || s < gap/3-10 || gs[0] < mib(100) || gs[0] > mib(101) {
		t.Fatalf("G5: grants %v MiB, Σ %d blocks against g_d ÷ 3 = %d", inMiB(gs), s, gap/3)
	}
}

// The leader takes each pool's data on a disk from the disk's heartbeat, its own pool's as held and
// the others' out of its capacity, and never counts a pool's data above the disk's size.
func TestCapacityTakesEachPoolsDataFromTheHeartbeat(t *testing.T) {
	r := newGrantRun(t, gb(40), 8*mib(16), 90, 1, gb(20))
	for _, c := range []struct {
		name             string
		fill, own, other uint64
		held, capacity   uint64
	}{
		{"pool 1's data and pool 2's", gb(20), gb(12), gb(5), gb(12), gb(40)*90/100 - (gb(20) - gb(12))},
		{"a count above the disk's size", 2 * gb(40), 2 * gb(40), 0, gb(40), 0},
		{"pools counting past the fill", gb(10), gb(12), gb(5), gb(10), gb(40) * 90 / 100},
	} {
		pools := []chunkstore.PoolLive{{Pool: 1, Live: c.own}}
		if c.other != 0 {
			pools = append(pools, chunkstore.PoolLive{Pool: 2, Live: c.other})
		}
		r.event(0, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: logOf(0), Fill: c.fill, Pools: pools}}}))
		for r.settle(r.inputs()) {
		}
		f, _, ok := r.ctl.Capacity(1)
		if !ok {
			t.Fatalf("%s: pool not ready", c.name)
		}
		if f.Held != c.held || f.Disks[0].Capacity != c.capacity {
			t.Fatalf("%s: held %d and capacity %d blocks, want %d and %d", c.name, f.Held, f.Disks[0].Capacity, c.held, c.capacity)
		}
	}
}

// G6, G7, G13: no gap, available 0 or a disk past write_limit leave nothing to grant; a node's
// buffered bytes stay counted (G12c).
func TestNoRoomGrantsOnlyWhatIsBuffered(t *testing.T) {
	for _, c := range []struct {
		name string
		live uint64
	}{{"G7: available 0", gb(36)}, {"G13: a disk at 92%", gb(36.8)}} {
		r := newGrantRun(t, gb(40), 8*mib(16), 90, 1, gb(20))
		r.live[0] = c.live
		r.tick(FillCover)
		r.fills()
		if g := r.beat(0, PoolBeat{Ask: mib(256)}); g != 0 {
			t.Fatalf("%s: granted %v MiB", c.name, inMiB([]uint64{g}))
		}
		if _, cond, ok := r.ctl.Capacity(1); !ok || !cond.Full {
			t.Fatalf("%s: pool not Full", c.name)
		}
		if gap, want := r.ctl.poolGrant(1).gap, gb(40)-c.live-core.BlocksPerChunk-8*mib(16); gap != want {
			t.Fatalf("%s: g_d %d blocks, want %d", c.name, gap, want)
		}
	}
	r := availableOf(t, mib(1024), 2)
	r.rounds(2, []uint64{mib(256), mib(256)}, []uint64{mib(200), 0})
	r.beat(1, PoolBeat{Ask: mib(256), Flushed: gb(40)})
	if g := r.beat(1, PoolBeat{Ask: mib(256), Flushed: gb(40)}); g != 0 {
		t.Fatalf("G6: granted %v MiB with F past g_d", inMiB([]uint64{g}))
	}
	if g := r.beat(0, PoolBeat{Ask: mib(256), Buffered: mib(200), Held: mib(200)}); g != 0 {
		t.Fatalf("G12c: a floor of 200 MiB granted %v MiB", inMiB([]uint64{g}))
	}
	if g := r.Granted(); g < mib(200) {
		t.Fatalf("G12c: Σ %v MiB with 200 MiB buffered", inMiB([]uint64{g}))
	}
}

// askers is the total two askers of 256 MiB, sessions 1 and 2 of r, are granted after n rounds
// in which session 0 asks nothing.
func (r *grantRun) askers(n int) uint64 {
	gs := r.rounds(n, []uint64{0, mib(256), mib(256)}, make([]uint64, 3))
	return gs[1] + gs[2]
}

// G8, G8b: flushes reported since the fills count in F, from cumulative counts so a lost
// heartbeat loses none, until a fill received FillCover after them covers them.
func TestFlushesCountUntilAFillCoversThem(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	r.beat(0, PoolBeat{Flushed: mib(1000)})
	r.beat(0, PoolBeat{Flushed: mib(1100)})
	if g := r.askers(3); g != mib(462) {
		t.Fatalf("G8: granted Σ %v MiB with 100 MiB flushed, want 462", inMiB([]uint64{g}))
	}
	r.beat(0, PoolBeat{Flushed: mib(1250)})
	if g := r.askers(3); g != mib(387) {
		t.Fatalf("G8b: granted Σ %v MiB after a lost heartbeat, want 387", inMiB([]uint64{g}))
	}
	r.fills()
	if g := r.askers(2); g != mib(387) {
		t.Fatalf("G8: a fill received at once covered the flushes: granted Σ %v MiB", inMiB([]uint64{g}))
	}
	r.tick(FillCover)
	r.fills()
	if g := r.askers(2); g != mib(512) {
		t.Fatalf("G8: granted Σ %v MiB once a fill covers F, want 512", inMiB([]uint64{g}))
	}
}

// G11b: a shrink whose reply is lost counts at the old grant until a heartbeat echoes the new one.
func TestAShrinkCountsUntilEchoed(t *testing.T) {
	r := shrinkRun(t, grantPlants{})
	if g := r.Granted(); g != mib(768) {
		t.Fatalf("G11b: Σ %v MiB with the shrinks unechoed, want 768", inMiB([]uint64{g}))
	}
	for i := range 3 {
		r.beat(i, PoolBeat{Ask: mib(50), Held: mib(50)})
	}
	if g := r.Granted(); g != mib(150) {
		t.Fatalf("G11b: Σ %v MiB once echoed, want 150", inMiB([]uint64{g}))
	}
}

// shrinkRun shrinks three nodes' grants from 256 to 50 MiB, each reply lost, and heartbeats each
// once more still holding 256 MiB.
func shrinkRun(t *testing.T, pl grantPlants) *grantRun {
	r := roomy(t, 3)
	r.ctl.gplant = pl
	asks := []uint64{mib(256), mib(256), mib(256)}
	r.rounds(2, asks, make([]uint64, 3))
	for i := range 3 {
		if g := r.beat(i, PoolBeat{Ask: mib(50), Held: mib(256)}); g != mib(50) {
			t.Fatalf("shrunk to %v MiB", inMiB([]uint64{g}))
		}
	}
	for i := range 3 {
		r.beat(i, PoolBeat{Ask: mib(50), Held: mib(256)})
	}
	return r
}

// A daemon buffers under its old grant until a reply shrinks it, so the heartbeat that echoes the
// shrink may report more buffered than the new grant: the leader counts what it holds buffered.
func TestAnEchoedShrinkCountsWhatIsBuffered(t *testing.T) {
	r := newGrantRun(t, mib(2560), mib(16), 90, 2, mib(1280))
	r.rounds(2, []uint64{mib(80), 0}, make([]uint64, 2))
	r.beat(0, PoolBeat{Held: mib(80)})
	r.beat(1, PoolBeat{Flushed: mib(180)})
	r.beat(0, PoolBeat{Ask: mib(80), Buffered: mib(80)})
	if g := r.Granted(); g < mib(80) {
		t.Fatalf("Σ %v MiB with 80 MiB buffered", inMiB([]uint64{g}))
	}
}

// G12d: a daemon whose successor lost its cumulative count has its old (1 + k) × grant counted in
// F until fills after that heartbeat cover it.
func TestARestartedCountKeepsTheOldBudgetInF(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	r.beat(0, PoolBeat{Ask: mib(64), Flushed: mib(5000)})
	r.rounds(2, []uint64{mib(64), 0, 0}, make([]uint64, 3))
	r.beat(0, PoolBeat{})
	if g := r.askers(3); g != mib(416) {
		t.Fatalf("G12d: granted Σ %v MiB with 3 × 64 MiB in F, want 416", inMiB([]uint64{g}))
	}
	r.tick(FillCover)
	r.fills()
	if g := r.askers(2); g != mib(512) {
		t.Fatalf("G12d: granted Σ %v MiB once fills cover it", inMiB([]uint64{g}))
	}
}

// G9, G10: a new leader counts every live session at writeback_buffer until it echoes a grant of
// the new leader's, and a fenced session's grant until its fence is acknowledged.
func TestANewLeaderCountsEverySessionAtAFullBuffer(t *testing.T) {
	r := roomy(t, 10)
	asks := make([]uint64, 10)
	for i := range asks {
		asks[i] = mib(10)
	}
	r.rounds(2, asks, make([]uint64, 10))
	r.failover()
	r.hearAll()
	r.tick(FillCover)
	r.fills()
	if g := r.Granted(); g != 10*WritebackBuffer {
		t.Fatalf("G9: the new leader counts Σ %v MiB, want 10 × 256", inMiB([]uint64{g}))
	}
	r.opened()
	r.tick(FillCover)
	r.fills()
	if g := r.beat(0, PoolBeat{Ask: mib(10), Held: mib(10)}); g != mib(10) {
		t.Fatalf("G9: granted %v MiB once fills cover the new leader's lease", inMiB([]uint64{g}))
	}
	if g := r.Granted(); g != 10*WritebackBuffer {
		t.Fatalf("G9: Σ %v MiB once one session renewed, want 10 × 256 until it echoes", inMiB([]uint64{g}))
	}
	r.beat(0, PoolBeat{Ask: mib(10), Held: mib(10)})
	if g := r.Granted(); g != 9*WritebackBuffer+mib(10) {
		t.Fatalf("G9: Σ %v MiB once one session echoed this leader's grant", inMiB([]uint64{g}))
	}

	r = roomy(t, 2)
	r.rounds(2, []uint64{mib(100), mib(100)}, []uint64{0, 0})
	for r.tick(sec); !r.fenced(r.sess[1].id); r.tick(sec) {
		r.beat(0, PoolBeat{Ask: mib(100), Held: mib(100)})
		r.fills()
	}
	if g := r.Granted(); g != mib(200) {
		t.Fatalf("G10: Σ %v MiB with a session fenced and unacknowledged, want 200", inMiB([]uint64{g}))
	}
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
	r.fills()
	if g := r.Granted(); g != mib(100) {
		t.Fatalf("G10: Σ %v MiB once the fence is acknowledged, want 100", inMiB([]uint64{g}))
	}
}

// The old leader's reply granting session 0 80 MiB reaches it after it sent its first heartbeat to
// the new leader, holding nothing, and the new leader's reply to that is lost: the new leader
// counts it at writeback_buffer until it echoes a grant of the new leader's.
func TestALateReplyOfAnEarlierLeaderIsCounted(t *testing.T) {
	r := newGrantRun(t, mib(2560), mib(16), 90, 3, mib(1280))
	r.rounds(2, []uint64{0, 0, 0}, make([]uint64, 3))
	held := r.beat(0, PoolBeat{Ask: mib(80)})
	r.failover()
	r.hearAll()
	r.opened()
	for range 2 {
		r.tick(FillCover)
		r.fills()
	}
	r.beat(0, PoolBeat{})
	gs := make([]uint64, 3)
	for range 4 {
		for i := 1; i < 3; i++ {
			gs[i] = r.beat(i, PoolBeat{Ask: mib(80), Held: gs[i]})
		}
	}
	if land, gap := (1+ReuseBudget)*(held+gs[1]+gs[2]), r.ctl.poolGrant(1).gap; held == 0 || land > gap {
		t.Fatalf("daemons hold %v MiB: they can land %d blocks over a gap of %d", inMiB([]uint64{held, gs[1], gs[2]}), land, gap)
	}
}

// Session 0 holds 80 MiB buffered under the old leader's grant and heartbeats the new leader before
// its first step under its lease. It then flushes them onto disk 1, 10 MiB below its write_limit,
// after the fill that readies the pool was summed, and its heartbeat at the first step is lost. Had
// the new leader answered it with 0, the flushes would be counted nowhere: unanswered, the session
// still holds the old grant, which its next heartbeat adds to F.
func TestAFlushAfterAnUnansweredHeartbeatCountsInF(t *testing.T) {
	blocks := mib(2560)
	r := newGrantRun(t, blocks, mib(16), 90, 3, blocks*90/100-mib(10), blocks/2)
	gs := r.rounds(2, []uint64{0, 0, 0}, make([]uint64, 3))
	gs[0] = r.beat(0, PoolBeat{Ask: mib(80)})
	r.failover()
	r.hearAll()
	r.opened()
	held := gs[0]
	if g, ok := r.send(0, PoolBeat{Ask: mib(80), Buffered: held, Held: held}); ok {
		held = g
	}
	for range 2 {
		r.tick(FillCover)
		r.fills()
	}
	r.beat(0, PoolBeat{Held: held, Flushed: gs[0]})
	var g1, g2 uint64
	for range 4 {
		g1 = r.beat(1, PoolBeat{Ask: mib(80), Held: g1})
		g2 = r.beat(2, PoolBeat{Ask: mib(80), Held: g2})
	}
	if fill, land := r.live[0]+gs[0], (1+ReuseBudget)*(g1+g2); fill+land > blocks-r.reserve {
		t.Fatalf("disk 1 at %v MiB with %v MiB granted can land %v MiB past its top", inMiB([]uint64{fill}), inMiB([]uint64{g1, g2}), inMiB([]uint64{fill + land - (blocks - r.reserve)}))
	}
}

// A leader that loses its lease and regains it starts its grants over, as a new leader does: it
// counts every session at writeback_buffer until it took an answer of the regained lease, and
// grants nothing until fills received FillCover after the lease's first step.
func TestARegainedLeaseStartsGrantsOver(t *testing.T) {
	r := roomy(t, 2)
	gs := r.rounds(2, []uint64{mib(64), mib(64)}, make([]uint64, 2))
	before, answered := r.from[0], r.sess[0].answered
	in := r.inputs()
	in.Leased = false
	r.settle(in)
	r.tick(sec)
	r.fills()
	if g := r.beat(0, PoolBeat{Ask: mib(64), Held: gs[0]}); g != 0 || r.from[0] == before {
		t.Fatalf("granted %v MiB before fills cover the regained lease, under %+v", inMiB([]uint64{g}), r.from[0])
	}
	r.tick(FillCover)
	r.fills()
	// That answer is lost: the session has heard nothing of the regained lease.
	r.from[0], r.sess[0].answered = before, answered
	g := r.beat(0, PoolBeat{Ask: mib(64), Held: gs[0]})
	if s := r.Granted(); g != mib(64) || s != 2*WritebackBuffer {
		t.Fatalf("granted %v MiB, Σ %v MiB before an echo", inMiB([]uint64{g}), inMiB([]uint64{s}))
	}
	r.beat(0, PoolBeat{Ask: mib(64), Held: g})
	if s := r.Granted(); s != WritebackBuffer+mib(64) {
		t.Fatalf("Σ %v MiB once session 0 echoed", inMiB([]uint64{s}))
	}
}

// A Control rebuilt for the same term answers under a newer issuer than the one before it, so a
// daemon takes its answers and no echo of the earlier one's grant matches it.
func TestAControlRebuiltInItsTermIssuesANewerIssuer(t *testing.T) {
	r := roomy(t, 1)
	r.beat(0, PoolBeat{})
	before := r.from[0]
	r.tick(sec)
	r.ctl = r.load(r.l)
	r.fills()
	r.beat(0, PoolBeat{})
	if after := r.from[0]; after.Term != before.Term || after.Start <= before.Start {
		t.Fatalf("issuer %+v after %+v", after, before)
	}
}

// Seed 30 of the grant run: a new leader leaves a heartbeat before its first step under its lease
// unanswered and counts the session at writeback_buffer.
func TestAHeartbeatBeforeTheFirstStepIsUnanswered(t *testing.T) {
	r := roomy(t, 2)
	r.rounds(2, []uint64{mib(256), 0}, make([]uint64, 2))
	r.failover()
	if _, ok := r.send(0, PoolBeat{Ask: mib(256), Held: mib(256)}); ok {
		t.Fatal("answered before the first step")
	}
	r.tick(FillCover)
	r.fills()
	if g := r.Granted(); g != 2*WritebackBuffer {
		t.Fatalf("Σ %v MiB, want 2 × 256", inMiB([]uint64{g}))
	}
}

// BenchmarkSessionHeartbeatWithGrants answers heartbeats of 1,000 sessions asking 64 MiB each of
// pool 1, alone or beside 7 idle pools on its disks, whose counts its shared cap sums.
func BenchmarkSessionHeartbeatWithGrants(b *testing.B) {
	for _, pools := range []int{1, 8} {
		b.Run(fmt.Sprintf("pools=%d", pools), func(b *testing.B) {
			const n = 1000
			r := roomy(&testing.T{}, n)
			one := 1
			for p := 2; p <= pools; p++ {
				if err := r.ctl.SetPool(core.PoolID(p), chunkstore.PoolSpec{Replicas: &one, MinLive: &one, PGCount: new(uint32(8))}, r.in.Disks); err != nil {
					b.Fatal(err)
				}
			}
			asks := make([]uint64, n)
			for i := range asks {
				asks[i] = mib(64)
			}
			gs := r.rounds(2, asks, make([]uint64, n))
			if near := len(r.ctl.poolGrant(1).near); near != pools {
				b.Fatalf("pool 1 shares its disks with %d pools, want %d", near, pools)
			}
			beat := SessionBeat{Issuer: r.ctl.issuer, Pools: []PoolBeat{{Pool: 1, Ask: mib(64)}}}
			a := SessionAnswer{Grants: make([]PoolGrant, 0, 1)}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				c := r.sess[i%n]
				c.req++
				beat.Session, beat.Request, beat.Pools[0].Held = c.id, c.req, gs[i%n]
				r.ctl.Renew(r.at(), true, &beat, &a)
				gs[i%n] = a.Grants[0].Grant
			}
		})
	}
}

// The leader's answer to a node's report carries each disk's size and log reserve as its node
// reported them, 0 for a disk whose node has not, its fill while both of the leader's clocks show
// less than FillFresh since its heartbeat, and each pool's grants outstanding, write_limit and
// available figure as of the committed table's epoch.
func TestTheMembershipCarriesFreshFillsAndTheGrants(t *testing.T) {
	r := roomy(t, 2)
	r.rounds(1, []uint64{mib(256), mib(128)}, make([]uint64, 2))
	r.event(0, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: logOf(0), Fill: gb(400)}}}))
	var m Membership
	answer := func(disk uint32) DiskAddr {
		t.Helper()
		r.ctl.Membership(r.at(), &m, func(d *DiskEntry) (core.NodeID, bool) { return core.NodeID{Node: d.Node}, true })
		i := slices.IndexFunc(m.Disks, func(a DiskAddr) bool { return a.Disk == disk })
		if i < 0 {
			t.Fatalf("the answer has no disk %d: %+v", disk, m.Disks)
		}
		return m.Disks[i]
	}
	r.tick(FillFresh - 1)
	if a := answer(1); !a.Filled || a.Live != gb(400) || a.Blocks != gb(1000) || a.Reserve != 8*mib(64) {
		t.Fatalf("disk 1 answered as %+v", a)
	}
	fig, _, _ := r.ctl.Capacity(1)
	if want := []PoolGrant{{Pool: 1, Grant: r.Granted(), WriteLimit: 90, Available: fig.Available, Unheard: mib(128)}}; want[0].Grant == 0 || want[0].Available == 0 || !slices.Equal(m.Grants, want) || m.Epoch != r.ctl.Table().Epoch {
		t.Fatalf("the answer carries grants %+v as of epoch %d, want %+v", m.Grants, m.Epoch, want)
	}
	if a := answer(2); a.Blocks != 0 || a.Reserve != 0 {
		t.Fatalf("disk 2, whose node reported no size, answered as %+v", a)
	}
	r.now++
	if answer(1).Filled {
		t.Fatal("a fill FillFresh old on CLOCK_BOOTTIME was passed on")
	}
	r.now, r.raw = r.now-1, r.raw+1
	if answer(1).Filled {
		t.Fatal("a fill FillFresh old on CLOCK_MONOTONIC_RAW was passed on")
	}
}

// G10b: a session cut off from the leader streams under its 64 MiB grant until its fence is
// acknowledged, then leaves the table. The flushes it landed until then may postdate every fill the
// leader holds, so its (1 + k) × 64 MiB stays in F until a fill FillCover later covers them, and the
// others' grants keep 2 × Σ + F within available meanwhile.
func TestASessionThatLeftTheTableCountsInFUntilAFillCoversIt(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	r.rounds(2, []uint64{mib(64), 0, 0}, make([]uint64, 3))
	for r.tick(sec); !r.fenced(r.sess[0].id); r.tick(sec) {
		r.beat(1, PoolBeat{})
		r.beat(2, PoolBeat{})
		r.fills()
	}
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
	r.fills()
	if slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == r.sess[0].id }) {
		t.Fatal("the fenced session is still in the table once its fence is acknowledged")
	}
	others := func() uint64 {
		var g1, g2 uint64
		for range 3 {
			for r.settle(r.inputs()) {
			}
			g1 = r.beat(1, PoolBeat{Ask: mib(256), Held: g1})
			g2 = r.beat(2, PoolBeat{Ask: mib(256), Held: g2})
		}
		return g1 + g2
	}
	if g, f := others(), (1+ReuseBudget)*mib(64); 2*g+f > mib(1024) {
		t.Fatalf("G10b: granted Σ %v MiB the moment the fenced session left, with %v MiB it may have landed past the fills: over the 1024 MiB available", inMiB([]uint64{g}), inMiB([]uint64{f}))
	}
	r.tick(FillCover)
	r.fills()
	if g := others(); g != mib(512) {
		t.Fatalf("G10b: granted Σ %v MiB once a fill covers the left session's flushes, want 512", inMiB([]uint64{g}))
	}
}

// G10b under a lost answer: the commit that removes the fenced session applies but its answer is
// lost, so the Control reads the state again (load) and must count the session in F there too.
func TestASessionThatLeftTheTableUnderALostAnswerCountsInF(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	r.rounds(2, []uint64{mib(64), 0, 0}, make([]uint64, 3))
	for r.tick(sec); !r.fenced(r.sess[0].id); r.tick(sec) {
		r.beat(1, PoolBeat{})
		r.beat(2, PoolBeat{})
		r.fills()
	}
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
	r.lose = true
	r.fills()
	if r.lose {
		t.Fatal("no commit answered after the fence was acknowledged")
	}
	if slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == r.sess[0].id }) {
		t.Fatal("the fenced session is still in the table once its fence is acknowledged")
	}
	others := func() uint64 {
		var g1, g2 uint64
		for range 3 {
			for r.settle(r.inputs()) {
			}
			g1 = r.beat(1, PoolBeat{Ask: mib(256), Held: g1})
			g2 = r.beat(2, PoolBeat{Ask: mib(256), Held: g2})
		}
		return g1 + g2
	}
	if g, f := others(), (1+ReuseBudget)*mib(64); 2*g+f > mib(1024) {
		t.Fatalf("G10b: granted Σ %v MiB the moment the fenced session left, with %v MiB it may have landed past the fills: over the 1024 MiB available", inMiB([]uint64{g}), inMiB([]uint64{f}))
	}
	r.tick(FillCover)
	r.fills()
	if g := others(); g != mib(512) {
		t.Fatalf("G10b: granted Σ %v MiB once a fill covers the left session's flushes, want 512", inMiB([]uint64{g}))
	}
}

// G10b across a failover: the leader that counted the left session in F loses its lease before a
// fill covers it; its successor grants nothing until fills taken FillCover after its first step.
func TestASessionThatLeftTheTableBeforeAFailoverCountsUntilFillsCoverIt(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	r.rounds(2, []uint64{mib(64), 0, 0}, make([]uint64, 3))
	for r.tick(sec); !r.fenced(r.sess[0].id); r.tick(sec) {
		r.beat(1, PoolBeat{})
		r.beat(2, PoolBeat{})
		r.fills()
	}
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
	r.fills()
	if slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == r.sess[0].id }) {
		t.Fatal("the fenced session is still in the table once its fence is acknowledged")
	}
	r.failover()
	others := func() uint64 {
		var g1, g2 uint64
		for range 3 {
			for r.settle(r.inputs()) {
			}
			g1 = r.beat(1, PoolBeat{Ask: mib(256), Held: g1})
			g2 = r.beat(2, PoolBeat{Ask: mib(256), Held: g2})
		}
		return g1 + g2
	}
	if g, f := others(), (1+ReuseBudget)*mib(64); 2*g+f > mib(1024) {
		t.Fatalf("G10b: granted Σ %v MiB the moment the fenced session left, with %v MiB it may have landed past the fills: over the 1024 MiB available", inMiB([]uint64{g}), inMiB([]uint64{f}))
	}
	r.tick(FillCover)
	r.fills()
	if g := others(); g != mib(512) {
		t.Fatalf("G10b: granted Σ %v MiB once a fill covers the left session's flushes, want 512", inMiB([]uint64{g}))
	}
}
