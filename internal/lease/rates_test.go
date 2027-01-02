package lease

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A holder and grantor form a lease over a window at raw rates 2.9% and 3.1% fast,
// with the grantor's CLOCK_BOOTTIME 22.6% fast. After the last renewal grant the
// grantor's raw rate rises by lease_drift / 2, the holder is cut off, and its clocks
// stop for 0.999 s with no Resumed. The holder's lease must still end before the
// grantor's grant.
func TestALeaseDoesNotOutlastItsGrantAfterAHiddenPauseAndARateRise(t *testing.T) {
	hc := clocks{boot: 5e9, raw: 7e9, bootRate: rate(0), rawRate: rate(29_000_000)}
	gc := clocks{boot: 11e9, raw: 13e9, bootRate: rate(226_000_000), rawRate: rate(31_000_000)}
	h := NewHolder(cfg)
	g := NewGrantor(cfg, 1, gc.at(0))
	holder := core.NodeID{Node: 1}
	id := core.RequestID(0)
	var lastAsk core.Tick
	for real := core.Tick(5_000_000); real < 17_000_000; real += 1_000 {
		if !h.Due(grantor, hc.at(real)) {
			continue
		}
		id++
		if round(h, g, hc, gc, real, 50, id) {
			t.Fatalf("at %d µs the step check tripped on a healthy pair", real)
		}
		lastAsk = real
	}
	if lastAsk == 0 {
		t.Fatal("no grant was asked for")
	}
	gc.setRaw(lastAsk+100_000, gc.rawRate+gc.rawRate*5/1000)
	hc.freeze(lastAsk+500_000, 0, 999_000)
	he := lastReal(lastAsk, lastAsk+5_000_000, func(r core.Tick) bool { return h.Valid(grantor, hc.at(r)) }) - lastAsk
	ge := lastReal(lastAsk, lastAsk+5_000_000, func(r core.Tick) bool { return g.Live(holder, gc.at(r)) }) - lastAsk
	if he >= ge {
		t.Fatalf("holder lease ends at %d µs after its ask, grant at %d: the lease outlasts its grant by %d µs", he, ge, he-ge)
	}
}

// A holder whose clocks run 3% fast and a grantor whose clocks run 4% fast form a lease over a full window. The holder is then stopped in place for 0.999 s, under ResumeThreshold, with no messages delivered and no Resumed, so it wakes with the same clocks it had before the stop. Its lease ends after the grantor's grant has already lapsed.
func TestAHiddenSuspendUnderResumeThresholdDoesNotOutlastTheGrantOnFastClocks(t *testing.T) {
	hc := clocks{boot: 5e9, raw: 7e9, bootRate: rate(30_000_000), rawRate: rate(30_000_000)}
	gc := clocks{boot: 11e9, raw: 13e9, bootRate: rate(40_000_000), rawRate: rate(40_000_000)}
	const base = 30_000_000
	h, g := NewHolder(cfg), NewGrantor(cfg, 1, gc.at(0))
	holder := core.NodeID{Node: 1}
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
	const stop = 999_000
	hc.freeze(base+1000, 0, stop)
	wake := core.Tick(base + 1000 + stop)
	if !h.Valid(grantor, hc.at(wake)) || !g.Live(holder, gc.at(wake)) {
		t.Fatal("no lease and grant at the end of the hidden stop")
	}
	validEnd := lastReal(wake, base+10_000_000, func(r core.Tick) bool { return h.Valid(grantor, hc.at(r)) })
	liveEnd := lastReal(wake, base+10_000_000, func(r core.Tick) bool { return g.Live(holder, gc.at(r)) })
	if validEnd > liveEnd {
		t.Fatalf("holder's lease ends at real %d µs, %d µs after the grantor's grant ended at %d µs", validEnd, validEnd-liveEnd, liveEnd)
	}
}

// A holder and grantor with equal clocks take their first window grant at real 5 s. The holder then has a hidden suspend of 0.999 s, under core.ResumeThreshold, so its clocks stop while the grantor's keep running. After waking, the holder should take a lease within about rate_gap, but the grantor's raw readings are now nearly a second ahead of the holder's raw clock, so the window bound pairs the pre-suspend first-third grant with post-suspend grants and stays above max_margin for 3.1 s.
func TestAHiddenHolderSuspendDoesNotStopLeaseFormationForSeconds(t *testing.T) {
	const (
		base = core.Tick(5_000_000)
		stop = core.Tick(999_000)
	)
	hc := clocks{boot: 10_000_000, raw: 10_000_000, bootRate: rate(0), rawRate: rate(0)}
	gc := clocks{boot: 20_000_000, raw: 20_000_000, bootRate: rate(0), rawRate: rate(0)}
	h, g := NewHolder(cfg), NewGrantor(cfg, 1, gc.at(0))
	round(h, g, hc, gc, base, 10, 1)
	if h.Valid(grantor, hc.at(base+20)) {
		t.Fatal("a lease from a window's first grant")
	}
	hc.freeze(base+20, 0, stop)
	wake := base + 20 + stop
	id := core.RequestID(1)
	var pending bool
	var pID core.RequestID
	var pRaw core.Tick
	var pSup uint64
	var pAt core.Tick
	var formed core.Tick
	for real := wake; real < base+5_000_000; real += 10 {
		if pending && real >= pAt {
			pending = false
			h.OnGrant(grantor, Grant{ID: pID, Run: g.Run(), Raw: pRaw, Support: pSup}, hc.at(real))
			if h.Valid(grantor, hc.at(real)) {
				formed = real
				break
			}
		}
		if !pending && h.Due(grantor, hc.at(real)) {
			id++
			h.Ask(grantor, id, hc.at(real))
			sup, ok := g.Grant(core.NodeID{Node: 1}, 1, 1, gc.at(real+10))
			if ok {
				pending, pID, pRaw, pSup, pAt = true, id, gc.at(real+10).Raw, sup, real+20
			}
		}
	}
	if formed == 0 {
		t.Fatalf("no lease formed within %d µs after the suspend", base+5_000_000-wake)
	}
	if wait := formed - wake; wait > 3*cfg.RateGap {
		m, _ := h.Margin(grantor)
		t.Fatalf("the first lease formed %d µs after a %d µs hidden suspend, %d rate gaps, margin %d ppm", wait, stop, wait/cfg.RateGap, m)
	}
}

// A grantor restarts at real 0, both its clocks' rates as slow as CLOCK_BOOTTIME may be slewed, so its restart wait ends at 5.168 s, and refuses every ask before; a holder refused just before asks again a heartbeat later, 1.3 s on a clock slewed slow, and needs a second grant rate_gap on. It holds a lease within 6.6 s of the restart, at whatever moment it asks first.
func TestAHolderHasALeaseWithin6600msOfASlewedRestart(t *testing.T) {
	for _, hslew := range []int64{0, -226_000_000} {
		for first := core.Tick(0); first < 1_300_000; first += 50_000 {
			hc := clocks{boot: 5e9, raw: 7e9, bootRate: rate(hslew), rawRate: rate(0)}
			gc := clocks{boot: 11e9, raw: 13e9, bootRate: rate(-226_000_000), rawRate: rate(0)}
			h, g := NewHolder(cfg), NewGrantor(cfg, 1, gc.at(0))
			id := core.RequestID(0)
			real := first
			for ; !h.Valid(grantor, hc.at(real)); real += 1_000 {
				if real > 6_600_000 {
					t.Fatalf("holder slewed %d ppb, first ask at %d µs: no lease 6.6 s after the grantor restarted", hslew, first)
				}
				if h.Due(grantor, hc.at(real)) {
					id++
					round(h, g, hc, gc, real, 500, id)
				}
			}
		}
	}
}
