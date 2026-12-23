package core

import (
	"testing"
)

// The share's count is the bytes of the live buffers AllocShare handed out, through every way a buffer ends or
// changes: freed, shrunk, kept past its free and released, quarantined.
func TestTheShareCountsWhatItsBuffersHold(t *testing.T) {
	type held struct {
		b                  IOBuf
		run, kept          int
		share, freed, quar bool
	}
	for seed := range uint64(300) {
		r := NewRand(950000 + seed)
		p := NewPool([][]byte{make([]byte, 64*BlockSize), make([]byte, 64*BlockSize)}, 0)
		p.ReserveCleaning(8*BlockSize, 8*BlockSize)
		var live []held
		want := func() int {
			n := 0
			for _, h := range live {
				if h.share {
					n += h.run * BlockSize
				}
			}
			return n
		}
		drop := func(i int) { live[i] = live[len(live)-1]; live = live[:len(live)-1] }
		for step := 0; step < 2000 || len(live) > 0; step++ {
			if step < 2000 && r.Chance(1, 2) {
				n, share := int(r.Below(12))+1, false
				var b IOBuf
				var err error
				switch r.Below(4) {
				case 0:
					b, err = p.Alloc(n * BlockSize)
				case 1:
					b, err = p.AllocReserved(n * BlockSize)
				case 2:
					b, err = p.AllocCleaning(n * BlockSize)
				default:
					most := int(r.Below(64)) * BlockSize
					before := want()
					b, err = p.AllocShare(n*BlockSize, most)
					if share = true; err == nil && before >= most {
						t.Fatalf("seed %d: %d bytes held of a share of %d and one more is handed out", seed, before, most)
					}
				}
				if err == nil {
					live = append(live, held{b: b, run: n, share: share})
				}
			} else if len(live) > 0 {
				i := int(r.Below(uint64(len(live))))
				h := &live[i]
				switch op := r.Below(8); {
				case op == 0 && !h.freed && step < 2000:
					p.Keep(h.b)
					h.kept++
				case op == 1 && !h.freed && h.kept == 0:
					n := int(r.Below(uint64(h.run))) + 1
					p.Shrink(h.b, n*BlockSize)
					if !h.quar {
						h.run = n
					}
				case op == 2 && !h.freed && r.Chance(1, 20):
					p.Quarantine(h.b)
					h.quar = true
				case h.kept > 0:
					p.Release(h.b)
					if h.kept--; h.kept == 0 && h.freed {
						drop(i)
					}
				case !h.freed:
					p.Free(h.b)
					drop(i)
				}
				if op := r.Below(4); op == 0 && i < len(live) && live[i].kept > 0 && !live[i].freed {
					p.Free(live[i].b)
					live[i].freed = true
				}
			}
			if got := p.shared; got != want() {
				t.Fatalf("seed %d step %d: the share counts %d bytes and its buffers hold %d", seed, step, got, want())
			}
		}
		if p.shared != 0 || p.Live() != 0 {
			t.Fatalf("seed %d: at rest the share counts %d bytes, %d buffers live", seed, p.shared, p.Live())
		}
	}
}
