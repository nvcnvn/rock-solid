package fsclient

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// StatfsCache is statfs_cache: how long the volume's usage, the shard's sum of its slots' byte
// counters, answers STATFS and the size check of extending WRITEs before it is read again.
const StatfsCache = core.Tick(5_000_000)

// usage is what the machine knows of its volume's bytes: used, the shard's sum as the last sum
// read it plus the mount's own writes past their files' committed sizes when it started, at;
// grown, what the mount's WRITEs extended files by since; whether a sum, and a read of the
// volume's record, is in flight; the pool's available blocks, if known; and the size at the first
// size check, for a plant.
type usage struct {
	used, grown, acc           uint64
	at                         core.Tick
	summed, summing, recording bool
	avail                      uint64
	poolKnown                  bool
	first                      uint64
}

// SetPool takes the volume's pool's available figure, in blocks.
func (m *Machine) SetPool(avail uint64) { m.use.avail, m.use.poolKnown = avail, true }

// fresh reports a sum read within StatfsCache.
func (m *Machine) fresh() bool { return m.use.summed && m.tick-m.use.at < StatfsCache }

// sum starts a read of the volume's usage, the shard's s key, unless one is in flight, and of its
// record, unless one is in flight, each an op of its own, as the record may sit in another group.
// The mount's growth since the last sum counts in used until this one ends.
// Of a file whose kept writes a successor took, it reads the size first, by which it counts what they grow the file by.
func (m *Machine) sum(out *Output) {
	if !m.use.summing {
		m.use.summing = true
		for _, ino := range m.held {
			if m.unsized(ino) {
				m.size(ino, out)
			}
		}
		m.sumSized(out)
	}
	if !m.use.recording {
		o := m.newOp()
		o.req.Opcode = opVolume
		start := len(o.vbuf)
		var err error
		o.vbuf, err = meta.AppendKey(o.vbuf, &meta.Key{Space: meta.SpaceVolume, Volume: m.cfg.Volume, Tag: meta.VolumeRecord})
		if err != nil {
			panic(err)
		}
		m.use.recording = true
		m.getAt(o, 0, start, out)
	}
}

// unsized reports kept writes of ino, a file the machine knows no size of yet.
func (m *Machine) unsized(ino uint64) bool {
	n := m.nodes[ino]
	return n != nil && n.written > 0 && n.attr.Mode == 0
}

// sumSized goes on with a sum once the size of no file it counts is being read.
func (m *Machine) sumSized(out *Output) {
	if slices.ContainsFunc(m.ops, func(o *op) bool { return o.req.Opcode == opSize && m.unsized(o.req.NodeID) || o.req.Opcode == opSum }) {
		return
	}
	m.use.used += m.use.grown
	m.use.acc, m.use.grown, m.use.at = m.uncommitted(), 0, m.tick
	o := m.newOp()
	o.req.Opcode = opSum
	m.get(o, 0, 0, meta.SlotSum, nil, out)
}

// recordStep ends a read of the volume's record: its size becomes the mount's if larger, as a
// volume only grows; a missing or undecodable record changes nothing.
func (m *Machine) recordStep(o *op, out *Output) {
	if v, err := meta.DecodeVolume(o.got[0].v); o.got[0].ok && err == nil {
		if !m.plant.noRegrow {
			m.cfg.Size = max(m.cfg.Size, v.Size)
		}
	}
	m.use.recording = false
	m.internalDone(o, out)
}

// uncommitted is what the mount's writes extended its files by past their committed sizes.
func (m *Machine) uncommitted() uint64 {
	var n uint64
	for _, ino := range m.held {
		if nd := m.nodes[ino]; nd != nil {
			n += nd.written - min(nd.written, nd.attr.Size)
		}
	}
	return n
}

// sumStep ends a sum: the shard's sum read is the volume's usage, none below zero, which a volume
// made before the shard kept its sum reaches at its first shrink. A failed read ends it with the
// usage as it was.
func (m *Machine) sumStep(o *op, out *Output) {
	if o.got[0].ok && len(o.got[0].v) == 8 {
		m.use.acc += uint64(max(0, int64(binary.BigEndian.Uint64(o.got[0].v))))
	}
	m.use.used, m.use.summed = m.use.acc, true
	m.sumEnded(o, out)
}

// sumEnded ends a sum, done or failed, and runs the requests waiting for it.
func (m *Machine) sumEnded(o *op, out *Output) {
	m.use.summing = false
	m.internalDone(o, out)
}

// size starts a read of the attributes of ino, a file open since before a restart that the daemon knows no size of,
// unless one is in flight.
func (m *Machine) size(ino uint64, out *Output) {
	if m.sizing(ino) {
		return
	}
	o := m.newOp()
	o.req.Opcode, o.req.NodeID = opSize, ino
	m.fetch(o, ino, false, out)
}

// sizing reports that a read size started is in flight.
func (m *Machine) sizing(ino uint64) bool {
	return slices.ContainsFunc(m.ops, func(o *op) bool { return o.req.Opcode == opSize && o.req.NodeID == ino })
}

// sizeStep ends a read size started, and runs the requests waiting for it; one of a file that is gone
// leaves its size unknown, and they find that out themselves.
func (m *Machine) sizeStep(o *op, out *Output) {
	if m.older(o, o.req.NodeID) {
		m.fetch(o, o.req.NodeID, false, out)
		return
	}
	m.took(o, o.req.NodeID)
	m.sizeEnded(o, out)
}

func (m *Machine) sizeEnded(o *op, out *Output) {
	m.internalDone(o, out)
	if m.use.summing {
		m.sumSized(out)
	}
}

// fits checks once that o, growing n to end, stays within the volume's size, counting the growth,
// and reports whether o goes on; it starts a sum when the last is older than StatfsCache. An o the
// figures known refuse, or that comes before any sum succeeded, waits for a sum or record read in
// flight, held in m.blocked at step writeQuota with a WRITE's data in a pool buffer, so a grown
// volume's new size reaches it; with none in flight it fails past the size, or EIO with no sum. It
// waits holding no file: the read may be of a metadata group without a leader, and a drain of the
// file, which the mount's word does not cover meanwhile, would have its node evicted. So does an o of a file the daemon
// knows no size of yet, as after a restart, until it was read once.
func (m *Machine) fits(o *op, n *node, end uint64, data []byte, out *Output) bool {
	if o.sized || m.cfg.Size == 0 {
		return true
	}
	ino, first := m.dataIno(o), o.step != writeQuota
	unknown := n.attr.Mode == 0 && (first || m.sizing(ino))
	grow := end - min(end, shown(n).Size)
	if grow == 0 && !unknown {
		return true
	}
	if first && !m.fresh() {
		m.sum(out)
	}
	if first && unknown {
		m.size(ino, out)
	}
	if m.use.first == 0 {
		m.use.first = m.cfg.Size
	}
	size, counted := m.cfg.Size, m.use.used+m.use.grown
	if m.plant.oldSizeCheck {
		size = m.use.first
	}
	if m.plant.ownOvershoot {
		counted = m.use.used
	}
	switch {
	case unknown:
	case m.use.summed && (grow <= size-min(size, counted) || m.plant.overQuota):
		m.use.grown += grow
		o.sized = true
		return true
	case m.use.summing || m.use.recording:
	case m.use.summed:
		m.fail(o, ENOSPC, out)
		return false
	default:
		m.failFor(o, causeMeta, EIO, out)
		return false
	}
	if data != nil {
		if !m.hold(o, len(data), out) {
			return false
		}
		o.data = m.pool.Bytes(o.buf)[:len(data)]
		copy(o.data, data)
	}
	o.step = writeQuota
	m.blocked = append(m.blocked, o)
	m.unlock(o, out)
	return false
}

// statfs answers STATFS: the volume's size as total, its usage as used, and as available the
// smaller of the rest and the pool's figure, from a sum read within StatfsCache, which it waits
// for; with no size, figures no volume reaches.
func (m *Machine) statfs(o *op, out *Output) {
	st := fuseproto.Statfs{Blocks: 1 << 40, Bfree: 1 << 40, Bavail: 1 << 40, Files: 1 << 40, Ffree: 1 << 40, Bsize: core.BlockSize, NameLen: NameMax, Frsize: core.BlockSize}
	if m.cfg.Size != 0 {
		if !m.fresh() && (o.step == 0 || m.use.summing) {
			m.sum(out)
			o.step = 1
			m.blocked = append(m.blocked, o)
			return
		}
		if !m.use.summed {
			m.failFor(o, causeMeta, EIO, out)
			return
		}
		used := m.use.used + m.use.grown
		st.Blocks, st.Bfree = m.cfg.Size/core.BlockSize, (m.cfg.Size-min(used, m.cfg.Size))/core.BlockSize
		st.Bavail = st.Bfree
		if m.use.poolKnown {
			st.Bavail = min(st.Bavail, m.use.avail)
		}
	}
	out.Replies = fuseproto.AppendStatfs(out.Replies, o.req.Unique, &st)
	m.done(o)
}
