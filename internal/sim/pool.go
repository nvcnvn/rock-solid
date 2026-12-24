package sim

import "github.com/nvcnvn/rock-solid/internal/core"

const poison = 0xA5

// Pool is the simulator's buffer pool: core.Pool over one Go slice, poisoning every fresh buffer and
// every freed one, so a use after free reads neither its old bytes nor zeros.
type Pool struct{ *core.Pool }

// NewPool makes a pool of capacityBytes in whole blocks with at most maxLive buffers out, 0 meaning no cap.
func NewPool(capacityBytes int, maxLive int) *Pool {
	n := (capacityBytes + core.BlockSize - 1) / core.BlockSize
	return &Pool{core.NewPool([][]byte{make([]byte, n*core.BlockSize)}, maxLive)}
}

// Alloc hands out n bytes rounded up to whole blocks, filled with the poison byte.
func (p *Pool) Alloc(n int) (core.IOBuf, error) { return p.poison(p.Pool.Alloc(n)) }

// AllocReserved is Alloc that may take the reserve too.
func (p *Pool) AllocReserved(n int) (core.IOBuf, error) { return p.poison(p.Pool.AllocReserved(n)) }

// AllocCleaning is Alloc that may take the blocks kept for cleaning too.
func (p *Pool) AllocCleaning(n int) (core.IOBuf, error) { return p.poison(p.Pool.AllocCleaning(n)) }

// AllocFor poisons like Alloc.
func (p *Pool) AllocFor(n int, u core.BufUse) (core.IOBuf, error) {
	return p.poison(p.Pool.AllocFor(n, u))
}

// Free is core.Pool's, poisoning the buffer unless it is kept or quarantined, as a driver may still
// use one then.
func (p *Pool) Free(b core.IOBuf) {
	mem, used := p.Bytes(b), p.Used()
	p.Pool.Free(b)
	if p.Used() < used {
		fill(mem)
	}
}

// Release is core.Pool's, poisoning the buffer if that frees it.
func (p *Pool) Release(b core.IOBuf) {
	mem, used := p.Bytes(b), p.Used()
	p.Pool.Release(b)
	if p.Used() < used {
		fill(mem)
	}
}

func (p *Pool) poison(b core.IOBuf, err error) (core.IOBuf, error) {
	if err != nil {
		return core.NoBuf, err
	}
	fill(p.Bytes(b))
	return b, nil
}

func fill(mem []byte) {
	for i := range mem {
		mem[i] = poison
	}
}

// PoolSize is what a node's pool holds: Bytes for any Alloc, and past them Reserve and Cleaning as Settings has them.
type PoolSize struct{ Bytes, Reserve, Cleaning int }

func (set *Settings) poolOf(id uint32) PoolSize {
	if p, ok := set.Pools[id]; ok {
		return p
	}
	return PoolSize{max(set.PoolBytes, set.PoolOn[id]), set.PoolReserve, set.PoolCleaning}
}

// PoolAtLeast raises the pool each node takes at its next start to n bytes, if smaller; the pool
// draws no randomness, so a run whose pool never ran out keeps its schedule.
func (s *Scheduler) PoolAtLeast(n int) { s.set.PoolBytes = max(s.set.PoolBytes, n) }

// PoolCleaningAtLeast is PoolAtLeast for the bytes the pool keeps for AllocCleaning.
func (s *Scheduler) PoolCleaningAtLeast(n int) { s.set.PoolCleaning = max(s.set.PoolCleaning, n) }
