package core

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// TestPoolIsFirstFit checks the pool's slots against a plain first-fit scan over the same
// allocations, shrinks, splits and frees, with buffers that never cross a region, only AllocReserved's
// reaching the recovery reserve, which it tries first, only AllocCleaning's the cleaning reserve past it, which it tries last, and none crossing either's edge, and quarantined buffers whose blocks stay taken, a shrink leaving them
// whole; and its use, inside the reserve and out, as facts report it and as Alloc can reach it.
func TestPoolIsFirstFit(t *testing.T) {
	seeds.Run(t, 1, 50, func(seed uint64) {
		r := NewRand(seed)
		const perRegion, regions = 8, 3
		mem := make([][]byte, regions)
		for i := range mem {
			mem[i] = make([]byte, perRegion*BlockSize)
		}
		mem[regions-1] = mem[regions-1][:5*BlockSize]
		p := NewPool(mem, 0)
		const reserved, cleaning = 4, 2
		p.ReserveCleaning((reserved-cleaning)*BlockSize-1, cleaning*BlockSize-1)
		taken := make([]bool, len(p.blocks))
		var live []IOBuf
		held := map[IOBuf]bool{}
		refused, refusedReserved := 0, false
		for step := range 400 {
			largest, run, used := 0, 0, 0
			for s, x := range taken[:len(taken)-reserved] {
				if s%perRegion == 0 {
					run = 0
				}
				if run++; x {
					used, run = used+1, 0
				}
				largest = max(largest, run)
			}
			outside, inside := used, 0
			for _, x := range taken[len(taken)-reserved:] {
				if x {
					inside++
				}
			}
			used += inside
			if u := p.Use(); u.Live != len(live) || u.LargestFree != largest*BlockSize || u.Refused != refused || u.Used != used*BlockSize || u.Bytes != len(taken)*BlockSize ||
				u.Reserve != reserved*BlockSize || u.ReserveUsed != inside*BlockSize || u.RefusedReserved != refusedReserved {
				t.Fatalf("step %d: use %+v; %d live, largest free run %d blocks, %d refused, the last reserved %v, %d blocks used, %d in the reserve", step, u, len(live), largest, refused, refusedReserved, used, inside)
			}
			if p.Used() != outside*BlockSize || p.Available() != (len(taken)-reserved-outside)*BlockSize {
				t.Fatalf("step %d: used %d, available %d; %d of %d blocks outside the reserve used", step, p.Used(), p.Available(), outside, len(taken)-reserved)
			}
			if len(live) > 0 && r.Chance(1, 8) {
				b := live[r.Below(uint64(len(live)))]
				if r.Chance(1, 10) {
					p.Quarantine(b)
					held[b] = true
				}
				run := int(p.blocks[b.Slot].run)
				if run > 1 && r.Chance(1, 2) {
					at := 1 + int(r.Below(uint64(run-1)))
					rest := p.Split(b, at*BlockSize)
					if int(rest.Slot) != int(b.Slot)+at || !p.Valid(b) || !p.Valid(rest) {
						t.Fatalf("step %d: slot %d split after %d blocks gives slot %d", step, b.Slot, at, rest.Slot)
					}
					live, held[rest] = append(live, rest), held[b]
					continue
				}
				keep := 1 + int(r.Below(uint64(run)))
				p.Shrink(b, keep*BlockSize-int(r.Below(BlockSize)))
				for j := keep; j < run && !held[b]; j++ {
					taken[int(b.Slot)+j] = false
				}
				continue
			}
			if len(live) > 0 && r.Chance(1, 2) {
				i := int(r.Below(uint64(len(live))))
				b := live[i]
				if held[b] || r.Chance(1, 40) {
					p.Quarantine(b)
				} else {
					for j := range p.blocks[b.Slot].run {
						taken[b.Slot+j] = false
					}
				}
				p.Free(b)
				if p.Valid(b) {
					t.Fatalf("step %d: slot %d still valid once freed", step, b.Slot)
				}
				live = append(live[:i], live[i+1:]...)
				continue
			}
			want, edge := 1+int(r.Below(4)), len(taken)-reserved
			firstFit := func(from, end int) int {
				for s := from; s+want <= end; s++ {
					ok := s/perRegion == (s+want-1)/perRegion
					for j := s; j < s+want && ok; j++ {
						ok = !taken[j]
					}
					if ok {
						return s
					}
				}
				return -1
			}
			alloc, reserve, expect, kept := p.Alloc, false, -1, len(taken)-cleaning
			if r.Chance(1, 4) {
				alloc, reserve, expect = p.AllocReserved, true, firstFit(edge, kept)
			}
			if expect < 0 {
				expect = firstFit(0, edge)
			}
			if !reserve && r.Chance(1, 4) {
				if alloc = p.AllocCleaning; expect < 0 {
					expect = firstFit(kept, len(taken))
				}
			}
			b, err := alloc(want * BlockSize)
			if expect < 0 {
				if err == nil {
					t.Fatalf("step %d: allocated slot %d where first fit finds no run of %d", step, b.Slot, want)
				}
				free := len(taken) - reserved - outside
				if reserve {
					free = 0
					for _, x := range taken[:kept] {
						if !x {
							free++
						}
					}
				}
				var full *PoolExhaustedError
				if !errors.As(err, &full) || full.Available != free*BlockSize {
					t.Fatalf("step %d: %v, with %d blocks free to it", step, err, free)
				}
				refused, refusedReserved = refused+1, reserve
				continue
			}
			if err != nil || int(b.Slot) != expect || p.Reserved(b) != (expect >= edge) {
				t.Fatalf("step %d: run of %d at slot %d (%v), first fit says %d; in the reserve %v", step, want, b.Slot, err, expect, err == nil && p.Reserved(b))
			}
			for j := expect; j < expect+want; j++ {
				taken[j] = true
			}
			live = append(live, b)
		}
	})
}

func TestNewPoolRefusesRegionsItCannotAddress(t *testing.T) {
	block := func(n int) []byte { return make([]byte, n*BlockSize) }
	for _, c := range []struct {
		name    string
		regions [][]byte
		want    string
	}{
		{"a region under a block", [][]byte{block(2), make([]byte, BlockSize-1)}, "under a block"},
		{"a last region larger than the first", [][]byte{block(2), block(3)}, "more than region 0's"},
		{"a short region before the last", [][]byte{block(2), block(1), block(2)}, "follows a short region"},
	} {
		func() {
			defer func() {
				if msg, _ := recover().(string); !strings.Contains(msg, c.want) {
					t.Errorf("%s: panic %q, want %q", c.name, msg, c.want)
				}
			}()
			NewPool(c.regions, 0)
		}()
	}
}

// Writes hold no more than what is kept from each use leaves them, whatever reads hold beside: clients' writes leave copies room, and both leave
// reads some. A client's write is taken in only with room for its work, and what is kept is of the pool outside its reserve.
func TestAllocForLeavesWhatIsKeptFromEachUse(t *testing.T) {
	const blocks = 32
	p := NewPool([][]byte{make([]byte, (blocks+4)*BlockSize)}, 0)
	p.Reserve(4 * BlockSize)
	p.KeepFree(8*BlockSize, 4*BlockSize)
	if _, err := p.Alloc(2 * BlockSize); err != nil {
		t.Fatal(err)
	}
	fill := func(n int, u BufUse, want int) {
		t.Helper()
		for err := error(nil); err == nil; {
			_, err = p.AllocFor(n*BlockSize, u)
		}
		if held := p.Used()/BlockSize - 2; held != want {
			t.Fatalf("filled for use %d, writes hold %d blocks of %d, want %d", u, held, blocks, want)
		}
	}
	fill(3, UseWrite, blocks-8-3)
	fill(1, UseWork, blocks-8)
	fill(2, UseCopy, blocks-4)
	fill(1, UseWork, blocks-4)
	if p.Use().Refused != 0 {
		t.Fatal("a refusal for what is kept counts as a pool that ran dry")
	}
	if _, err := p.Alloc(BlockSize); err != nil {
		t.Fatalf("a read finds no buffer beside the writes: %v", err)
	}
}

func TestAWritesBufferCountsUntilItsLastHolderLetsGo(t *testing.T) {
	p := NewPool([][]byte{make([]byte, 8*BlockSize)}, 0)
	p.KeepFree(4*BlockSize, 4*BlockSize)
	b, err := p.AllocFor(4*BlockSize, UseCopy)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		if _, err := p.AllocFor(2*BlockSize, UseCopy); !errors.Is(err, ErrPoolExhausted) {
			t.Fatalf("%s: %v", when, err)
		}
	}
	refused("held whole")
	p.Shrink(b, 3*BlockSize)
	refused("shrunk by a block")
	p.Keep(b)
	p.Free(b)
	refused("freed while kept")
	p.Release(b)
	if _, err := p.AllocFor(4*BlockSize, UseCopy); err != nil {
		t.Fatal(err)
	}
}

func TestAskingForWhatIsKeptAllocatesNothing(t *testing.T) {
	p := NewPool([][]byte{make([]byte, 4*BlockSize)}, 0)
	p.KeepFree(4*BlockSize, 0)
	if n := testing.AllocsPerRun(100, func() { _, _ = p.AllocFor(1, UseWrite) }); n != 0 {
		t.Fatalf("%v allocations each time", n)
	}
}

// A pool over memory another used takes each buffer that one had out at its place, with its bytes, once: not again, not
// one that overlaps it, crosses a region or reaches the reserve. What it took is never handed out until freed.
func TestAPoolTakesABufferAtItsPlaceOnce(t *testing.T) {
	const perRegion = 32
	seeds.Run(t, 1, 50, func(seed uint64) {
		r := NewRand(seed)
		mem := [][]byte{make([]byte, perRegion*BlockSize), make([]byte, perRegion*BlockSize)}
		before := NewPool(mem, 0)
		var out []IOBuf
		for {
			b, err := before.Alloc(1 + int(r.Below(6*BlockSize)))
			if err != nil {
				break
			}
			before.Bytes(b)[0] = byte(b.Slot + 1)
			out = append(out, b)
		}
		for i := 0; i < len(out); i++ {
			if r.Chance(1, 3) {
				before.Free(out[i])
				out = append(out[:i], out[i+1:]...)
			}
		}
		p := NewPool(mem, 0)
		p.Reserve(BlockSize)
		taken := map[uint32]IOBuf{}
		at := make([]uint32, 2*perRegion)
		for len(out) > 0 {
			i := r.Below(uint64(len(out)))
			b := out[i]
			out = append(out[:i], out[i+1:]...)
			n := len(before.Bytes(b))
			got, ok := p.AllocAt(b.Slot, n-int(r.Below(BlockSize)))
			if inReserve := int(b.Slot)+n/BlockSize == 2*perRegion; ok == inReserve {
				t.Fatalf("seed %d: the buffer at %d of %d blocks: taken %t", seed, b.Slot, n/BlockSize, ok)
			} else if inReserve {
				continue
			}
			if got.Slot != b.Slot || len(p.Bytes(got)) != n || p.Bytes(got)[0] != byte(b.Slot+1) {
				t.Fatalf("seed %d: the buffer at %d came back at %d with byte %d", seed, b.Slot, got.Slot, p.Bytes(got)[0])
			}
			taken[b.Slot] = got
			for j := range n / BlockSize {
				at[int(b.Slot)+j] = b.Slot + 1
			}
		}
		used := func() (n int) {
			for _, x := range at {
				if x != 0 {
					n += BlockSize
				}
			}
			return n
		}
		for slot := range uint32(2*perRegion + 2) {
			for run := range 7 {
				free := run > 0 && int(slot)+run < 2*perRegion && int(slot)/perRegion == (int(slot)+run-1)/perRegion
				for j := range run {
					free = free && at[int(slot)+j] == 0
				}
				got, ok := p.AllocAt(slot, run*BlockSize)
				if ok != free {
					t.Fatalf("seed %d: %d blocks at %d: taken %t, free %t", seed, run, slot, ok, free)
				}
				if ok {
					p.Free(got)
				}
			}
		}
		if p.Used() != used() || p.Live() != len(taken) {
			t.Fatalf("seed %d: %d bytes of %d buffers used, want %d of %d", seed, p.Used(), p.Live(), used(), len(taken))
		}
		for {
			b, err := p.Alloc(BlockSize)
			if err != nil {
				break
			}
			if at[b.Slot] != 0 {
				t.Fatalf("seed %d: block %d of the buffer at %d is handed out", seed, b.Slot, at[b.Slot]-1)
			}
		}
		if p.Used() != (2*perRegion-1)*BlockSize {
			t.Fatalf("seed %d: a full pool uses %d bytes", seed, p.Used())
		}
		for _, b := range taken {
			p.Free(b)
			if got, ok := p.AllocAt(b.Slot, BlockSize); !ok || got == b {
				t.Fatalf("seed %d: the freed place at %d is not taken again under a handle of its own", seed, b.Slot)
			}
		}
	})
}

// A pool with as many buffers out as it may have takes none at its place either.
func TestAPoolAtItsMostBuffersTakesNoneAtItsPlace(t *testing.T) {
	p := NewPool([][]byte{make([]byte, 4*BlockSize)}, 1)
	b, ok := p.AllocAt(1, BlockSize)
	if _, second := p.AllocAt(2, BlockSize); !ok || second {
		t.Fatalf("the first taken %t, the second %t", ok, second)
	}
	p.Free(b)
	if _, ok := p.AllocAt(2, BlockSize); !ok {
		t.Error("none is taken once the first was freed")
	}
}
