package fsclient

import "github.com/nvcnvn/rock-solid/internal/meta"

// served is the end of file ino, n, for o, which needs it up to end: n's own writes past the size too, unless a
// truncate whose purge is pending may have cut them. The disks still hold what it cut below them, and the drain to
// come ends their claim (drain), so the file ends at the size then. A settle cuts none. wait reports that o reads the
// purge entry first, as an extension does: it need not once one read after n's attributes last changed was absent.
// o reads it once, whatever n takes meanwhile: a cut since overlaps o, which may show the file before it or after, and
// asking again would keep o waiting for as long as another node keeps changing the file. wait also reports o failed
// EIO, its file freed: the purge of a deletion may have punched n's writes already, and hides none in silence.
func (m *Machine) served(o *op, n *node, ino, end uint64, out *Output) (size uint64, wait bool) {
	size = shown(n).Size
	if size == n.attr.Size || end <= n.attr.Size || !m.unpurged(n) || m.plant.readPastPurge {
		return size, false
	}
	if o.purgeAt == 0 {
		m.purge(o, ino, false, out)
		return 0, true
	}
	if m.purged(o, n) {
		return size, false
	}
	switch cut, wait := m.leftByCut(o, ino, out); {
	case wait:
		return 0, true
	case !cut:
		return size, false
	case !o.got[0].ok:
		m.fail(o, EIO, out)
		return 0, true
	}
	return n.attr.Size, false
}

// leftByCut reports whether the purge entry of ino that o read may be a cut's, not a settle's. A deletion's looks
// the same, and an owner that counts the session as fenced may free the file before the node hears of it. The
// Txn that puts a deletion's entry deletes the attributes, so o reads them after the entry, which wait reports:
// found, the entry was a cut's, and with none in slot 0 the file is gone.
func (m *Machine) leftByCut(o *op, ino uint64, out *Output) (cut, wait bool) {
	if !o.got[3].ok {
		return false, false
	}
	if p, err := meta.DecodePurge(o.got[3].v); err == nil && p.Settles && !m.plant.settleHides {
		return false, false
	}
	if o.fetch <= o.purgeAt {
		m.seq++
		m.fetch(o, ino, false, out)
		return false, true
	}
	return true, false
}
