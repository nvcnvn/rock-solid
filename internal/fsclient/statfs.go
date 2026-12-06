package fsclient

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// StatfsCache is statfs_cache: how long the volume's usage, the shard's sum of its slots' byte
// counters, answers STATFS and the size check of extending WRITEs before it is read again.
const StatfsCache = core.Tick(5_000_000)

// usage is what the machine knows of its volume's bytes: used, the shard's sum as the last sum
// read it plus the mount's own writes past their files' committed sizes when it started, at;
// grown, what the mount's WRITEs extended files by since; whether a sum is in flight; and the
// pool's available blocks, if known.
type usage struct {
	used, grown, acc uint64
	at               core.Tick
	summed, summing  bool
	avail            uint64
	poolKnown        bool
}

// SetPool takes the volume's pool's available figure, in blocks.
func (m *Machine) SetPool(avail uint64) { m.use.avail, m.use.poolKnown = avail, true }

// fresh reports a sum read within StatfsCache.
func (m *Machine) fresh() bool { return m.use.summed && m.tick-m.use.at < StatfsCache }

// sum starts a read of the volume's usage, the shard's s key, unless one is in flight. The mount's
// growth since the last sum counts in used until this one ends.
func (m *Machine) sum(out *Output) {
	if m.use.summing {
		return
	}
	m.use.used += m.use.grown
	m.use.summing, m.use.acc, m.use.grown, m.use.at = true, m.uncommitted(), 0, m.tick
	o := m.newOp()
	o.req.Opcode = opSum
	m.get(o, 0, 0, meta.SlotSum, nil, out)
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

// fits checks once that o, growing n to end, stays within the volume's size, counting the growth,
// and reports whether o goes on; it starts a sum when the last is older than StatfsCache. It fails
// o past the size, or when no sum ever succeeded, and while the mount's first sum is in flight
// holds o in m.blocked at step writeQuota, with a WRITE's data in a pool buffer.
func (m *Machine) fits(o *op, n *node, end uint64, data []byte, out *Output) bool {
	if o.sized || m.cfg.Size == 0 {
		return true
	}
	grow := end - min(end, shown(n).Size)
	if grow == 0 {
		return true
	}
	if !m.fresh() && o.step != writeQuota {
		m.sum(out)
	}
	switch {
	case m.use.summed && grow > m.cfg.Size-min(m.cfg.Size, m.use.used+m.use.grown):
		m.fail(o, ENOSPC, out)
	case m.use.summed:
		m.use.grown += grow
		o.sized = true
		return true
	case !m.use.summing:
		m.fail(o, EIO, out)
	case data == nil || m.hold(o, len(data), out):
		if data != nil {
			o.data = m.pool.Bytes(o.buf)[:len(data)]
			copy(o.data, data)
		}
		o.step = writeQuota
		m.blocked = append(m.blocked, o)
	}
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
			m.fail(o, EIO, out)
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
