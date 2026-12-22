package chunkstore

import (
	"bytes"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// rotted reports whether bits rotted on node n's disk.
func (f *faultRun) rotted(n int) bool {
	for k := range f.flips {
		if k.node == n {
			return true
		}
	}
	return false
}

type flipAt struct {
	node int
	lba  core.LBA
}

// rot is a block that rotted: what it held, and what it holds while no write has overwritten
// the rot since. A record header's address does not tell, as a small disk's log soon writes
// a new record at the address of one it cleaned.
type rot struct {
	good, rotted []byte
}

// flip rots a bit of block lba on node n's disk.
func (f *faultRun) flip(n int, lba core.LBA) {
	d, k := f.c.s.Node(uint32(n)).Disk(0), flipAt{n, lba}
	good := d.Durable(lba)
	if good == nil {
		good = make([]byte, core.BlockSize)
	}
	if r, ok := f.flips[k]; ok && bytes.Equal(good, r.rotted) {
		good = r.good
	}
	d.FlipBit(lba, int(f.rng.Below(core.BlockSize)), 1<<f.rng.Below(8))
	f.flips[k] = rot{good, d.Durable(lba)}
}

// block is block b of ch as node n maps it, the bits rotted on its disk under the record that maps it put back.
func (f *faultRun) block(n int, ch core.ChunkID, b uint16) []byte {
	e, ok := f.c.reps[n].Store().Index().Lookup(f.pg().Pool, ch, b)
	if !ok || e.LBA == 0 {
		return make([]byte, core.BlockSize)
	}
	lba := e.BlockLBA(b)
	got := f.c.s.Node(uint32(n)).Disk(0).Read(lba, 1)
	if r, ok := f.flips[flipAt{n, lba}]; ok && bytes.Equal(got, r.rotted) {
		return slices.Clone(r.good)
	}
	return got
}
