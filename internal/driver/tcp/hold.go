package tcp

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// send gathers a frame carrying inline and buf's bytes, if any, into c's last batch buffer, or a
// new one; a kindReserve frame, a recovery's image, has its data queued in place (inPlace), which
// takes no room beside it, as has a write's to a member once batches of those find only room kept from them. A frame the pool has no buffer for, or c no room to queue, waits, as do
// those sent after it, and c is held: its header and inline bytes on the Go heap, its data in buf,
// which the driver keeps until it is queued, as its machine may free it first. One the
// connection's limits cannot take closes c, its PeerLost deferred, as Execute may not deliver.
func (d *Driver) send(c loop.ConnID, kind byte, inline []byte, buf core.IOBuf) bool {
	pool := d.L.Context().Pool
	cs := d.conn(c)
	var data []byte
	if buf != core.NoBuf {
		data = pool.Bytes(buf)
	}
	reserve := kind == kindReserve
	n := frameLen(len(inline), len(data))
	queued, waiting := d.L.QueuedOn(c), cs.waiting()
	switch {
	case len(data) > MaxData:
		return d.refuse(c, trace.CloseTooBig)
	case queued+waiting >= maxQueued:
		return d.refuse(c, trace.CloseQueueFull)
	}
	if waiting == 0 && reserve {
		if q := d.inPlace(c, kind, inline, buf, data); q != sentNone {
			return q == sentAll || d.holdData(c, buf, len(data), reserve)
		}
	}
	if waiting == 0 {
		if b, used, ok := d.L.Tail(c); ok {
			if dst := pool.Bytes(b); used+n <= len(dst) {
				putFrame(dst[used:], kind, inline, data)
				d.L.Grow(c, n)
				return true
			}
		}
		use := core.UseAny
		if d.cfg.Use != nil && d.cfg.Use(inline) != core.UseAny {
			use = core.UseWork
		}
		b, err := pool.AllocFor(max(n, min(max(queued, firstBatch), batchBytes)), use)
		if err != nil && use != core.UseAny && len(data) > copyMax {
			if q := d.inPlace(c, kind, inline, buf, data); q != sentNone {
				return q == sentAll || d.holdData(c, buf, len(data), reserve)
			}
		}
		if err != nil {
			b, err = pool.Alloc(n)
		}
		if err == nil {
			putFrame(pool.Bytes(b), kind, inline, data)
			if d.L.Queue(c, b, n, true) {
				return true
			}
			pool.Free(b)
		}
	}
	head := frameLen(len(inline), 0)
	if cs.need = n; !d.admits(head) || !d.hold(c, nil) {
		return d.refuse(c, trace.CloseNoBuffer)
	}
	k := len(cs.over)
	cs.over = slices.Grow(cs.over, head)[:k+head]
	putHead(cs.over[k:], kind, inline, data)
	if len(data) > 0 {
		pool.Keep(buf)
		cs.bufs = append(cs.bufs, heldBuf{buf: buf, at: k + head, n: len(data), reserve: reserve})
	}
	return true
}

// What inPlace queued of a frame.
const (
	sentNone = iota
	sentHead
	sentAll
)

// inPlace queues a frame of data in buf without copying the data: its header and inline bytes go in c's last batch buffer or one from the reserve, its data
// in place (loop.QueueKept). It reports whether it queued the frame, only its head, or nothing.
func (d *Driver) inPlace(c loop.ConnID, kind byte, inline []byte, buf core.IOBuf, data []byte) int {
	pool := d.L.Context().Pool
	head := frameLen(len(inline), 0)
	if b, used, ok := d.L.Tail(c); ok && used+head <= len(pool.Bytes(b)) {
		putHead(pool.Bytes(b)[used:], kind, inline, data)
		d.L.Grow(c, head)
	} else {
		alloc := pool.Alloc
		if kind == kindReserve {
			alloc = pool.AllocReserved
		}
		b, err := alloc(head)
		if err != nil {
			return sentNone
		}
		putHead(pool.Bytes(b), kind, inline, data)
		if !d.L.Queue(c, b, head, true) {
			pool.Free(b)
			return sentNone
		}
	}
	if !d.L.QueueKept(c, buf, 0, len(data)) {
		return sentHead
	}
	return sentAll
}

// holdData holds c with n bytes of buf, a frame's data whose head is queued, first in what
// it waits to queue, or closes c if it may hold no longer.
func (d *Driver) holdData(c loop.ConnID, buf core.IOBuf, n int, reserve bool) bool {
	cs := d.conn(c)
	if cs.need = n; !d.hold(c, nil) {
		return d.refuse(c, trace.CloseNoBuffer)
	}
	d.L.Context().Pool.Keep(buf)
	cs.bufs = append(cs.bufs, heldBuf{buf: buf, n: n, reserve: reserve})
	return true
}

// waiting is the bytes of the frames c holds.
func (cs *conn) waiting() int {
	n := len(cs.over)
	for _, h := range cs.bufs {
		n += h.n - h.off
	}
	return n
}

// peek copies the first bytes of the frames c holds into dst, which waiting must cover.
func (cs *conn) peek(pool core.BufPool, dst []byte) {
	n, at := 0, 0
	for _, h := range cs.bufs {
		n += copy(dst[n:], cs.over[at:h.at])
		n += copy(dst[n:], pool.Bytes(h.buf)[h.off:h.n])
		at = h.at
	}
	copy(dst[n:], cs.over[at:])
}

// consume drops the first k bytes of the frames c holds, at most waiting.
func (cs *conn) consume(pool core.BufPool, k int) {
	for k > 0 {
		if len(cs.bufs) > 0 && cs.bufs[0].at == 0 {
			h := &cs.bufs[0]
			m := min(k, h.n-h.off)
			h.off += m
			k -= m
			if h.off == h.n {
				pool.Release(h.buf)
				cs.bufs = cs.bufs[1:]
			}
			continue
		}
		m := min(k, len(cs.over))
		if len(cs.bufs) > 0 {
			m = min(m, cs.bufs[0].at)
		}
		cs.over = cs.over[m:]
		for i := range cs.bufs {
			cs.bufs[i].at -= m
		}
		k -= m
	}
}

// hold keeps c, which the pool has no buffer for, unread until the loop reads it again in
// holdRetry, with rest of what it read not yet decoded. It reports false, for c to close, once c
// has been held for holdLimit or the heap may not keep rest.
func (d *Driver) hold(c loop.ConnID, rest []byte) bool {
	cs := d.conn(c)
	now := d.L.Context().Now
	if !cs.held {
		cs.held, cs.heldAt = true, now
	}
	if now-cs.heldAt >= holdLimit || len(rest) > 0 && !d.admits(len(rest)) {
		return false
	}
	d.L.Pause(c, now+holdRetry)
	return true
}

// Unread reports whether the connection to peer is held for want of a buffer, so frames the peer sent
// after the one that waits stay unread.
func (d *Driver) Unread(peer core.NodeID) bool {
	i, ok := d.index[peer]
	if !ok || !d.peers[i].up {
		return false
	}
	cs := d.conn(d.peers[i].conn)
	return cs != nil && cs.held
}

// admits reports whether the held connections may keep n bytes more on the Go heap.
func (d *Driver) admits(n int) bool { return d.heldBytes()+n <= maxHeld }

// heldBytes is what the held connections keep on the Go heap.
func (d *Driver) heldBytes() int {
	n := 0
	for i := range d.conns {
		n += cap(d.conns[i].stash) + cap(d.conns[i].over)
	}
	return n
}

// unload queues the frames c holds, and reports whether none is left; it holds c, or closes it once
// held too long.
func (d *Driver) unload(c loop.ConnID) bool {
	cs := d.conn(c)
	over := cs.over
	for cs.waiting() > 0 {
		if d.unloadNext(c) {
			continue
		}
		cs.over = over[:copy(over, cs.over)]
		d.stopAsking(cs)
		if cs.need = core.BlockSize; !d.hold(c, nil) {
			d.fail(c, trace.CloseNoBuffer)
		}
		return false
	}
	cs.over, cs.bufs = nil, nil
	return true
}

// unheard reports whether cs is a dial whose peer's hello was not read yet.
func (d *Driver) unheard(cs *conn) bool { return cs.dialed && !d.peers[cs.peer].known }

// unloadHeard unloads c, a dial whose first frame was read, before it reads on, as what it reads takes
// room of the pool; it reports whether to, and otherwise keeps rest, read and not yet decoded. The wait
// for the hello was no wait for a buffer, so a hold counts from now.
func (d *Driver) unloadHeard(c loop.ConnID, rest []byte) bool {
	cs := d.conn(c)
	if cs == nil {
		return false
	}
	if cs.held = false; d.unload(c) {
		return true
	}
	if cs = d.conn(c); cs == nil || len(rest) == 0 {
		return false
	}
	if !d.admits(len(rest)) {
		d.fail(c, trace.CloseNoBuffer)
		return false
	}
	cs.stash = append(cs.stash, rest...)
	return false
}

// unloadNext queues the next of the frames c holds, reporting whether it could: data in place, and
// the inline bytes before it in a pool buffer as large as the pool's longest free run, or from the
// reserve when a recovery's image waits behind them.
func (d *Driver) unloadNext(c loop.ConnID) bool {
	pool := d.L.Context().Pool
	cs := d.conn(c)
	ahead := len(cs.over)
	if len(cs.bufs) > 0 {
		ahead = cs.bufs[0].at
	}
	if ahead == 0 {
		h := cs.bufs[0]
		if !d.L.QueueKept(c, h.buf, h.off, h.n) {
			return false
		}
		cs.consume(pool, h.n-h.off)
		return true
	}
	k, alloc := min(ahead, batchBytes, pool.LargestFree()), pool.Alloc
	if k == 0 && slices.ContainsFunc(cs.bufs, func(h heldBuf) bool { return h.reserve }) {
		k, alloc = min(ahead, batchBytes), pool.AllocReserved
	}
	if k == 0 {
		return false
	}
	b, err := alloc(k)
	if err != nil {
		return false
	}
	cs.peek(pool, pool.Bytes(b)[:k])
	if !d.L.Queue(c, b, k, true) {
		pool.Free(b)
		return false
	}
	cs.consume(pool, k)
	return true
}
