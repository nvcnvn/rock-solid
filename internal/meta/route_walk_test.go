package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// [property] Reads and Txns fly while three nodes take the lead in turn, each link in order but as slow as
// 1.5 s: once one leader stays, every one settles. A copy sent to the leader of a term is never refused in
// an older one, so the Read a router sends again on such a refusal cannot go round.
func TestEveryReadAndTxnSettlesOnceOneLeaderStays(t *testing.T) {
	type msg struct {
		at        core.Tick
		from, to  uint32
		token     uint64
		read, led bool
		err       error
		term      uint64 // led's, or the term the router knew the node to lead as it sent this copy
	}
	const router = 3
	seeds.Run(t, 1, 2000, func(seed uint64) {
		rng := core.NewRand(seed)
		m := oneShard(0)
		r, err := NewRouter(&m, 1)
		if err != nil {
			t.Fatal(err)
		}
		var (
			ctx   = core.Context{Now: 1}
			out   RouterOutput
			net   []msg
			timer core.Tick
			last  [4][4]core.Tick
		)
		terms, knows := [3]uint64{1, 1, 1}, [3]uint32{0, router, router} // router: knows of no leader
		term, leader, token := uint64(1), uint32(0), uint64(0)
		settled := 0
		post := func(x msg) {
			x.at = ctx.Now + 200 + core.Tick(rng.Below(3000))
			if rng.Chance(1, 4) {
				x.at += core.Tick(rng.Below(1_500_000))
			}
			x.at = max(x.at, last[x.from][x.to]+1)
			last[x.from][x.to] = x.at
			net = append(net, x)
		}
		flush := func() {
			for _, s := range out.Sends {
				x := msg{from: router, to: s.Node, token: s.Token, read: s.Read != nil}
				if c := r.route(s.Group); c.known && c.node == s.Node {
					x.term = c.term
				}
				post(x)
			}
			for _, a := range out.Actions {
				timer = a.At
			}
			settled += len(out.Reads) + len(out.Answers)
			out.Reset()
		}
		for ; ctx.Now < 30_000_000; ctx.Now += 1000 + core.Tick(rng.Below(20_000)) {
			if ctx.Now < 10_000_000 && rng.Chance(1, 60) {
				term, leader = term+1, uint32(rng.Below(3))
				terms[leader], knows[leader] = term, leader
				post(msg{from: leader, to: router, led: true, term: term})
			}
			if ctx.Now < 10_000_000 && rng.Chance(1, 4) {
				token++
				if rng.Chance(2, 3) {
					err = r.Read(&ctx, &Read{Start: attr(1, 2, 1), Limit: 1}, token, &out)
				} else {
					err = r.Txn(&ctx, &Txn{Ops: []Op{Put(attr(1, 2, 1), nil)}}, token, &out)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if rng.Chance(1, 5) {
				n := rng.Below(3)
				terms[n], knows[n] = term, leader
			}
			if timer != 0 && ctx.Now >= timer {
				timer = 0
				r.OnEvent(&ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, &out)
			}
			flush()
			for i := 0; i < len(net); i++ {
				x := net[i]
				if x.at > ctx.Now {
					continue
				}
				net = append(net[:i], net[i+1:]...)
				i--
				switch {
				case x.to != router:
					if k := knows[x.to]; k != x.to {
						nl := NotLeader{Group: dataGroup, Term: terms[x.to]}
						if k != router {
							nl.Leader, nl.Node = uint64(k)+1, k
						}
						if x.err = nl; nl.Term < x.term {
							t.Fatalf("seed %d: node %d, sent a copy as leader of term %d, refused it in term %d", seed, x.to, x.term, nl.Term)
						}
					} else if x.read && rng.Chance(1, 10) {
						x.err = ErrBehind
					}
					x.from, x.to = x.to, router
					post(x)
				case x.led:
					r.Led(&ctx, dataGroup, x.term, x.from, &out)
				case x.read:
					r.ReadAnswer(&ctx, &ReadAnswer{Token: x.token, Err: x.err}, &out)
				default:
					r.Answer(&ctx, &Answer{Token: x.token, Err: x.err}, &out)
				}
				flush()
			}
		}
		if settled != int(token) {
			t.Fatalf("seed %d: %d of %d Reads and Txns settled, left: %+v", seed, settled, token, r.flights)
		}
	})
}
