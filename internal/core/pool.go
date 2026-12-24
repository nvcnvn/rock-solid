package core

import (
	"fmt"
	"slices"
)

// Pool is a BufPool over memory its caller supplies, in regions that a buffer never crosses,
// panicking on any freed or stale handle before it touches a byte.
type Pool struct {
	regions   [][]byte
	perRegion int
	blocks    []poolBlock
	low       int
	maxLive   int
	used      int
	live      int
	refused   int
	tooLong   int
	longest   int
	held      []IOBuf
	// reserved is the blocks at the pool's end that Alloc never hands out, reserveUsed the bytes of
	// them handed out, and cleaning the last of them, which only AllocCleaning hands out, with
	// cleaningUsed the bytes of those.
	reserved, reserveUsed, cleaning, cleaningUsed int
	// keep is the bytes outside the reserve that AllocFor's buffers leave to others, by the use that asks, and writes
	// the bytes they hold.
	keep   [useEnd]int
	writes int
	// refusedReserved is set when the last allocation refused was AllocReserved's.
	refusedReserved bool
}

// poolBlock is a buffer's first block: its generation and run, the references Keep took on it
// and not yet released, whether its owner freed it while one was left, and whether writes counts it.
type poolBlock struct {
	gen   uint32
	run   uint32
	kept  uint32
	freed bool
	write bool
}

// NewPool hands out the whole blocks of regions, each at least a block and every one but the last
// of the same size, the last no larger, with at most maxLive buffers out, 0 meaning no cap.
func NewPool(regions [][]byte, maxLive int) *Pool {
	p := &Pool{regions: regions, maxLive: maxLive}
	n := 0
	for i, r := range regions {
		blocks := len(r) / BlockSize
		switch {
		case blocks == 0:
			panic(fmt.Sprintf("pool: region %d holds %d bytes, under a block", i, len(r)))
		case i == 0:
			p.perRegion = blocks
		case blocks > p.perRegion:
			panic(fmt.Sprintf("pool: region %d holds %d blocks, more than region 0's %d", i, blocks, p.perRegion))
		case len(regions[i-1])/BlockSize != p.perRegion:
			panic(fmt.Sprintf("pool: region %d follows a short region", i))
		}
		n += blocks
	}
	p.blocks = make([]poolBlock, n)
	return p
}

// Alloc hands out n bytes rounded up to whole blocks, with whatever they last held, outside the
// reserve.
func (p *Pool) Alloc(n int) (IOBuf, error) { return p.alloc(n, false, false) }

// AllocReserved is Alloc that takes the reserve first, so a buffer lies wholly in the reserve or
// wholly outside it.
func (p *Pool) AllocReserved(n int) (IOBuf, error) { return p.alloc(n, true, false) }

// AllocCleaning is Alloc that takes the blocks ReserveCleaning kept once nothing outside the
// reserve holds n bytes.
func (p *Pool) AllocCleaning(n int) (IOBuf, error) { return p.alloc(n, false, true) }

// AllocFor is Alloc for use u, refused when the buffers of every use but UseAny would then hold more than what KeepFree
// leaves u. Such a refusal is not counted in PoolUse, as the pool has room.
func (p *Pool) AllocFor(n int, u BufUse) (IOBuf, error) {
	if u == UseAny {
		return p.Alloc(n)
	}
	want := (n + BlockSize - 1) / BlockSize * BlockSize
	if u == UseWrite {
		want *= 2
	}
	if keep := p.keep[u]; keep > 0 && p.writes+want > p.Size()-keep {
		return NoBuf, errKept
	}
	b, err := p.Alloc(n)
	if err == nil {
		s := &p.blocks[b.Slot]
		s.write = true
		p.writes += int(s.run) * BlockSize
	}
	return b, err
}

// KeepFree keeps writes bytes out of the reach of clients' writes and what is made of them, and copies bytes, fewer,
// out of the reach of members' copies.
func (p *Pool) KeepFree(writes, copies int) {
	p.keep = [useEnd]int{UseWrite: writes, UseWork: writes, UseCopy: copies}
}

// Reserved reports whether b lies in the reserve.
func (p *Pool) Reserved(b IOBuf) bool {
	p.slot(b)
	return int(b.Slot) >= len(p.blocks)-p.reserved
}

// Reserve keeps the last bytes of the pool, rounded up to whole blocks and at most its last region,
// for AllocReserved; it is set before the first allocation.
func (p *Pool) Reserve(bytes int) { p.ReserveCleaning(bytes, 0) }

// ReserveCleaning is Reserve that keeps cleaning bytes more, past those bytes, for AllocCleaning.
func (p *Pool) ReserveCleaning(bytes, cleaning int) {
	if p.used != 0 {
		panic("pool: reserving in a pool already in use")
	}
	last := len(p.blocks) - (len(p.blocks)-1)/p.perRegion*p.perRegion
	p.cleaning = min((cleaning+BlockSize-1)/BlockSize, last)
	p.reserved = min((bytes+BlockSize-1)/BlockSize+p.cleaning, last)
}

func (p *Pool) alloc(n int, reserve, cleaning bool) (IOBuf, error) {
	if n <= 0 {
		panic(fmt.Sprintf("pool: allocating %d bytes", n))
	}
	reserve = reserve && p.reserved > p.cleaning
	if p.maxLive > 0 && p.live >= p.maxLive {
		p.refused, p.refusedReserved = p.refused+1, reserve
		return NoBuf, &PoolExhaustedError{Requested: n, Reserve: reserve}
	}
	want := (n + BlockSize - 1) / BlockSize
	edge := len(p.blocks) - p.reserved
	start, ok := 0, false
	if reserve {
		start, ok = p.findRun(want, max(edge, p.low), len(p.blocks)-p.cleaning)
	}
	if !ok {
		start, ok = p.findRun(want, p.low, edge)
	}
	if !ok && cleaning {
		start, ok = p.findRun(want, max(len(p.blocks)-p.cleaning, p.low), len(p.blocks))
	}
	if !ok {
		free := p.Available()
		if reserve {
			free = (len(p.blocks)-p.cleaning)*BlockSize - p.used + p.cleaningUsed
		}
		p.refused, p.refusedReserved = p.refused+1, reserve
		return NoBuf, &PoolExhaustedError{Requested: n, Available: free, Reserve: reserve}
	}
	return p.take(start, want), nil
}

// take hands out the free run of want blocks at start.
func (p *Pool) take(start, want int) IOBuf {
	s := &p.blocks[start]
	s.gen++
	s.run, s.write = uint32(want), false
	p.account(start, want, BlockSize)
	p.live++
	return IOBuf{Slot: uint32(start), Gen: s.gen}
}

// AllocAt hands out the n bytes, rounded up to whole blocks, that start at block slot, with what they hold: a
// buffer the memory's owner before had out there. It reports false if any of them is out already, in the
// reserve, in another region or past the pool's end.
func (p *Pool) AllocAt(slot uint32, n int) (IOBuf, bool) {
	start, want := int(slot), (n+BlockSize-1)/BlockSize
	if n <= 0 || want > len(p.blocks)-p.reserved-start || start/p.perRegion != (start+want-1)/p.perRegion || p.maxLive > 0 && p.live >= p.maxLive {
		return NoBuf, false
	}
	for i := start; i < start+want; i++ {
		if p.blocks[i].run > 0 {
			return NoBuf, false
		}
	}
	for i := start - 1; i >= 0; i-- {
		if run := int(p.blocks[i].run); run > 0 {
			if i+run > start {
				return NoBuf, false
			}
			break
		}
	}
	return p.take(start, want), true
}

// AllocZeroed hands out n bytes rounded up to whole blocks, zeroed.
func (p *Pool) AllocZeroed(n int) (IOBuf, error) {
	b, err := p.Alloc(n)
	if err != nil {
		return NoBuf, err
	}
	clear(p.Bytes(b))
	return b, nil
}

// findRun is first fit from block from, at low or above it, to block end, skipping a buffer at a
// time; a scan from low moves low, below which every block is taken, to the first free block.
// ponytail: O(live buffers above low) per allocation; keep a free-run index if allocation shows in profiles.
func (p *Pool) findRun(want, from, end int) (int, bool) {
	free, first := 0, -1
	for i := from; i < end; {
		if run := int(p.blocks[i].run); run > 0 {
			free = 0
			i += run
			continue
		}
		if first < 0 {
			first = i
		}
		if i%p.perRegion == 0 {
			free = 0
		}
		free++
		i++
		if free == want {
			if start := i - want; from == p.low && start != first {
				p.low = first
			} else if from == p.low {
				p.low = i
			}
			return i - want, true
		}
	}
	if first >= 0 && from == p.low {
		p.low = first
	}
	return 0, false
}

// Bytes is the buffer's memory, every block of it.
func (p *Pool) Bytes(b IOBuf) []byte {
	s := p.slot(b)
	r, off := int(b.Slot)/p.perRegion, int(b.Slot)%p.perRegion*BlockSize
	return p.regions[r][off : off+int(s.run)*BlockSize]
}

// Free returns the buffer to the pool, unless it is quarantined, or once Release drops the last
// reference Keep took on it.
func (p *Pool) Free(b IOBuf) {
	s := p.slot(b)
	switch {
	case s.freed:
		panic(fmt.Sprintf("pool: freeing a freed buffer: slot %d generation %d", b.Slot, b.Gen))
	case s.kept > 0:
		s.freed = true
		return
	}
	p.free(b, s)
}

// Shrink cuts b to its first n bytes, rounded up to whole blocks, returning the rest to the pool;
// no driver may keep b, which would read past the cut.
func (p *Pool) Shrink(b IOBuf, n int) {
	s := p.slot(b)
	want := (n + BlockSize - 1) / BlockSize
	switch {
	case want <= 0 || want > int(s.run):
		panic(fmt.Sprintf("pool: shrinking a buffer of %d blocks to %d bytes", s.run, n))
	case s.kept > 0:
		panic(fmt.Sprintf("pool: shrinking buffer slot %d generation %d, which a driver keeps", b.Slot, b.Gen))
	case want == int(s.run) || slices.Contains(p.held, b):
		return
	}
	p.account(int(b.Slot)+want, int(s.run)-want, -BlockSize)
	if s.write {
		p.writes -= (int(s.run) - want) * BlockSize
	}
	s.run = uint32(want)
	p.low = min(p.low, int(b.Slot)+want)
}

// Split cuts b after its first n bytes, whole blocks and fewer than it holds, and hands out the rest as a buffer of its
// own. It takes no blocks, so neither a full pool nor its cap on buffers refuses it; no driver may keep b.
func (p *Pool) Split(b IOBuf, n int) IOBuf {
	s := p.slot(b)
	at := n / BlockSize
	switch {
	case n%BlockSize != 0 || at <= 0 || at >= int(s.run):
		panic(fmt.Sprintf("pool: splitting a buffer of %d blocks after %d bytes", s.run, n))
	case s.kept > 0:
		panic(fmt.Sprintf("pool: splitting buffer slot %d generation %d, which a driver keeps", b.Slot, b.Gen))
	}
	start := b.Slot + uint32(at)
	t := &p.blocks[start]
	t.gen++
	t.run, t.write = s.run-uint32(at), s.write
	s.run = uint32(at)
	p.live++
	rest := IOBuf{Slot: start, Gen: t.gen}
	if slices.Contains(p.held, b) {
		p.held = append(p.held, rest)
	}
	return rest
}

// Keep takes a reference on b, which keeps its blocks out of the pool past its owner's Free until
// Release drops it.
func (p *Pool) Keep(b IOBuf) { p.slot(b).kept++ }

// Release drops a reference Keep took on b, returning b to the pool if it was the last one and b's
// owner freed it.
func (p *Pool) Release(b IOBuf) {
	s := p.slot(b)
	if s.kept == 0 {
		panic(fmt.Sprintf("pool: releasing buffer slot %d generation %d, which nothing keeps", b.Slot, b.Gen))
	}
	if s.kept--; s.kept == 0 && s.freed {
		s.freed = false
		p.free(b, s)
	}
}

func (p *Pool) free(b IOBuf, s *poolBlock) {
	p.live--
	if s.write {
		p.writes -= int(s.run) * BlockSize
	}
	if slices.Contains(p.held, b) {
		s.gen++
		return
	}
	run := int(s.run)
	s.run = 0
	p.low = min(p.low, int(b.Slot))
	p.account(int(b.Slot), run, -BlockSize)
}

// account counts the run of blocks from start, which lies in one part of the pool, as handed out,
// each bytes more, or as given back, each bytes negative.
func (p *Pool) account(start, run, bytes int) {
	p.used += run * bytes
	if start >= len(p.blocks)-p.reserved {
		p.reserveUsed += run * bytes
	}
	if start >= len(p.blocks)-p.cleaning {
		p.cleaningUsed += run * bytes
	}
}

// Quarantine keeps b's blocks, still counted as used, from being handed out again once b is freed.
func (p *Pool) Quarantine(b IOBuf) {
	p.slot(b)
	if !slices.Contains(p.held, b) {
		p.held = append(p.held, b)
	}
}

func (p *Pool) slot(b IOBuf) *poolBlock {
	if b.Gen == 0 {
		panic("pool: using the zero buffer handle")
	}
	if int(b.Slot) >= len(p.blocks) {
		panic(fmt.Sprintf("pool: buffer slot %d is beyond the pool's %d blocks", b.Slot, len(p.blocks)))
	}
	s := &p.blocks[b.Slot]
	if b.Gen != s.gen {
		panic(fmt.Sprintf("pool: stale buffer handle: slot %d generation %d, the slot is at generation %d", b.Slot, b.Gen, s.gen))
	}
	if s.run == 0 {
		panic(fmt.Sprintf("pool: using a freed buffer: slot %d generation %d", b.Slot, b.Gen))
	}
	return s
}

// Valid reports whether b is a buffer handed out and not freed.
func (p *Pool) Valid(b IOBuf) bool {
	return b.Gen != 0 && int(b.Slot) < len(p.blocks) && p.blocks[b.Slot].gen == b.Gen && p.blocks[b.Slot].run != 0 && !p.blocks[b.Slot].freed
}

// Used is the bytes handed out outside the reserve.
func (p *Pool) Used() int { return p.used - p.reserveUsed }

// Available is the bytes outside the reserve not handed out, so Used and Available add up to what
// Alloc can ever hand out.
func (p *Pool) Available() int { return p.Size() - p.Used() }

// Size is the bytes outside the reserve.
func (p *Pool) Size() int { return (len(p.blocks) - p.reserved) * BlockSize }

// Live is the buffers outstanding.
func (p *Pool) Live() int { return p.live }

// TooLong notes a message of n bytes, over MaxMsgData, that was not sent.
func (p *Pool) TooLong(n int) { p.tooLong, p.longest = p.tooLong+1, max(p.longest, n) }

// Unsent is the messages TooLong noted.
func (p *Pool) Unsent() int { return p.tooLong }

// errKept is AllocFor's refusal, one for all, as a connection that waits asks every 10 ms.
var errKept = &PoolExhaustedError{Kept: true}

// PoolUse is a pool's size and use, the reserve included, in bytes but for Live, the buffers out,
// and Refused, the allocations it could not satisfy since it was made; its reserve and the bytes
// of it handed out; whether the last allocation refused was AllocReserved's; and TooLong, the messages
// over MaxMsgData not sent since it was made, the longest of Longest bytes.
type PoolUse struct {
	Bytes, Used, Live, LargestFree, Refused int
	Reserve, ReserveUsed                    int
	RefusedReserved                         bool
	TooLong, Longest                        int
}

// Use is the pool's use now.
func (p *Pool) Use() PoolUse {
	return PoolUse{Bytes: len(p.blocks) * BlockSize, Used: p.used, Live: p.live, LargestFree: p.LargestFree(), Refused: p.refused,
		Reserve: p.reserved * BlockSize, ReserveUsed: p.reserveUsed, RefusedReserved: p.refusedReserved,
		TooLong: p.tooLong, Longest: p.longest}
}

// LargestFree is the longest free run one buffer Alloc hands out can take, in bytes. It walks the
// buffers and free blocks above the lowest free block, so it is for reports and retries, never the
// data path.
func (p *Pool) LargestFree() int {
	best, free := 0, 0
	for i := p.low; i < len(p.blocks)-p.reserved; {
		if run := int(p.blocks[i].run); run > 0 {
			free = 0
			i += run
			continue
		}
		if i%p.perRegion == 0 {
			free = 0
		}
		free++
		best = max(best, free)
		i++
	}
	return best * BlockSize
}
