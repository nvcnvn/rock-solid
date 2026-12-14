package chunkstore

import (
	"bytes"
	"fmt"
	"maps"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

var zeroBlock = make([]byte, core.BlockSize)

// change is a write (data set), punch (data nil) or drop the harness sent and the store has not answered.
type change struct {
	c      core.ChunkID
	off, n uint32
	data   []byte
	epoch  uint64
	drop   bool
}

// ackChange applies the change answered OK at version to the byte-range oracle; a version at or
// below one the chunk already acknowledged breaks invVersions.
func (h *harness) ackChange(ch change, version uint64) {
	o := h.bytes.chunk(ch.c)
	if version == 0 && ch.data == nil {
		return
	}
	h.dirty[ch.c] = true
	if version <= o.version && h.versionErr == nil {
		h.versionErr = fmt.Errorf("chunk %v acknowledged version %#x after %#x", ch.c, version, o.version)
	}
	o.apply(ch, version)
}

// ackTorn applies to the byte-range oracle the blocks of write ch that its records written at
// version hold, which the store answered with an error: a write cut into several records fails
// durable in part when a later record fails.
func (h *harness) ackTorn(ch change, version uint64) {
	first := true
	for _, r := range h.records {
		for _, e := range r.entries {
			if r.lost || e.Kind != disklog.EntryWrite && e.Kind != disklog.EntrySlot || e.Pool != testPool || e.Chunk != ch.c || e.Version != version || ch.data == nil {
				continue
			}
			lo := max(ch.off, uint32(e.First)*core.BlockSize)
			hi := min(ch.off+ch.n, (uint32(e.First)+uint32(e.Count))*core.BlockSize)
			part := change{c: ch.c, off: lo, n: hi - lo, data: ch.data[lo-ch.off : hi-ch.off], epoch: ch.epoch}
			if first {
				h.ackChange(part, version)
				first = false
				continue
			}
			h.bytes.chunk(ch.c).apply(part, version)
		}
	}
}

// byteOracle is each chunk's bytes as the acknowledged writes and punches, applied in version
// order, left them: live, and for each snapshot epoch as the last change before its cut left
// them. Blocks are kept whole and never changed in place, so a snapshot shares them. held is the
// versions a recovery's replay held back, for the decision that settles them.
type byteOracle struct {
	chunks map[core.ChunkID]*oracleChunk
	held   []heldEntry
}

type oracleChunk struct {
	version, epoch uint64
	// live and each snapshot's blocks, a block absent reading zeros.
	live  map[uint16][]byte
	snaps map[uint64]map[uint16][]byte
	// punched marks, per block, the bytes a punch cleared that no write has written since, and
	// blockVer is the newest version acknowledged on each block.
	punched  map[uint16][]byte
	blockVer map[uint16]uint64
}

func newByteOracle() *byteOracle { return &byteOracle{chunks: map[core.ChunkID]*oracleChunk{}} }

func (o *byteOracle) chunk(c core.ChunkID) *oracleChunk {
	ch, ok := o.chunks[c]
	if !ok {
		ch = &oracleChunk{live: map[uint16][]byte{}, snaps: map[uint64]map[uint16][]byte{}, punched: map[uint16][]byte{}, blockVer: map[uint16]uint64{}}
		o.chunks[c] = ch
	}
	return ch
}

func (o *byteOracle) sorted() []core.ChunkID {
	return slices.SortedFunc(maps.Keys(o.chunks), chunkOrder)
}

func (ch *oracleChunk) apply(c change, version uint64) {
	for e := ch.epoch + 1; e <= c.epoch; e++ {
		ch.snaps[e] = maps.Clone(ch.live)
	}
	ch.version, ch.epoch = max(ch.version, version), max(ch.epoch, c.epoch)
	first, last := spanOf(c.off, c.n)
	for b := first; b <= last; b++ {
		ch.blockVer[b] = max(ch.blockVer[b], version)
		lo, hi, _ := partial(c.off, c.n, b)
		blk := make([]byte, core.BlockSize)
		if lo != 0 || hi != core.BlockSize {
			copy(blk, ch.live[b])
		}
		mask := ch.punched[b]
		if c.data == nil {
			clear(blk[lo:hi])
			if mask == nil {
				mask = make([]byte, core.BlockSize)
				ch.punched[b] = mask
			}
			for i := lo; i < hi; i++ {
				mask[i] = 1
			}
		} else {
			start := int(b-first)*core.BlockSize + int(lo) - int(c.off%core.BlockSize)
			copy(blk[lo:hi], c.data[start:])
			if mask != nil {
				clear(mask[lo:hi])
				if bytes.Equal(mask, zeroBlock) {
					delete(ch.punched, b)
				}
			}
		}
		if bytes.Equal(blk, zeroBlock) {
			delete(ch.live, b)
		} else {
			ch.live[b] = blk
		}
	}
}

// at is the chunk's blocks as the snapshot of epoch reads them, or live for epoch 0.
func (ch *oracleChunk) at(epoch uint64) map[uint16][]byte {
	if epoch == 0 || epoch > ch.epoch {
		return ch.live
	}
	return ch.snaps[epoch]
}

// rebase makes the oracle the crash oracle's model of a recovered store, which holds every
// acknowledged change and those in flight that the recovery kept.
func (o *byteOracle) rebase(m *storeModel) {
	clear(o.chunks)
	o.held = slices.Clone(m.held)
	for c, e := range m.chunks {
		ch := o.chunk(c)
		ch.version, ch.epoch = e.Version, e.Epoch
	}
	for k, blk := range m.live {
		if !bytes.Equal(blk, zeroBlock) {
			o.chunk(k.c).live[k.b] = blk
		}
	}
	for c, ch := range o.chunks {
		for e := uint64(1); e <= ch.epoch; e++ {
			f := m.frozenFor(c, e)
			if f == nil {
				ch.snaps[e] = maps.Clone(ch.live)
				continue
			}
			ch.snaps[e] = map[uint16][]byte{}
			for b, blk := range f.blocks {
				if !bytes.Equal(blk, zeroBlock) {
					ch.snaps[e][b] = blk
				}
			}
		}
	}
}

// settle applies the held versions of chunk c that a decision keeping version keep maps, as the
// crash oracle's model settles them at a marker, and forgets the rest.
func (o *byteOracle) settle(c core.ChunkID, keep uint64) {
	whole, top := wholeVersions(o.held, c), uint64(0)
	for _, h := range o.held {
		if v := h.entry.Version; h.entry.Chunk == c && v <= keep && intervalOf(v) == intervalOf(keep) {
			top = max(top, v)
		}
	}
	o.held = slices.DeleteFunc(o.held, func(h heldEntry) bool {
		e := &h.entry
		if e.Chunk != c {
			return false
		}
		if e.Version <= top && whole[e.Version] {
			ch := change{c: c, off: uint32(e.First) * core.BlockSize, n: uint32(e.Count) * core.BlockSize}
			if e.Kind != disklog.EntryPunch {
				ch.data = h.payload
			}
			o.chunk(c).apply(ch, e.Version)
		}
		return true
	})
}
