package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A metadata restore brings a file back over its chunks as they are now, so a chunk outside the
// allocation of a file from before it may hold bytes written since the export. Such a chunk reads as
// zeros, and a write that adds it to the allocation clears it first (models/purge: Peek, SendClears,
// LandClear, ClearAgain).

// clearing is a write's clear of the chunks its raise adds: from and to are the attributes it raises
// and what it makes of them, at the next chunk to ask for, and found those of the window it asked for
// that exist. busy is set while its chunk calls are out, punching while they are its punches, and
// late once a chunk was no longer at the version it read, which starts it over.
type clearing struct {
	from, to       meta.Attr
	at             uint64
	found          []chunkstore.ChunkVersion
	busy, punching bool
	late           bool
	askedChunks
}

// restored reports a file from before the last metadata restore.
func (m *Machine) restored(ino uint64) bool { return meta.RestoredFile(m.cfg.Volume, ino, m.gen) }

// sameChunks reports that a and b hold the same allocation.
func sameChunks(a, b *meta.Attr) bool {
	return a.AllocEnd == b.AllocEnd && a.HoleLo == b.HoleLo && a.HoleHi == b.HoleHi
}

// sameSpace reports that no raise, truncate or size commit came between a and b.
func sameSpace(a, b *meta.Attr) bool {
	return a.Size == b.Size && sameChunks(a, b) && a.Ctime == b.Ctime
}

// added is the first chunk from c on that to's allocation holds and from's does not, to.AllocEnd if none.
func added(from, to *meta.Attr, c uint64) uint64 {
	for c < to.AllocEnd {
		switch {
		case to.HoleLo <= c && c < to.HoleHi:
			c = to.HoleHi
		case !from.Holds(c, c):
			return c
		case c < from.HoleLo:
			c = from.HoleLo
		default:
			c = from.AllocEnd
		}
	}
	return to.AllocEnd
}

// clears has o, which holds restored file ino's node n, clear the chunks that raising n's attributes to
// to adds, and reports whether o waits for that.
func (m *Machine) clears(o *op, n *node, to *meta.Attr, out *Output) bool {
	if !m.restored(o.req.NodeID) || m.plant.unclearedGrow {
		return false
	}
	c := &o.clear
	if c.late || !sameChunks(&c.to, to) || !sameSpace(&c.from, &n.attr) {
		*c = clearing{from: n.attr, to: *to, found: c.found[:0]}
	}
	for range lookChunks {
		at := added(&c.from, to, c.at)
		if at >= to.AllocEnd {
			break
		}
		c.at, c.busy = at+1, true
		c.ask(uint32(at))
		out.Chunks = append(out.Chunks, ChunkCall{Token: m.token(o, 0, waitChunk), Read: true, File: m.file(o.req.NodeID), Off: at * core.ChunkSize, N: core.BlockSize})
	}
	return c.busy
}

// clearDone takes a completed chunk call of o's clear. Once a window's reads are in, o reads the
// attributes if any chunk exists: only if they are as they were is that chunk's version one from
// before any node added it.
func (m *Machine) clearDone(o *op, d *chunkstore.Completion, out *Output) {
	c := &o.clear
	c.answered(uint32(d.Off / core.ChunkSize))
	switch {
	case c.punching && d.Status == chunkstore.StatusMismatch:
		c.late = true
	case d.Status != chunkstore.StatusOK:
		o.errno, o.cause = errnoOf(d.Status), causeOf(d.Status)
	case !c.punching && d.Version != 0:
		c.found = append(c.found, chunkstore.ChunkVersion{Chunk: core.ChunkID{Index: uint32(d.Off / core.ChunkSize)}, Version: d.Version})
	}
	if o.pending > 0 {
		return
	}
	c.busy = false
	switch {
	case o.errno != 0:
	case c.punching:
		c.punching, c.found = false, c.found[:0]
	case len(c.found) > 0 && m.plant.clearUnread:
		m.punchFound(o, out)
		return
	case len(c.found) > 0:
		o.step = writeClear
		m.fetch(o, o.req.NodeID, false, out)
		return
	}
	m.run(o, out)
}

// punchFound punches each chunk o's clear found, on condition that it is still at the version read.
func (m *Machine) punchFound(o *op, out *Output) {
	c := &o.clear
	c.busy, c.punching = true, true
	for _, f := range c.found {
		c.ask(f.Chunk.Index)
		p := ChunkCall{Token: m.token(o, 0, waitChunk), File: m.file(o.req.NodeID), Off: uint64(f.Chunk.Index) * core.ChunkSize, Punch: core.ChunkSize, At: f.Version}
		if m.plant.clearUnversioned {
			p.At = 0
		}
		out.Chunks = append(out.Chunks, p)
	}
}
