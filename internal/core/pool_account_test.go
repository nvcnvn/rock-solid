package core

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The bytes AllocFor counts as writes' are those a plain model holds, over random allocations of every use, shrinks, splits, keeps, releases, frees
// and quarantines, and a use is refused exactly when they leave less than is kept from it.
func TestTheWritesAccountMatchesAPlainModel(t *testing.T) {
	seeds.Run(t, 1, 20, func(seed uint64) {
		type buf struct {
			b                  IOBuf
			blocks, kept       int
			write, freed, held bool
		}
		r := NewRand(seed)
		mem := [][]byte{make([]byte, 40*BlockSize), make([]byte, 30*BlockSize)}
		p := NewPool(mem, 0)
		p.ReserveCleaning(3*BlockSize, 2*BlockSize)
		size := p.Size() / BlockSize
		keepW := int(r.Below(30))
		keepC := int(r.Below(uint64(keepW + 1)))
		p.KeepFree(keepW*BlockSize, keepC*BlockSize)
		var live []*buf
		drop := func(i int) { live = append(live[:i], live[i+1:]...) }
		for step := range 2000 {
			writes := 0
			for _, x := range live {
				if x.write {
					writes += x.blocks
				}
			}
			if p.writes != writes*BlockSize {
				t.Fatalf("seed %d step %d: the pool counts %d bytes of writes, the model %d blocks", seed, step, p.writes, writes)
			}
			if len(live) == 0 || r.Chance(2, 5) {
				n, u := 1+int(r.Below(6)), BufUse(r.Below(uint64(useEnd)))
				if r.Chance(1, 10) {
					if b, err := p.AllocReserved(n * BlockSize); err == nil {
						live = append(live, &buf{b: b, blocks: n})
					}
					continue
				}
				b, err := p.AllocFor(n*BlockSize-int(r.Below(BlockSize)), u)
				want, keep := n, 0
				switch u {
				case UseWrite:
					want, keep = 2*n, keepW
				case UseWork:
					keep = keepW
				case UseCopy:
					keep = keepC
				}
				full := (*PoolExhaustedError)(nil)
				if kept := errors.As(err, &full) && full.Kept; kept != (keep > 0 && writes+want > size-keep) {
					t.Fatalf("seed %d step %d: use %d of %d blocks beside %d of %d, %d kept: %v", seed, step, u, n, writes, size, keep, err)
				}
				if err == nil {
					live = append(live, &buf{b: b, blocks: n, write: u != UseAny})
				}
				continue
			}
			i := int(r.Below(uint64(len(live))))
			x := live[i]
			switch r.Below(6) {
			case 0:
				if x.kept == 0 {
					n := 1 + int(r.Below(uint64(x.blocks)))
					p.Shrink(x.b, n*BlockSize)
					if !x.held {
						x.blocks = n
					}
				}
			case 1:
				if !x.freed {
					p.Keep(x.b)
					x.kept++
				}
			case 2:
				if x.kept > 0 {
					p.Release(x.b)
					if x.kept--; x.kept == 0 && x.freed {
						drop(i)
					}
				}
			case 3:
				if x.kept == 0 && x.blocks > 1 {
					n := 1 + int(r.Below(uint64(x.blocks-1)))
					live = append(live, &buf{b: p.Split(x.b, n*BlockSize), blocks: x.blocks - n, write: x.write, held: x.held})
					x.blocks = n
				}
			case 4:
				if r.Chance(1, 60) {
					p.Quarantine(x.b)
					x.held = true
				}
			default:
				if !x.freed {
					p.Free(x.b)
					if x.freed = true; x.kept == 0 {
						drop(i)
					}
				}
			}
		}
	})
}
