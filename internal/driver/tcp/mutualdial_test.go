package tcp

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Two loops dial each other at any time, pass in any order and break connections at any time: what each
// receives comes in the order it was sent, and once the breaks stop both hear each other within a few
// backoffs, so neither waits for the other's hello for ever.
func TestLoopsThatDialEachOtherAtAnyTimeKeepOrderAndHearEachOther(t *testing.T) {
	seeds.Run(t, 0, 300, func(seed uint64) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 11))
			r := newRig(t, 2, 1<<20)
			sent := [2]int{}
			send := func(i int) {
				sent[i]++
				r.nodes[i].send(r.nodes[1-i].id, strconv.Itoa(sent[i]), nil, true)
				r.nodes[i].fire()
			}
			for range 300 {
				i := rng.IntN(2)
				nd := r.nodes[i]
				switch k := rng.IntN(40); {
				case k < 10:
					send(i)
				case k == 10:
					nd.dropAll()
				case k == 11:
					r.s.Advance(r.s.Time() + maxBackoff)
				default:
					nd.l.Pass()
				}
			}
			heard := func(i int) bool {
				n := len(r.nodes[1-i].m.recvs)
				return n > 0 && string(r.nodes[1-i].m.recvs[n-1].Msg.Inline()) == strconv.Itoa(sent[i])
			}
			for round := 0; !heard(0) || !heard(1); round++ {
				if round == 10 {
					t.Fatalf("after 10 backoffs: the last sent are %v, heard %v and %v; links %d and %d", sent, heard(0), heard(1), r.nodes[0].links(), r.nodes[1].links())
				}
				r.s.Advance(r.s.Time() + 2*maxBackoff)
				r.step(10)
				send(0)
				send(1)
				r.step(20)
			}
			for i, nd := range r.nodes {
				last := 0
				for _, ev := range nd.m.recvs {
					n, err := strconv.Atoi(string(ev.Msg.Inline()))
					if err != nil || n <= last {
						t.Fatalf("loop %d received %d after %d", i, n, last)
					}
					last = n
				}
			}
		})
	})
}
