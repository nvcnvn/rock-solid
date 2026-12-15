package tcp

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Seeded sends, Reply or not, one Reply to both peers, some of them a recovery's image from the
// pool's reserve or its ordinary room, with the sender's pool filled and freed at random: each peer gets a's frames in order, byte-exact, none cut by a bad frame, and once all is
// sent and answered a holds no buffer and no held handle. A non-Reply buffer is freed as the driver
// contract allows: once its peer got it, or on that peer's PeerLost.
func TestHeldSendsInterleavedKeepOrderAndFreeEveryBuffer(t *testing.T) {
	sizes := []int{0, core.BlockSize, 7 * core.BlockSize, 16 * core.BlockSize, 50 * core.BlockSize}
	heldBufs, closes := 0, 0
	seeds.Run(t, 0, 40, func(seed uint64) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 7))
			const reserve = 512 << 10
			r := newRig(t, 3, 2<<20+reserve)
			a, peers := r.nodes[0], r.nodes[1:]
			a.pool.Reserve(reserve)
			for _, p := range peers {
				a.send(p.id, "hi", nil, true)
			}
			a.fire()
			r.step(20)
			type sent struct {
				name string
				data []byte
				buf  core.IOBuf
			}
			want := map[uint32][]sent{}
			pending := map[uint32][]sent{}
			var fills []core.IOBuf
			lostSeen := 0
			answer := func() {
				for _, p := range peers {
					names := map[string]bool{}
					for _, ev := range p.m.recvs {
						names[string(ev.Msg.Inline())] = true
					}
					pending[p.id.Node] = slices.DeleteFunc(pending[p.id.Node], func(s sent) bool {
						if names[s.name] {
							a.pool.Free(s.buf)
						}
						return names[s.name]
					})
				}
				for ; lostSeen < len(a.m.lost); lostSeen++ {
					n := a.m.lost[lostSeen].Node
					for _, s := range pending[n] {
						a.pool.Free(s.buf)
					}
					pending[n] = nil
				}
				for _, p := range peers {
					if l := link(p.d, a.id.Node); l.Why == trace.CloseBadFrame {
						t.Fatalf("seed %d: node %d closed a's link for a bad frame", seed, p.id.Node)
					}
				}
			}
			for i := range 150 {
				switch rng.IntN(7) {
				case 0, 1, 2:
					p := peers[rng.IntN(2)]
					n, reply, both, image := sizes[rng.IntN(len(sizes))], rng.IntN(2) == 0, rng.IntN(4) == 0, rng.IntN(3) == 0
					s := sent{name: fmt.Sprint("m", i), buf: core.NoBuf}
					if n > 0 {
						alloc := a.pool.Alloc
						if image && rng.IntN(2) == 0 {
							alloc = a.pool.AllocReserved
						}
						b, err := alloc(n)
						if err != nil {
							continue
						}
						s.data = make([]byte, n)
						for j := range s.data {
							s.data[j] = byte(rng.Uint32())
						}
						copy(a.pool.Bytes(b), s.data)
						s.buf = b
					}
					act := core.Action{Kind: core.ActNetSend, Peer: p.id, Reply: reply, Reserve: image}
					if err := act.Msg.SetInline([]byte(s.name)); err != nil {
						t.Fatal(err)
					}
					act.Msg.Buf = s.buf
					a.m.sends = append(a.m.sends, act)
					want[p.id.Node] = append(want[p.id.Node], s)
					if !reply && n > 0 {
						pending[p.id.Node] = append(pending[p.id.Node], s)
					}
					if reply && both {
						q := peers[0]
						if q == p {
							q = peers[1]
						}
						act.Peer = q.id
						a.m.sends = append(a.m.sends, act)
						want[q.id.Node] = append(want[q.id.Node], s)
					}
					a.fire()
				case 3:
					for range rng.IntN(300) {
						b, err := a.pool.Alloc(core.BlockSize)
						if err != nil {
							break
						}
						fills = append(fills, b)
					}
				case 4:
					rng.Shuffle(len(fills), func(i, j int) { fills[i], fills[j] = fills[j], fills[i] })
					k := rng.IntN(len(fills) + 1)
					release(a.pool, fills[:k])
					fills = fills[k:]
				case 5:
					r.retry()
				case 6:
					if rng.IntN(5) == 0 {
						r.s.Advance(r.s.Time() + holdLimit)
					}
					r.retry()
				}
				r.step(2)
				heldBufs = max(heldBufs, held(a.d))
				answer()
			}
			closes += len(a.m.lost)
			release(a.pool, fills)
			for range 50 {
				r.retry()
				answer()
			}
			for _, p := range peers {
				var got []string
				for _, ev := range p.m.recvs {
					got = append(got, string(ev.Msg.Inline()))
				}
				k, d := 0, 0
				for _, name := range got[1:] {
					for k < len(want[p.id.Node]) && want[p.id.Node][k].name != name {
						k++
					}
					if k == len(want[p.id.Node]) {
						t.Fatalf("seed %d: node %d got %q out of order or unsent: %q", seed, p.id.Node, name, got)
					}
					if w := want[p.id.Node][k]; w.data != nil {
						if !bytes.Equal(p.m.data[d], w.data) {
							t.Fatalf("seed %d: node %d's %s differs", seed, p.id.Node, name)
						}
						d++
					}
					k++
				}
				if len(got)-1 != len(want[p.id.Node]) && len(a.m.lost) == 0 {
					t.Fatalf("seed %d: node %d got %d of %d with no link lost", seed, p.id.Node, len(got)-1, len(want[p.id.Node]))
				}
			}
			if a.pool.Live() != 0 || held(a.d) != 0 {
				t.Fatalf("seed %d: a keeps %d buffers, holds %d, lost %v", seed, a.pool.Live(), held(a.d), a.m.lost)
			}
		})
	})
	t.Logf("at most %d buffers held at once; %d PeerLost", heldBufs, closes)
	if seeds.Default() && heldBufs < 2 {
		t.Fatalf("no seed held two buffers at once")
	}
}

// held is the pool buffers d's connections wait to send.
func held(d *Driver) int {
	n := 0
	for _, c := range d.conns {
		n += len(c.bufs)
	}
	return n
}
