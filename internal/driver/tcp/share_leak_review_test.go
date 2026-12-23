package tcp

import (
	"math/rand/v2"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Review of #362: peers send b writes, copies and other messages, whole, cut off in mid-frame, with a broken checksum, or stopped inside
// one, while b frees what it took late, cut shorter, or while a send still keeps it, and drops links of its own. After thousands of these
// nothing is left in the share or the pool.
func TestReviewTheShareComesBackAfterMixedFailures(t *testing.T) {
	const size, rounds = 1 << 20, 6000
	closed := map[trace.Close]int{}
	taken := 0
	for seed := range uint64(4) {
		rng := rand.New(rand.NewPCG(seed, 362))
		r := newRig(t, 5, size)
		b := r.nodes[0]
		b.d.cfg.Share = shareOf(size)
		b.m.keep = true
		peers := r.nodes[1:]
		full := 0
		free := func(all bool) {
			for i := 0; i < len(b.m.recvs); {
				buf := b.m.recvs[i].Msg.Buf
				if !all && rng.IntN(3) > 0 {
					i++
					continue
				}
				if buf != core.NoBuf {
					taken++
					switch rng.IntN(4) {
					case 0:
						b.pool.Shrink(buf, core.BlockSize)
						b.pool.Free(buf)
					case 1:
						b.pool.Keep(buf)
						b.pool.Free(buf)
						b.pool.Release(buf)
					default:
						b.pool.Free(buf)
					}
				}
				b.m.recvs = slices.Delete(b.m.recvs, i, i+1)
			}
		}
		for range rounds {
			a := peers[rng.IntN(len(peers))]
			at := slices.IndexFunc(a.d.conns, func(c conn) bool { return c.open && c.dialed })
			switch k := rng.IntN(20); {
			case at < 0 || k < 11:
				if a.pool.Available() > size/2 {
					a.send(b.id, []string{"W", "W", "R", "T"}[rng.IntN(4)], make([]byte, 1+rng.IntN(100<<10)), true)
					a.fire()
				}
			case k < 14:
				data := make([]byte, 1+rng.IntN(64<<10))
				f := make([]byte, frameLen(1, len(data)))
				putFrame(f, kindMsg, []byte("W"), data)
				switch rng.IntN(3) {
				case 0:
					f = f[:rng.IntN(len(f))]
				case 1:
					f[len(f)-1] ^= 1
				}
				_, _ = unix.Write(a.d.conns[at].fd, f)
				if rng.IntN(2) == 0 {
					a.d.fail(a.d.conns[at].id, trace.CloseReset)
				}
			case k < 15:
				if i := rng.IntN(len(b.d.conns)); b.d.conns[i].open && b.d.conns[i].peer >= 0 {
					b.d.fail(b.d.conns[i].id, trace.CloseReset)
				}
			case k < 16:
				r.s.Advance(r.s.Time() + holdLimit/4)
			default:
				free(false)
			}
			r.s.Advance(r.s.Time() + holdRetry)
			r.step(1)
			if b.pool.Shared() >= size/8 {
				full++
			}
			for _, a := range peers {
				closed[link(b.d, a.id.Node).Why]++
				a.m.lost = nil
			}
			b.m.lost = nil
		}
		for range 3000 {
			free(true)
			r.s.Advance(r.s.Time() + holdRetry)
			r.step(1)
		}
		free(true)
		if full < rounds/20 {
			t.Errorf("seed %d: the share was full in %d of %d rounds", seed, full, rounds)
		}
		if b.pool.Shared() != 0 || b.pool.Live() != 0 {
			t.Errorf("seed %d: %d bytes left in the share, %d buffers in the pool", seed, b.pool.Shared(), b.pool.Live())
		}
	}
	t.Logf("%d messages with data taken; newest close by rounds seen %v", taken, closed)
}
