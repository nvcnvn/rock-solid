package lease

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var cfg = DefaultConfig

var grantor = core.NodeID{Node: 2}

// clocks are a node's two clocks as linear functions of real time, their rates in parts per billion.
type clocks struct {
	boot, raw         int64
	bootRate, rawRate int64
}

// freeze stops the clocks at real for p, CLOCK_BOOTTIME advancing boot of it, as they read from real + p on; until then they read behind.
func (c *clocks) freeze(real, boot, p core.Tick) {
	c.boot -= int64(p-boot) * c.bootRate / 1e9
	c.raw -= int64(p) * c.rawRate / 1e9
}

// setRaw changes the raw rate at real, the clock continuous.
func (c *clocks) setRaw(real core.Tick, rawRate int64) {
	c.raw += int64(real)*c.rawRate/1e9 - int64(real)*rawRate/1e9
	c.rawRate = rawRate
}

func (c clocks) at(real core.Tick) Time {
	return Time{Boot: core.Tick(c.boot + int64(real)*c.bootRate/1e9), Raw: core.Tick(c.raw + int64(real)*c.rawRate/1e9)}
}

func rate(ppb int64) int64 { return 1e9 + ppb }

// round is a request sent at real time ask and granted at real time ask + d, arriving at ask + 2d.
func round(h *Holder, gr *Grantor, hc, gc clocks, ask, d core.Tick, id core.RequestID) bool {
	h.Ask(grantor, id, hc.at(ask))
	sup, ok := gr.Grant(core.NodeID{Node: 1}, 1, 1, gc.at(ask+d))
	if !ok {
		return false
	}
	return h.OnGrant(grantor, Grant{ID: id, Run: gr.Run(), Raw: gc.at(ask + d).Raw, Support: sup}, hc.at(ask+2*d))
}

// lastReal is the last real time, in µs, at which ok holds, ok holding at from and failing by to.
func lastReal(from, to core.Tick, ok func(core.Tick) bool) core.Tick {
	for to-from > 1 {
		mid := (from + to) / 2
		if ok(mid) {
			from = mid
		} else {
			to = mid
		}
	}
	return from
}

// Each side counts the lease on both clocks, the holder ending it lease_drift and HiddenSuspend early on the faster and the grantor keeping it until the slower shows the whole lease, so a slew or a bad calibration only shortens the holder's lease or lengthens the grantor's wait.
func TestLeaseTime(t *testing.T) {
	const slew, chrony, osc = 226_000_000, 83_333_333, 100_000
	for _, tc := range []struct {
		name                     string
		hBoot, hRaw, gBoot, gRaw int64
		holderEnd, grantorEnd    core.Tick
	}{
		{"exact", 0, 0, 0, 0, 2_910_000, 4_000_500},
		{"holder boot fast", slew, 0, 0, 0, 2_373_500, 4_000_500},
		{"holder boot slow", -slew, 0, 0, 0, 2_910_000, 4_000_500},
		{"grantor boot fast", 0, 0, slew, 0, 2_910_000, 4_000_500},
		{"grantor boot slow", 0, 0, -slew, 0, 2_910_000, 5_168_000},
		{"opposite slews", -slew, 0, slew, 0, 2_910_000, 4_000_500},
		{"chrony", -chrony, 0, chrony, 0, 2_910_000, 4_000_500},
		{"raw 1% apart, margin widened to 2.52%", 0, -10_000_000, 0, 10_000_000, 2_849_000, 4_000_500},
		{"oscillators", -osc, -osc, osc, osc, 2_910_000, 4_000_000},
		{"no daemon, raw 1% apart, full window", -10_000_000, -10_000_000, 10_000_000, 10_000_000, 2_877_500, 3_961_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := clocks{boot: 5e9, raw: 7e9, bootRate: rate(tc.hBoot), rawRate: rate(tc.hRaw)}
			gc := clocks{boot: 11e9, raw: 13e9, bootRate: rate(tc.gBoot), rawRate: rate(tc.gRaw)}
			const base = 30_000_000
			h, g := NewHolder(cfg), NewGrantor(cfg, 1, gc.at(0))
			id := core.RequestID(0)
			for at := core.Tick(base - 10_000_000); at < base; at += 1_000_000 {
				id++
				round(h, g, hc, gc, at, 500, id)
			}
			id++
			round(h, g, hc, gc, base, 500, id)
			if !h.Valid(grantor, hc.at(base+1000)) {
				t.Fatal("no lease after a full window")
			}
			he := lastReal(base, base+10_000_000, func(r core.Tick) bool { return h.Valid(grantor, hc.at(r)) }) - base
			ge := lastReal(base, base+10_000_000, func(r core.Tick) bool { return g.Live(core.NodeID{Node: 1}, gc.at(r)) }) - base
			if !near(he+1, tc.holderEnd) || !near(ge+1, tc.grantorEnd) {
				t.Fatalf("holder ends at %d µs, grantor at %d; want %d and %d", he+1, ge+1, tc.holderEnd, tc.grantorEnd)
			}
			if he >= ge {
				t.Fatal("the holder's lease outlasts the grant")
			}
		})
	}
}

// near reports whether a and b are within a millisecond, the tables' precision.
func near(a, b core.Tick) bool { return max(a, b)-min(a, b) <= 1000 }

// grants feeds h the window's grants from g as (s, r, g) triples on the holder's raw clock and the grantor's, the grantor's run 1.
func grants(h *Holder, triples ...[3]core.Tick) {
	for i, x := range triples {
		h.Ask(grantor, core.RequestID(i+1), Time{Boot: x[0], Raw: x[0]})
		h.OnGrant(grantor, Grant{ID: core.RequestID(i + 1), Run: 1, Raw: x[2], Support: 1}, Time{Boot: x[1], Raw: x[1]})
	}
}

// The holder pairs the shortest-round-trip grants of the first and last thirds of its window, widens its margin by the bound's excess over 1 + lease_drift / 2 and takes no lease at max_margin.
func TestRateBound(t *testing.T) {
	const g0 = 50_000_000
	for _, tc := range []struct {
		name   string
		win    [][3]core.Tick
		bound  uint64
		margin uint64
		lease  bool
	}{
		{"exact, 1 ms", [][3]core.Tick{{0, 1000, g0}, {3_333_333, 3_334_333, g0 + 3_334_333}}, 1_000_601, 10_000, true},
		{"exact, 100 µs", [][3]core.Tick{{0, 100, g0}, {3_333_333, 3_333_433, g0 + 3_333_433}}, 1_000_061, 10_000, true},
		{"1% fast", [][3]core.Tick{{0, 100, g0 + 50}, {3_333_333, 3_333_433, g0 + 50 + 3_366_666}}, 1_010_031, 15_031, true},
		{"0.6% fast", [][3]core.Tick{{0, 100, g0}, {3_333_333, 3_333_433, g0 + 3_353_333}}, 1_006_031, 11_031, true},
		{"0.4% fast", [][3]core.Tick{{0, 100, g0}, {3_333_333, 3_333_433, g0 + 3_346_666}}, 1_004_031, 10_000, true},
		{"1% slow", [][3]core.Tick{{0, 100, g0}, {3_333_333, 3_333_433, g0 + 3_300_000}}, 990_030, 10_000, true},
		{"slow first third", [][3]core.Tick{{0, 50_000, g0}, {3_333_333, 3_333_433, g0 + 3_333_433}}, 1_015_259, 20_259, true},
		{"one slow grant in the first third", [][3]core.Tick{{0, 50_000, g0 - 9_000}, {100_000, 100_100, g0 + 100_100}, {3_333_333, 3_333_433, g0 + 3_333_433}}, 1_000_031, 10_000, true},
		{"6 s span", [][3]core.Tick{{0, 100, g0}, {4_000_000, 4_000_100, g0 + 4_000_100}, {6_000_000, 6_000_100, g0 + 6_000_100}}, 1_000_051, 10_000, true},
		{"second grant rate_gap after the first, 100 µs", [][3]core.Tick{{0, 100, g0}, {100_100, 100_200, g0 + 100_200}}, 1_002_000, 10_000, true},
		{"second grant rate_gap after the first, 1 ms", [][3]core.Tick{{0, 1000, g0}, {101_000, 102_000, g0 + 102_000}}, 1_020_000, 25_000, true},
		{"50% fast", [][3]core.Tick{{0, 100, g0}, {1_000_100, 1_000_200, g0 + 1_505_000}}, 1_505_000, 510_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHolder(cfg)
			grants(h, tc.win...)
			last := tc.win[len(tc.win)-1]
			m, widened := h.Margin(grantor)
			if b := h.Bound(grantor); b != tc.bound || m != tc.margin || widened != (tc.margin > cfg.Drift) {
				t.Fatalf("bound %d margin %d widened %v, want %d and %d", b, m, widened, tc.bound, tc.margin)
			}
			if got := h.Valid(grantor, Time{Boot: last[1], Raw: last[1]}); got != tc.lease {
				t.Fatalf("lease %v, want %v", got, tc.lease)
			}
		})
	}
}

// A grant arriving more than rate_window after the last one, on the holder's raw clock, starts a new window, so it gives no lease; one arriving at rate_window joins the window.
func TestAGrantPastARateWindowAfterTheLastStartsANewWindow(t *testing.T) {
	const g0 = 50_000_000
	for _, gap := range []core.Tick{cfg.Window, cfg.Window + 1} {
		h := NewHolder(cfg)
		grants(h, [3]core.Tick{0, 1000, g0}, [3]core.Tick{100_000, 101_000, g0 + 101_000})
		r := 101_000 + gap
		h.Ask(grantor, 3, Time{Boot: r - 1000, Raw: r - 1000})
		if h.OnGrant(grantor, Grant{ID: 3, Run: 1, Raw: g0 + r, Support: 1}, Time{Boot: r, Raw: r}) {
			t.Fatal("tripped")
		}
		fresh := gap > cfg.Window
		if (h.Bound(grantor) == 0) != fresh || h.Valid(grantor, Time{Boot: r, Raw: r}) == fresh {
			t.Fatalf("gap %d: bound %d, lease %v", gap, h.Bound(grantor), h.Valid(grantor, Time{Boot: r, Raw: r}))
		}
	}
}

// A window's first grant gives no lease; the holder asks again rate_gap after it arrives, and its second grant gives the first lease.
func TestTheFirstGrantOfAWindowGivesNoLease(t *testing.T) {
	h := NewHolder(cfg)
	if !h.Due(grantor, Time{}) {
		t.Fatal("first contact is not due")
	}
	grants(h, [3]core.Tick{0, 100, 50_000_000})
	if h.Valid(grantor, Time{Boot: 100, Raw: 100}) {
		t.Fatal("a lease before the first bound")
	}
	if h.Due(grantor, Time{Boot: 100_099, Raw: 100_099}) || !h.Due(grantor, Time{Boot: 100_100, Raw: 100_100}) {
		t.Fatal("the second ask is not due exactly rate_gap after the first grant arrived")
	}
	if n := h.Next(grantor, Time{Boot: 100, Raw: 100}); n != 100_100 {
		t.Fatalf("next ask at %d", n)
	}
}

// A Raft leader counts a follower's lease only under the run and support epoch it was fortified under.
func TestSupportedNamesTheRunAndSupportEpoch(t *testing.T) {
	h := NewHolder(cfg)
	grants(h, [3]core.Tick{0, 100, 50_000_000}, [3]core.Tick{100_100, 100_200, 50_100_100})
	now := Time{Boot: 100_200, Raw: 100_200}
	if !h.Supported(grantor, 1, 1, now) {
		t.Fatal("not supported under the grant's run and support epoch")
	}
	if h.Supported(grantor, 2, 1, now) || h.Supported(grantor, 1, 2, now) || h.Supported(core.NodeID{Node: 9}, 1, 1, now) {
		t.Fatal("supported under another run, support epoch or grantor")
	}
	if h.Supported(grantor, 1, 1, Time{Boot: 100_100 + 2_960_000, Raw: 100_100 + 2_960_000}) {
		t.Fatal("supported once the lease ended")
	}
}

// A window's first grant that arrives over a heartbeat after its request still has the next ask due rate_gap after it arrived, and no sooner, so that a timer set for it does not fire again and again at once.
func TestALateFirstGrantSetsTheNextAskRateGapLater(t *testing.T) {
	h := NewHolder(cfg)
	grants(h, [3]core.Tick{0, 1_500_000, 50_000_000})
	at := Time{Boot: 1_500_000, Raw: 1_500_000}
	if h.Due(grantor, at) {
		t.Fatal("the second ask is due as the late first grant arrives")
	}
	if n := h.Next(grantor, at); n != 1_600_000 {
		t.Fatalf("next ask at %d, want rate_gap after the grant arrived", n)
	}
}

// A grant or heartbeat from a grantor's new run, or with a raw reading below the last, ends the lease taken from its previous run and starts a new window.
func TestANewRunEndsTheOldRunsLease(t *testing.T) {
	for _, viaHeartbeat := range []bool{false, true} {
		for _, newRun := range []bool{false, true} {
			h := NewHolder(cfg)
			grants(h, [3]core.Tick{0, 100, 50_000_000}, [3]core.Tick{100_100, 100_200, 50_100_200})
			at := Time{Boot: 200_000, Raw: 200_000}
			if !h.Valid(grantor, at) {
				t.Fatal("no lease")
			}
			run, raw := uint64(1), core.Tick(1_200)
			if newRun {
				run, raw = 2, 50_200_000
			}
			if viaHeartbeat {
				if h.OnHeartbeat(grantor, run, raw, at) {
					t.Fatal("a new run tripped the step check")
				}
			} else {
				h.Ask(grantor, 9, at)
				h.OnGrant(grantor, Grant{ID: 9, Run: run, Raw: raw, Support: 1}, at)
			}
			if h.Valid(grantor, at) || h.Bound(grantor) != 0 {
				t.Fatalf("heartbeat %v new run %v: the old run's lease or bound survives", viaHeartbeat, newRun)
			}
		}
	}
}

// pauseHolder holds a lease of margin m from its last grant a: s_a = 1,000,000, r_a = 1,001,000, g_a = 50,000,500.
func pauseHolder(t *testing.T, ratePPM uint64) *Holder {
	h := NewHolder(cfg)
	dr := core.Tick(1_000_000 - 901_000)
	grants(h, [3]core.Tick{900_000, 901_000, 50_000_500 - core.Tick(uint64(dr)*ratePPM/PPM)}, [3]core.Tick{1_000_000, 1_001_000, 50_000_500})
	if !h.Valid(grantor, Time{Boot: 1_001_000, Raw: 1_001_000}) {
		t.Fatal("no lease")
	}
	return h
}

// A heartbeat whose raw reading moved further since the last grant than that lease's margin allows ends every lease.
func TestTheStepCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rate  uint64
		r, g  core.Tick
		trips bool
	}{
		{"steady", PPM, 2_001_000, 51_000_500, false},
		{"at the limit", PPM, 2_001_000, 51_011_611, false},
		{"past it", PPM, 2_001_000, 51_011_612, true},
		{"2% fast with its 2.5% margin", 1_020_000, 2_001_000, 51_020_500, false},
		{"holder frozen 10 s", PPM, 2_001_000, 61_000_500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := pauseHolder(t, tc.rate)
			other := core.NodeID{Node: 3}
			h.Ask(other, 1, Time{Boot: 900_000, Raw: 900_000})
			at := Time{Boot: tc.r, Raw: tc.r}
			if got := h.OnHeartbeat(grantor, 1, tc.g, at); got != tc.trips {
				t.Fatalf("tripped %v", got)
			}
			if h.Valid(grantor, at) == tc.trips {
				t.Fatal("the lease outlived the trip, or a trip that did not happen ended it")
			}
			if tc.trips && (!h.Due(grantor, at) || !h.Due(other, at) || h.Bound(grantor) != 0) {
				t.Fatal("after a trip the holder does not ask every grantor again at once with a new window")
			}
		})
	}
}

// A holder reports per grantor its lease as Left and Margin do, the shortest round trip of its
// grants and its step-check trips; a grantor its grant's support epoch and time left.
func TestThePairsLeaseDetail(t *testing.T) {
	h := pauseHolder(t, PPM)
	at := Time{Boot: 1_001_000, Raw: 1_001_000}
	held := func(t Time) (xs []Held) {
		h.EachHeld(t, func(x Held) { xs = append(xs, x) })
		return xs
	}
	m, _ := h.Margin(grantor)
	want := Held{Peer: grantor, Left: h.Left(grantor, at), Support: 1, Margin: m, Bound: h.Bound(grantor), RTT: 1000}
	if got := held(at); len(got) != 1 || got[0] != want || want.Left == 0 {
		t.Fatalf("held %+v, want %+v", got, want)
	}
	late := Time{Boot: 2_001_000, Raw: 2_001_000}
	if !h.OnHeartbeat(grantor, 1, 61_000_500, late) {
		t.Fatal("no trip")
	}
	if got := held(late); got[0].Trips != 1 || got[0].Left != 0 {
		t.Fatalf("after a trip: %+v", got[0])
	}
	g := NewGrantor(cfg, 1, Time{})
	given := func(t Time) (xs []Given) {
		g.EachGiven(t, func(x Given) { xs = append(xs, x) })
		return xs
	}
	start := Time{Boot: cfg.Lease, Raw: cfg.Lease}
	if _, ok := g.Grant(core.NodeID{Node: 1}, 1, 1, start); !ok {
		t.Fatal("no grant")
	}
	gv := given(Time{Boot: cfg.Lease + 1000, Raw: cfg.Lease + 1000})
	if len(gv) != 1 || gv[0] != (Given{Peer: core.NodeID{Node: 1}, Support: 1, Left: cfg.Lease - 1000}) {
		t.Fatalf("given %+v", gv)
	}
	if gv := given(Time{Boot: 2 * cfg.Lease, Raw: 2 * cfg.Lease}); gv[0].Left != 0 {
		t.Fatalf("given past the lease %+v", gv)
	}
}

// The step check runs only against a grant that gave a lease: a window's first grant gave none, so a grantor 4% fast forms its bound on the second.
func TestTheStepCheckSkipsAGrantThatGaveNoLease(t *testing.T) {
	h := NewHolder(cfg)
	grants(h, [3]core.Tick{1_000_000, 1_001_000, 50_000_500})
	h.Ask(grantor, 7, Time{Boot: 1_100_900, Raw: 1_100_900})
	if h.OnGrant(grantor, Grant{ID: 7, Run: 1, Raw: 50_104_500, Support: 1}, Time{Boot: 1_101_000, Raw: 1_101_000}) {
		t.Fatal("tripped on a window's second grant")
	}
	if !h.Valid(grantor, Time{Boot: 1_101_000, Raw: 1_101_000}) {
		t.Fatal("no lease from the second grant")
	}
}

// A margin past a whole lease, which only the checkBeforeBound plant's step check meets, on a grant that gave no lease, allows any step: the holder never trips on it.
func TestAMarginPastAWholeLeaseNeverTrips(t *testing.T) {
	h := NewHolder(cfg)
	h.plant.checkBeforeBound = true
	grants(h, [3]core.Tick{0, 40_000, 50_000_000}, [3]core.Tick{100_000, 140_000, 50_140_000})
	if m, _ := h.Margin(grantor); m <= PPM {
		t.Fatalf("margin %d, want past %d", m, PPM)
	}
	if h.OnHeartbeat(grantor, 1, 50_141_000, Time{Boot: 150_000, Raw: 150_000}) {
		t.Fatal("tripped")
	}
}

// Resumed ends every lease a holder holds, and a grantor keeps its grants and its restart wait, drawing only a new run ID.
func TestResumed(t *testing.T) {
	h := pauseHolder(t, PPM)
	h.Resumed()
	at := Time{Boot: 1_001_000, Raw: 1_001_000}
	if h.Valid(grantor, at) || !h.Due(grantor, at) {
		t.Fatal("a lease outlived Resumed, or the holder does not ask again at once")
	}
	g := NewGrantor(cfg, 1, Time{})
	if _, ok := g.Grant(grantor, 1, 1, Time{Boot: 5_000_000, Raw: 5_000_000}); !ok {
		t.Fatal("no grant after the restart wait")
	}
	g.Resumed(2)
	if g.Run() != 2 || !g.Live(grantor, Time{Boot: 6_000_000, Raw: 6_000_000}) {
		t.Fatal("Resumed changed the grantor's grants or kept its run ID")
	}
}

// A grant that lapsed on both of the grantor's clocks is never renewed: the next grant takes a new support epoch, whatever request it answers.
func TestSupportEpochs(t *testing.T) {
	g := NewGrantor(cfg, 1, Time{})
	at := func(s core.Tick) Time { return Time{Boot: s * 1_000_000, Raw: s * 1_000_000} }
	s1, _ := g.Grant(grantor, 5, 5, at(10))
	s2, _ := g.Grant(grantor, 5, 5, at(12))
	if s1 != s2 {
		t.Fatalf("a renewal changed the support epoch, %d to %d", s1, s2)
	}
	if !g.Live(grantor, at(15)) || g.Live(grantor, at(16)) {
		t.Fatal("the grant does not end once both clocks show the lease")
	}
	if sup, ok := g.Supporting(grantor, at(15)); !ok || sup != s2 {
		t.Fatalf("supporting %d %v while the grant runs, want %d", sup, ok, s2)
	}
	if _, ok := g.Supporting(grantor, at(16)); ok {
		t.Fatal("supporting once the grant ended")
	}
	if s3, _ := g.Grant(grantor, 5, 5, at(26)); s3 != s2+1 {
		t.Fatalf("a grant after a lapse took support epoch %d, want %d", s3, s2+1)
	}
	if _, ok := g.Grant(grantor, 4, 5, at(27)); ok {
		t.Fatal("a renewal for a holder that reported an older table")
	}
	if _, ok := g.Grant(core.NodeID{Node: 9}, 4, 5, at(27)); ok {
		t.Fatal("a fresh grant for a holder that reported an older table")
	}
}

// A node that starts grants nothing and joins no peering until both its clocks show one lease, however fast either runs.
func TestTheRestartWait(t *testing.T) {
	start := Time{Boot: 100_000_000, Raw: 77_000_000}
	g := NewGrantor(cfg, 1, start)
	fastBoot := func(real core.Tick) Time {
		return Time{Boot: start.Boot + real*101/100, Raw: start.Raw + real}
	}
	if !g.Waiting(fastBoot(3_999_999)) || g.Waiting(fastBoot(4_000_000)) {
		t.Fatal("the wait does not end when the slower clock shows the lease")
	}
	if _, ok := g.Grant(grantor, 1, 1, fastBoot(3_999_999)); ok {
		t.Fatal("a grant during the restart wait")
	}
	if end := g.WaitEnd(fastBoot(0)); end != start.Boot+4_000_000 {
		t.Fatalf("wait end %d", end)
	}
}

// A grantor's wait is a timer on CLOCK_BOOTTIME; one that fires while the raw clock shows less than the lease finds the grant live and names the remainder.
func TestUntilSetsAnotherTimerForTheRemainder(t *testing.T) {
	g := NewGrantor(cfg, 1, Time{})
	g.Grant(grantor, 1, 1, Time{Boot: 10_000_000, Raw: 10_000_000})
	fired := Time{Boot: 14_000_000, Raw: 13_900_000}
	if !g.Live(grantor, fired) {
		t.Fatal("the grant ended before the raw clock showed the lease")
	}
	if u := g.Until(grantor, fired); u != 14_100_000 {
		t.Fatalf("next timer at %d", u)
	}
}

// pairMsg is a grant or heartbeat in flight to the holder, sent at real time sent and arriving at at.
type pairMsg struct {
	sent core.Tick
	at   core.Tick
	beat bool
	gr   Grant
	run  uint64
	raw  core.Tick
}

// bySend orders messages as the transport delivers a peer's: in the order sent, a message waiting behind those sent before it.
func bySend(a, b pairMsg) int { return cmp.Compare(a.sent, b.sent) }

// firstLease is the most real time a pair no fault touches, on 1 ms round trips, takes to hold a lease after the first request its grantor grants: rate_gap on a holder raw clock up to 4% slow, two round trips, and three steps of the run.
var firstLease = cfg.RateGap*100/96 + 2*2_000 + 3*10_000

// pairFaultFor is the real time a pair run has faults for, and pairQuiet the time without after: a stop
// of the grantor or its holder of up to 6.1 s from the faults' last moment, a restart wait of a
// lease on clocks up to 27% slow, and 2 s more. An ask waits pairAnswer at most from then.
const (
	pairFaultFor = core.Tick(60_000_000)
	pairQuiet    = core.Tick(16_000_000)
	pairAnswer   = core.Tick(2_000_000)
)

// runPair runs a holder and a grantor for 60 s of real time with random clock rates, renewals and
// heartbeats; in three seeds of four, requests and heartbeats lost for up to 8 s at a time, at
// times from just after a grant, the grantor's VM stopped, the grantor rebooted, its raw rate
// rising 0.4%, the holder suspended with CLOCK_BOOTTIME up to 1 s short and no Resumed after a
// suspend under core.ResumeThreshold, at most one a lease (unless the holder keeps no Resume for one
// and a plant joins it; the design leaves out two such suspends of a cut-off holder within one lease), and the holder's VM stopped in place for over a heartbeat while its grant has two
// heartbeats to run, nothing lost
// from then until a lease after it ends (the design leaves out a stop no queued grantor message
// shows, and lost heartbeats after one); the fourth delivers the grantor's messages in the order
// sent, as a peer's arrive, and the others in the order they arrive. It returns the first time the holder holds a lease while
// its grantor neither keeps the grant nor, having rebooted while it ran, waits; or, in a quiet
// seed with raw rates within 4%, a step check that tripped; or, once the faults stopped and
// pairQuiet ran, the holder's asks since it last held a lease on a grant, if none gave it one.
func runPair(seed uint64, pl plants, c Config) error { return runPairCalls(seed, pl, c, &sim.Calls{}) }

func runPairCalls(seed uint64, pl plants, c Config, calls *sim.Calls) error {
	rng := core.NewRand(sim.Salted(seed))
	pick := func(lim int64) int64 { return int64(rng.Below(uint64(2*lim+1))) - lim }
	rawLim := int64(100_000)
	if rng.Chance(1, 2) {
		rawLim = 40_000_000
	}
	quiet := rng.Chance(1, 4)
	// Drawn from the seed so other draws keep their order.
	fast := quiet && seed%4 == 1
	delay := func() core.Tick {
		d := core.Tick(rng.Below(20_000))
		if fast {
			d /= 20
		}
		return d
	}
	node := func() clocks {
		c := clocks{boot: int64(rng.Below(1e12)), raw: int64(rng.Below(1e12)), rawRate: rate(pick(rawLim))}
		c.bootRate = c.rawRate + pick(226_000_000)
		if rng.Chance(1, 3) {
			c.bootRate = c.rawRate
		}
		return c
	}
	hc, gc := node(), node()
	h, g := NewHolder(c), NewGrantor(cfg, rng.Uint64(), gc.at(0))
	h.plant, g.plant = pl, pl
	holder := core.NodeID{Node: 1}
	real := core.Tick(5_000_000)
	id := core.RequestID(0)
	var cutUntil, gDownUntil, hDownUntil, beatAt core.Tick
	var msgs []pairMsg
	covered, gStopped, hStopped, hHidden, raised := false, false, false, false, false
	hide := c.Resume != 0 || pl == plants{}
	var keepUntil, firstAsk, hideAfter core.Tick
	leased := false
	faults := func() bool { return !quiet && real < pairFaultFor }
	lost := func() bool { return faults() && real >= keepUntil && (real < cutUntil || rng.Chance(1, 20)) }
	for real < pairFaultFor+pairQuiet {
		if faults() && real >= cutUntil && real >= keepUntil && rng.Chance(1, 2000) {
			cutUntil = real + core.Tick(rng.Below(8_000_000))
		}
		gUp, hUp := real >= gDownUntil, real >= hDownUntil
		if gStopped && gUp {
			gStopped = false
			g.Resumed(rng.Uint64())
		}
		if faults() && gUp && hUp {
			switch {
			case rng.Chance(1, 20_000):
				p := core.Tick(100_000 + rng.Below(6_000_000))
				gc.freeze(real, p, p)
				gDownUntil, gStopped = real+p, true
			case rng.Chance(1, 20_000):
				covered = g.Live(holder, gc.at(real)) || covered && g.Waiting(gc.at(real))
				gDownUntil = real + core.Tick(1_000_000+rng.Below(2_000_000))
				gc = node()
				g = NewGrantor(cfg, rng.Uint64(), gc.at(gDownUntil))
				g.plant = pl
				beatAt = 0
			case !raised && rng.Chance(1, 20_000):
				raised = true
				gc.setRaw(real, gc.rawRate+gc.rawRate*4/1000)
			case rng.Chance(1, 20_000):
				p := core.Tick(100_000 + rng.Below(6_000_000))
				short := core.Tick(rng.Below(1_000_000))
				hHidden = p < core.ResumeThreshold && hide && real >= hideAfter
				if hHidden {
					hideAfter = real + p + c.Lease
				}
				if !hHidden {
					short = min(short, sub(p, core.ResumeThreshold))
				}
				hc.freeze(real, p-min(p, short), p)
				hDownUntil = real + p
			case real >= cutUntil && g.Live(holder, gc.at(real+2*cfg.Heartbeat)) && rng.Chance(1, 20_000):
				p := cfg.Heartbeat + core.Tick(100_000+rng.Below(5_000_000))
				hc.freeze(real, 0, p)
				hDownUntil, hStopped, keepUntil = real+p, true, real+p+cfg.Lease
			}
			gUp, hUp = real >= gDownUntil, real >= hDownUntil
		}
		gt := gc.at(real)
		if gUp && gt.Boot >= beatAt {
			beatAt = gt.Boot + cfg.Heartbeat
			if g.Live(holder, gt) && !lost() {
				msgs = append(msgs, pairMsg{sent: real, at: real + delay(), beat: true, run: g.Run(), raw: gt.Raw})
				if quiet {
					slices.SortStableFunc(msgs, bySend)
				}
			}
		}
		if hUp && hDownUntil != 0 {
			if !hStopped && !hHidden {
				h.Resumed()
			}
			hDownUntil, hStopped, hHidden = 0, false, false
		}
		for hUp && len(msgs) > 0 && msgs[0].at <= real {
			m := msgs[0]
			msgs = msgs[1:]
			var tripped bool
			if m.beat {
				tripped = h.OnHeartbeat(grantor, m.run, m.raw, hc.at(real))
			} else {
				tripped = h.OnGrant(grantor, m.gr, hc.at(real))
				if h.Valid(grantor, hc.at(real)) {
					calls.Answer(0)
				}
				if !quiet && real >= keepUntil && rng.Chance(1, 30) {
					cutUntil = max(cutUntil, real+core.Tick(rng.Below(8_000_000)))
				}
			}
			if tripped && quiet {
				return fmt.Errorf("at real %d µs the step check tripped between a pair no fault touched", real)
			}
		}
		if !hUp {
			real += core.Tick(1 + rng.Below(10_000))
			continue
		}
		ht := hc.at(real)
		leased = leased || h.Valid(grantor, ht)
		if fast && !leased && firstAsk != 0 && real > firstAsk+firstLease {
			return fmt.Errorf("at real %d µs the pair holds no lease, %d µs after the first request granted", real, real-firstAsk)
		}
		booting := !gUp && !gStopped
		gt = gc.at(real)
		if gStopped {
			gt.Raw = gc.at(gDownUntil).Raw
		}
		if h.Valid(grantor, ht) && !(!booting && g.Live(holder, gt)) && !(covered && (booting || g.Waiting(gt))) {
			return fmt.Errorf("at real %d µs the holder holds a lease its grantor no longer keeps", real)
		}
		if h.Due(grantor, ht) && (quiet || rng.Chance(9, 10)) {
			id++
			h.Ask(grantor, id, ht)
			calls.Open(0, "lease ask", real)
			d1, d2 := delay(), delay()
			if gUp && real+d1 >= gDownUntil && !lost() {
				if sup, ok := g.Grant(holder, 1, 1, gc.at(real+d1)); ok && !lost() {
					if firstAsk == 0 {
						firstAsk = real
					}
					msgs = append(msgs, pairMsg{sent: real + d1, at: real + d1 + d2, gr: Grant{ID: id, Run: g.Run(), Raw: gc.at(real + d1).Raw, Support: sup}})
					if quiet {
						slices.SortStableFunc(msgs, bySend)
					} else {
						slices.SortStableFunc(msgs, func(a, b pairMsg) int { return cmp.Compare(a.at, b.at) })
					}
				}
			}
		}
		real += core.Tick(1 + rng.Below(10_000))
	}
	return calls.Unanswered(real - pairAnswer)
}

// A grant whose answer is lost fails the pair run.
func TestADroppedAnswerFailsThePairRun(t *testing.T) {
	if err := runPairCalls(0, plants{}, cfg, &sim.Calls{Drop: 3}); err == nil || !strings.Contains(err.Error(), "still unanswered") {
		t.Fatalf("an ask without its grant passes the run: %v", err)
	}
}

// Random clock rates per node, random renewal timing and heartbeats, requests and heartbeats lost for up to 8 s at a time, VM stops, reboots and suspends: no holder's lease ever ends after its grantor's count or the restart wait that covers it, with BOOTTIME slewed up to 22.6% and raw rates within 100 ppm, or raw within 4% and BOOTTIME slewed or at the raw rate, from the first lease; and no step check trips between a pair no fault touched.
func TestNoLeaseOutlastsItsGrant(t *testing.T) {
	seeds.Run(t, 0, 100, func(seed uint64) {
		if err := runPair(seed, plants{}, cfg); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The pair run's found seeds: 152401 delivers a heartbeat behind the grant sent after it, whose lower raw reading ends the pair's first lease (issue #51).
func TestNoLeaseOutlastsItsGrantOnItsFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{152401} {
		if err := runPair(seed, plants{}, cfg); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// Each planted bug, the epoch change model's counterexample of the same name, breaks the pair run
// at a seed of the first 500 (of 5,000 for the exact margin, which needs a rate rise after the
// bound and a partition after a grant). A lease outlasts its grant with no margin for a suspend too
// short to deliver Resumed (2 of 500); with that margin also planted away, which the other
// errors fit inside and which leaves the run no such suspend, with the holder ending it on the slower
// of its clocks (68 of 500), the grantor ending it on the faster (96), a lease before the first bound
// (1), that with the step check at 1 + lease_drift / 2 (14), widening only past 1 + 2 lease_drift
// (20), the margin max(lease_drift, 1 − 1/B) (3 of 5,000) and no end of leases on Resumed (7); with
// the margin, with no new window at a new run ID (9), no step check (52), one on grants only (53) and
// no restart wait (56). The step check trips between a pair no fault touched at 1 + lease_drift / 2
// (25) and against a grant that gave no lease (3).
func TestPlantedLeaseBugsBreakThePair(t *testing.T) {
	const outlasts, trips = "no longer keeps", "tripped"
	for _, p := range []struct {
		name     string
		seed     uint64
		n        int
		want     string
		pl       plants
		noResume bool
	}{
		{"no resume margin", 28, seeds.For(81, 19999), outlasts, plants{}, true},
		{"holder on the slower clock", 6, seeds.For(3388, 19999), outlasts, plants{slowerClock: true}, true},
		{"grantor on the faster clock", 8, seeds.For(3750, 19999), outlasts, plants{fasterClock: true}, true},
		{"lease before the bound", 21, seeds.For(87, 19999), outlasts, plants{beforeBound: true}, true},
		{"lease before the bound, half-drift step check", 6, seeds.For(535, 19999), outlasts, plants{beforeBound: true, halfStep: true}, true},
		{"widened only past twice the drift", 9, seeds.For(774, 19999), outlasts, plants{widenLate: true}, true},
		{"exact margin", 1056, seeds.For(7, 19999), outlasts, plants{marginExact: true}, true},
		{"no window per run", 6, seeds.For(329, 19999), outlasts, plants{noRunWindow: true}, false},
		{"no end on Resumed", 31, seeds.For(212, 19999), outlasts, plants{noResumedEnd: true}, true},
		{"no step check", 1, seeds.For(2248, 19999), outlasts, plants{noStepCheck: true}, false},
		{"step check on grants only", 1, seeds.For(2239, 19999), outlasts, plants{stepOnGrantsOnly: true}, false},
		{"no restart wait", 2, seeds.For(2634, 19999), outlasts, plants{noRestartWait: true}, false},
		{"half-drift step check", 3, seeds.For(1000, 19999), trips, plants{halfStep: true}, false},
		{"step check before the bound", 265, seeds.For(51, 19999), trips, plants{checkBeforeBound: true}, false},
	} {
		c := cfg
		if p.noResume {
			c.Resume = 0
		}
		if !seeds.Catch(t, &plantBudget, p.seed, p.n, func(seed uint64) (bool, error) {
			err := runPair(seed, p.pl, c)
			return err != nil && strings.Contains(err.Error(), p.want), err
		}) {
			t.Errorf("%s: no seed of %d from %d %s", p.name, p.n, p.seed, p.want)
		}
	}
}

// plantBudget is the package's scans' seeds past their first: a pair run takes 1 to 3 ms.
var plantBudget = seeds.Budget{Seeds: 30000}

// keptAcrossRunTrace is the trace of a lease kept across a grantor's new run ID, which the pair run, stopping one side at a time, never reaches: the holder stops in place 1 s after its lease formed while the grantor's heartbeats are lost; the grantor resumes with a new run ID at 2 s and heartbeats once more, its grant ends, and the holder continues at 5 s with only that heartbeat queued.
func keptAcrossRunTrace(pl plants) error {
	hc, gc := clocks{bootRate: rate(0), rawRate: rate(0)}, clocks{boot: 10_000_000, raw: 10_000_000, bootRate: rate(0), rawRate: rate(0)}
	h, g := NewHolder(cfg), NewGrantor(cfg, 1, Time{})
	h.plant, g.plant = pl, pl
	holder := core.NodeID{Node: 1}
	round(h, g, hc, gc, 0, 100, 1)
	round(h, g, hc, gc, cfg.RateGap+200, 100, 2)
	if !h.Valid(grantor, hc.at(cfg.RateGap+400)) {
		return fmt.Errorf("no lease")
	}
	hc.freeze(1_000_000, 0, 4_000_000)
	g.Resumed(2)
	raw := gc.at(2_000_000).Raw
	at := core.Tick(5_000_000)
	h.OnHeartbeat(grantor, g.Run(), raw, hc.at(at))
	if h.Valid(grantor, hc.at(at)) && !g.Live(holder, gc.at(at)) {
		return fmt.Errorf("at real %d µs the holder holds a lease its grantor no longer keeps", at)
	}
	return nil
}

// hiddenSuspendTrace is a holder cut off from its grantor, its clocks fast ppb fast and the grantor's 0.5% faster still, which spends the margin's headroom, suspended 0.999 s with CLOCK_BOOTTIME gaining nothing and no Resumed, 1 s after its lease formed, the holder ending each lease resume early for such a suspend.
func hiddenSuspendTrace(fast int64, resume core.Tick) error {
	c := cfg
	c.Resume = resume
	gfast := rate(fast) * 1005 / 1000
	hc, gc := clocks{bootRate: rate(fast), rawRate: rate(fast)}, clocks{boot: 10_000_000, raw: 10_000_000, bootRate: gfast, rawRate: gfast}
	h, g := NewHolder(c), NewGrantor(c, 1, Time{})
	round(h, g, hc, gc, 0, 10, 1)
	round(h, g, hc, gc, c.RateGap+20, 10, 2)
	if !h.Valid(grantor, hc.at(c.RateGap+40)) {
		return fmt.Errorf("no lease")
	}
	hc.freeze(1_000_000, 0, 999_000)
	end := lastReal(2_000_000, 10_000_000, func(r core.Tick) bool { return h.Valid(grantor, hc.at(r)) })
	if !g.Live(core.NodeID{Node: 1}, gc.at(end)) {
		return fmt.Errorf("at real %d µs the holder holds a lease its grantor no longer keeps", end)
	}
	return nil
}

// HiddenSuspend covers a suspend just under 1 s that delivers no Resumed on every raw clock from exact to RawFastest, its grantor fast enough to spend the margin's headroom; 1 s of the holder's own clock covers it on an exact one alone, and 30 ms less on none.
func TestTheResumeMarginCoversAHiddenSuspend(t *testing.T) {
	const fastest = RawFastest * 1000
	for _, tc := range []struct {
		fast   int64
		resume core.Tick
		kept   bool
	}{
		{0, HiddenSuspend, true}, {fastest, HiddenSuspend, true},
		{0, core.ResumeThreshold, true}, {fastest, core.ResumeThreshold, false},
		{0, core.ResumeThreshold - 30_000, false}, {fastest, HiddenSuspend - 30_000, false},
	} {
		err := hiddenSuspendTrace(tc.fast, tc.resume)
		if tc.kept && err != nil || !tc.kept && (err == nil || !strings.Contains(err.Error(), "no longer keeps")) {
			t.Errorf("clocks %d ppb fast, %d µs early: %v, want the lease within its grant %v", tc.fast, tc.resume, err, tc.kept)
		}
	}
}

// A lease kept across a grantor's new run ID outlasts its grant on its trace, which the correct holder passes.
func TestALeaseKeptAcrossANewRunBreaksItsTrace(t *testing.T) {
	if err := keptAcrossRunTrace(plants{}); err != nil {
		t.Fatalf("unplanted: %v", err)
	}
	if err := keptAcrossRunTrace(plants{keepOnNewRun: true}); err == nil || !strings.Contains(err.Error(), "no longer keeps") {
		t.Fatalf("planted: %v", err)
	}
}

// A window's second grant whose grantor read its raw clock 60 ms late, as a busy loop at start does, bounds the rate at 1.6: the margin passes max_margin and gives no lease, so the holder asks again rate_gap later, waking at the time Next names, and holds a lease within a few rate gaps of start rather than a heartbeat.
func TestADelayedSecondGrantCostsNoMoreThanAFewRateGaps(t *testing.T) {
	h := NewHolder(cfg)
	const g0 = 50_000_000
	grants(h, [3]core.Tick{0, 1_000, g0 + 500}, [3]core.Tick{101_000, 162_000, g0 + 161_500})
	for at := core.Tick(162_000); at < 250_000; {
		now := Time{Boot: at, Raw: at}
		if h.Valid(grantor, now) {
			return
		}
		if h.Due(grantor, now) {
			grants(h, [3]core.Tick{at, at + 1_000, g0 + at + 500})
			at += 1_000
			continue
		}
		if at = h.Next(grantor, now); at <= now.Boot {
			t.Fatalf("Next names %d at %d, when Due says no", at, now.Boot)
		}
	}
	m, _ := h.Margin(grantor)
	t.Fatalf("no lease 250 ms after the grantor started: margin %d ppm, bound %d", m, h.Bound(grantor))
}

// A grantor whose raw clock truly runs 1.6 times as fast keeps the margin past max_margin; with 1 ms round trips the holder still asks about once a rate_gap, not every round trip, and never holds a lease.
func TestAHolderPastMaxMarginAsksOnceARateGap(t *testing.T) {
	h := NewHolder(cfg)
	asks := 0
	for at := core.Tick(0); at < 2_000_000; {
		now := Time{Boot: at, Raw: at}
		if h.Valid(grantor, now) {
			t.Fatalf("a lease at %d on a grantor 1.6 times as fast", at)
		}
		if h.Due(grantor, now) {
			asks++
			id := core.RequestID(asks)
			h.Ask(grantor, id, now)
			h.OnGrant(grantor, Grant{ID: id, Run: 1, Raw: 50_000_000 + (at+500)*16/10, Support: 1}, Time{Boot: at + 1_000, Raw: at + 1_000})
			at += 1_000
			continue
		}
		if at = h.Next(grantor, now); at <= now.Boot {
			t.Fatalf("Next names %d at %d, when Due says no", at, now.Boot)
		}
	}
	if asks > 2_000_000/int(cfg.RateGap)+2 {
		t.Fatalf("%d asks in 2 s, more than one a rate_gap", asks)
	}
}
