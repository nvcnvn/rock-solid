package meta

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// lateMount is a mount that held a grant when the leader failed, on a pool at whose limit the leader counts it: its real SessionClient and GrantClient
// heartbeat for 300 s, each heartbeat taking half of trip() and its answer the other half, one message in lose lost (0 for
// none). While it holds its lease it writes a changing number of blocks every 50 ms, as a mount without one serves no write.
// It returns how long the new leader counted it as not heard from, and how long it held its lease; a fence ends the run.
func lateMount(t *testing.T, seed uint64, trip func(*rand.Rand) core.Tick, lose int) (unheard, leased core.Tick) {
	const step = core.Tick(50_000)
	rng := rand.New(rand.NewPCG(seed, 508))
	r := newGrantRun(t, mib(4096), 0, 90, 1, mib(3500))
	sc := NewSessionClient(ClientLease, 0, 1<<32, core.NewRand(seed+1))
	start, _ := sc.Starting()
	sc.Started(start, r.sess[0].id)
	type msg struct {
		at   core.Tick
		beat *SessionBeat
		ans  *SessionAnswer
	}
	var gc GrantClient
	var msgs []msg
	leader := core.NodeID{Node: 1}
	real, realLose := trip, lose
	trip, lose = func(*rand.Rand) core.Tick { return 100_000 }, 0
	from := r.now
	fail := from + 20*sec
	for r.now < fail+300*sec {
		if r.now == fail {
			if g, _, _ := gc.Granted(1); g == 0 {
				t.Fatal("the mount held no grant of the old leader")
			}
			msgs = nil
			r.failover()
			r.hearAll()
			r.opened()
			leader, trip, lose = core.NodeID{Node: 2}, real, realLose
			unheard, leased = 0, 0
		}
		r.tick(step)
		if (r.now-from)%sec == 0 {
			r.fills()
		}
		due := msgs
		msgs = nil
		for _, m := range due {
			switch {
			case m.at > r.now:
				msgs = append(msgs, m)
			case m.beat != nil:
				a := &SessionAnswer{}
				if !r.ctl.Renew(r.at(), true, m.beat, a) {
					continue
				}
				if a.Status != SessionRenewed {
					return unheard, leased
				}
				if lose == 0 || rng.IntN(lose) != 0 {
					msgs = append(msgs, msg{at: r.now + trip(rng)/2, ans: a})
				}
			default:
				gc.Answer(m.ans)
				sc.Answer(leader, 1, m.ans, r.at())
			}
		}
		now := lease.Time{Boot: r.now, Raw: r.raw}
		if sc.Leased(now) {
			leased += step
			gc.Wrote(1, rng.Uint64N(200), r.now)
		}
		var b SessionBeat
		if sc.Beat(leader, now, &b) {
			gc.Beat(&b)
			if lose == 0 || rng.IntN(lose) != 0 {
				msgs = append(msgs, msg{at: r.now + trip(rng)/2, beat: &b})
			}
		}
		for r.settle(r.inputs()) {
		}
		if n, _ := r.ctl.Unheard(1); n > 0 {
			unheard += step
		}
	}
	return unheard, leased
}

// A mount whose answers all take longer than a heartbeat is no endless wait: it takes only the answer to its last heartbeat,
// so it soon holds no lease, serves no write, asks for the same grant each time and echoes it. One that keeps its lease has an
// answer in time now and then, and echoes that one.
func TestReview508ALateMountIsHeardFrom(t *testing.T) {
	fixed := func(d core.Tick) func(*rand.Rand) core.Tick { return func(*rand.Rand) core.Tick { return d } }
	oneIn := func(n int, late core.Tick) func(*rand.Rand) core.Tick {
		return func(rng *rand.Rand) core.Tick {
			if rng.IntN(n) == 0 {
				return 100_000
			}
			return late
		}
	}
	for _, x := range []struct {
		name string
		trip func(*rand.Rand) core.Tick
		lose int
	}{
		{"0.1 s", fixed(100_000), 0}, {"0.9 s", fixed(900_000), 0}, {"1.2 s", fixed(1_200_000), 0}, {"2.5 s", fixed(2_500_000), 0}, {"4 s", fixed(4 * sec), 0}, {"8 s", fixed(8 * sec), 0},
		{"0.1 s one time in 3, else 2.5 s", oneIn(3, 2_500_000), 0}, {"0.1 s one time in 6, else 4 s", oneIn(6, 4*sec), 0}, {"0.1 s one time in 12, else 4 s", oneIn(12, 4*sec), 0},
		{"0.1 s, half of all messages lost", fixed(100_000), 2}, {"0.9 s, half of all messages lost", fixed(900_000), 2},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			var worst, least, most core.Tick
			least = 300 * sec
			for seed := range uint64(8) {
				u, l := lateMount(t, seed, x.trip, x.lose)
				worst, least, most = max(worst, u), min(least, l), max(most, l)
			}
			t.Logf("answers after %-36s not heard from for at most %6.2f s of 300; its lease held for %d to %d s", x.name+":", float64(worst)/1e6, least/sec, most/sec)
			if worst > 60*sec {
				t.Errorf("answers after %s: the leader counted the mount as not heard from for %d s", x.name, worst/sec)
			}
		})
	}
}

// A mount died with the old leader, and a storage node that stays up never reports the session table that fences it: how
// long the pool's writes wait.
func TestReview508AFenceNobodyAcknowledges(t *testing.T) {
	r := newGrantRun(t, mib(4096), 0, 90, 2, mib(3500))
	r.rounds(3, []uint64{mib(10), mib(10)}, []uint64{0, 0})
	r.failover()
	r.hearAll()
	r.opened()
	for r.settle(r.inputs()) {
	}
	g, fencedAt := uint64(0), core.Tick(0)
	from := r.now
	for r.now < from+600*sec {
		r.tick(sec)
		g = r.beat(0, PoolBeat{Ask: mib(10), Held: g})
		r.fills()
		if fencedAt == 0 && r.fenced(r.sess[1].id) {
			fencedAt = r.now
		}
	}
	n, blocks := r.ctl.Unheard(1)
	t.Logf("fenced %d s after the failover; 600 s after it %d mounts not heard from hold back %d MiB, writes wait: %v", (fencedAt-from)/sec, n, blocks*core.BlockSize>>20, r.ctl.WritesWait(1))
}

// The leader changes every few seconds under a mount that answers at once: how much of the time the pool's writes wait.
func TestReview508LeadersThatChange(t *testing.T) {
	for every := core.Tick(1); every <= 8; every++ {
		r := newGrantRun(t, mib(4096), 0, 90, 1, mib(3500))
		g := r.rounds(3, []uint64{mib(10)}, []uint64{0})[0]
		unheard, run, longest, notReady := 0, 0, 0, 0
		for n := range 120 {
			if core.Tick(n)%every == 0 {
				r.failover()
				r.hearAll()
				r.opened()
				for r.settle(r.inputs()) {
				}
			}
			r.tick(sec)
			if a, ok := r.send(0, PoolBeat{Ask: mib(10), Held: g}); ok {
				g = a
			}
			r.fills()
			m, _ := r.ctl.Unheard(1)
			if _, _, ok := r.ctl.Capacity(1); m > 0 && !ok {
				notReady++
			}
			if run++; m == 0 {
				run = 0
			} else {
				unheard++
			}
			longest = max(longest, run)
		}
		t.Logf("a new leader every %d s: a mount not heard from in %3d of 120 s, %d s on end; in %d of them the pool's figures are not ready, so writes_wait is false", every, unheard, longest, notReady)
	}
}

// Once a mount echoed a grant of this leader nothing it is counted at stands for an earlier one's, though the count is above
// its last grant and the one it says it holds: an answer that raised its grant was lost, and the next lowered it. What a mount
// not heard from says it buffers is known too. No test of the change fails with either rule taken out of Control.assumed.
func TestReview508WhatAMountSaidIsNotUnheard(t *testing.T) {
	r := newGrantRun(t, mib(4096), 0, 90, 2, mib(1024))
	r.rounds(3, []uint64{mib(20), mib(20)}, []uint64{0, 0})
	r.failover()
	r.hearAll()
	r.opened()
	r.tick(FillCover)
	r.fills()
	r.tick(FillCover)
	r.fills()
	unheard := func(when string, mounts int, want uint64) {
		t.Helper()
		if n, blocks := r.ctl.Unheard(1); n != mounts || blocks != want {
			t.Errorf("%s: %d mounts not heard from hold back %d blocks, want %d and %d", when, n, blocks, mounts, want)
		}
	}
	r.beat(1, PoolBeat{Buffered: mib(30), Held: mib(20)})
	unheard("one mount's first heartbeat, 30 MiB buffered", 2, 2*WritebackBuffer-mib(30))
	r.beat(1, PoolBeat{Held: r.beat(1, PoolBeat{})})
	var g uint64
	for range 3 {
		g = r.beat(0, PoolBeat{Ask: mib(10), Held: g})
	}
	unheard("both echoed", 0, 0)
	if up := r.beat(0, PoolBeat{Ask: mib(20), Held: g}); up <= g {
		t.Fatalf("no raise: %d to %d", g, up)
	}
	r.beat(0, PoolBeat{Ask: mib(5), Held: g})
	unheard("a raise lost, then a cut", 0, 0)
}
