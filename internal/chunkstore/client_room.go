package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// clientLink is a client's connection to a storage loop since its hello.
type clientLink struct {
	peer core.NodeID
	// linkSends is the writes and probes on their way, and asked the bytes of the reads not answered.
	linkSends
	asked int
	// lost is set from the connection's loss until the next request opens another, and one from then until an answer shows that a
	// write arrived: meanwhile one write at most is on its way. A storage loop whose clients wait in line for a buffer longer than it
	// keeps a connection takes one write a turn, so what went behind a second would be lost with it at every turn.
	lost, one bool
	// full and readsFull are set once a pump found no room for a write or a read, which those after it stay behind.
	full, readsFull bool
	// held is the bytes of the requests the last pump found no room for, and since when some have been, 0 for none;
	// probeAt is when a probe is due again.
	held           int
	since, probeAt core.Tick
}

func (c *Client) linkTo(peer core.NodeID) *clientLink {
	if i := slices.IndexFunc(c.links, func(l clientLink) bool { return l.peer == peer }); i >= 0 {
		return &c.links[i]
	}
	return nil
}

// takes reports whether op, of n bytes in its buffer, may go on l now: no request of its kind waits before it, and
// there is room, or nothing else on its way.
func (l *clientLink) takes(op *clientOp, n int) bool {
	if op.kind == KindRead {
		// A read sent again counts as before: a node that restarted may never answer the first send.
		if op.asked && op.peer == l.peer || !l.readsFull && (l.asked == 0 || l.asked+int(op.n) <= l.room) {
			return true
		}
		l.readsFull = true
		l.held += int(op.n)
		return false
	}
	if !l.full && l.fits(n) && !(l.one && l.bytes > 0) {
		return true
	}
	l.full = true
	l.held += n
	return false
}

// unask takes the bytes read op asked for off its link.
func (c *Client) unask(op *clientOp) {
	if !op.asked {
		return
	}
	op.asked = false
	if l := c.linkTo(op.peer); l != nil {
		l.asked -= int(op.n)
	}
}

// probe asks l's storage loop for an answer at once, once a write waits for room, again every ClientRetryAfter while none came: a read
// of no pool, which any chunk replica refuses, and whose refusal says that the writes sent before it arrived. Without one, writes
// that wait at the node, as those of a stopped PG do, would hold the room of all others though they left the link long ago.
func (c *Client) probe(ctx *core.Context, l *clientLink, out *ClientOutput) {
	if !l.full || ctx.Now < l.probeAt && l.probing() {
		return
	}
	id := c.readID()
	c.frame = AppendRead(c.frame[:0], &Read{ID: id, PG: PGFields{Interval: 1}, Len: core.BlockSize})
	c.emit(l.peer, core.NoBuf, out)
	l.add(linkSend{id: id})
	l.probeAt = ctx.Now + ClientRetryAfter
}

// Held calls f with each storage loop that requests wait to be sent to, as as many bytes as LinkRoom are on their
// way: how many bytes wait, and since when some have.
func (c *Client) Held(f func(peer core.NodeID, bytes int, since core.Tick)) {
	for i := range c.links {
		if l := &c.links[i]; l.held > 0 {
			f(l.peer, l.held, l.since)
		}
	}
}
