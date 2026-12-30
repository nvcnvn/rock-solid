package tcp

import (
	"errors"
	"net/netip"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
)

const (
	// goneFor is how long a client with no connection that asks keeps its place, and maxGone the most such places kept.
	goneFor = holdLimit
	maxGone = 1024
)

// errTurn reports a write that waits as another client's turn is before its own.
var errTurn = errors.New("tcp: another client's write has waited longer for a buffer")

// client names a peer in the line: the loop and incarnation of its hello, and the address its connection came from, which it cannot forge.
type client struct {
	id   core.NodeID
	inc  uint64
	from netip.Addr
}

// place is a client's place in the line: the connection that asks for it and the bytes its write needs, or since when none does.
type place struct {
	client
	conn   loop.ConnID
	need   int
	asks   bool
	goneAt core.Tick
}

// line is the clients whose next write waits for a buffer, in the order they get one; front is the connection first in it, if led,
// since frontAt.
type line struct {
	places  []place
	led     bool
	front   loop.ConnID
	frontAt core.Tick
	// goneBy is when the first of the places nobody asks for goes, 0 for none.
	goneBy core.Tick
}

// next is the first place a connection asks for, -1 for none: a client that is gone keeps nobody waiting.
func (l *line) next() int { return slices.IndexFunc(l.places, func(p place) bool { return p.asks }) }

// turn reports whether connection c may take a buffer for a write now.
func (l *line) turn(c loop.ConnID) bool {
	i := l.next()
	return i < 0 || l.places[i].conn == c
}

// join has c ask for need bytes in who's place, its old one if it kept it, else one at the end.
func (l *line) join(who client, c loop.ConnID, need int) {
	i := slices.IndexFunc(l.places, func(p place) bool { return p.client == who })
	if i < 0 {
		i = len(l.places)
		l.places = append(l.places, place{client: who})
	}
	l.places[i].conn, l.places[i].need, l.places[i].asks = c, need, true
}

// expire drops the places nobody asked for in goneFor, once a pass.
func (l *line) expire(now core.Tick) {
	if l.goneBy == 0 || now < l.goneBy {
		return
	}
	l.goneBy = 0
	l.places = slices.DeleteFunc(l.places, func(p place) bool {
		if p.asks {
			return false
		}
		by := p.goneAt + goneFor
		if by > now && (l.goneBy == 0 || by < l.goneBy) {
			l.goneBy = by
		}
		return by <= now
	})
}

// leave keeps c's place for its client while no connection asks for it. Of more than maxGone such places the last of the
// address with the most goes, so nobody drives out another's by leaving many.
func (l *line) leave(c loop.ConnID, now core.Tick) {
	i := l.at(c)
	l.places[i].asks, l.places[i].goneAt = false, now
	if l.goneBy == 0 {
		l.goneBy = now + goneFor
	}
	gone := 0
	for _, p := range l.places {
		if !p.asks {
			gone++
		}
	}
	if gone <= maxGone {
		return
	}
	n, most := map[netip.Addr]int{}, netip.Addr{}
	for _, p := range l.places {
		if !p.asks {
			if n[p.from]++; n[p.from] > n[most] {
				most = p.from
			}
		}
	}
	for i := len(l.places) - 1; i >= 0; i-- {
		if p := &l.places[i]; !p.asks && p.from == most {
			l.places = slices.Delete(l.places, i, i+1)
			return
		}
	}
}

// served takes c, which got its buffer or its time at the front, out of the line, and has the other clients at its address go
// behind everyone else: a host gets one turn a round, however many clients it says it is.
func (l *line) served(c loop.ConnID) {
	i := l.at(c)
	from := l.places[i].from
	l.places = slices.Delete(l.places, i, i+1)
	slices.SortStableFunc(l.places, func(a, b place) int {
		switch {
		case (a.from == from) == (b.from == from):
			return 0
		case a.from == from:
			return 1
		}
		return -1
	})
	l.led = false
}

func (l *line) at(c loop.ConnID) int {
	return slices.IndexFunc(l.places, func(p place) bool { return p.asks && p.conn == c })
}

// stuck reports whether c, which was just refused, has been first in the line for holdLimit with a smaller write behind it: the
// pool may never have the run c needs. Before writes that need as much it stays, or a disk that frees a buffer less often than
// that would serve only those whose time at the front it hits.
func (l *line) stuck(c loop.ConnID, now core.Tick) bool {
	i := l.next()
	if l.places[i].conn != c {
		return false
	}
	if !l.led || l.front != c {
		l.led, l.front, l.frontAt = true, c, now
	}
	return now-l.frontAt >= holdLimit && slices.ContainsFunc(l.places, func(p place) bool { return p.asks && p.need < l.places[i].need })
}

// queueUp puts c, whose write found no buffer, in the line, and reports false, for c to close, once it is stuck at the
// front; it is then behind the others when it comes back.
func (d *Driver) queueUp(c loop.ConnID) bool {
	cs, now := d.conn(c), d.L.Context().Now
	if !cs.waits {
		p := &d.peers[cs.peer]
		d.line.join(client{p.id, p.inc, cs.from}, c, cs.need)
		cs.waits = true
	}
	if !d.line.stuck(c, now) {
		return true
	}
	d.advance(cs)
	return false
}

// advance takes cs out of the line, its turn over, and has the next connection ask at once.
func (d *Driver) advance(cs *conn) {
	d.line.served(cs.id)
	cs.waits, cs.heldAt = false, d.L.Context().Now
	if i := d.line.next(); i >= 0 {
		d.L.Unpause(d.line.places[i].conn)
	}
}

// stopAsking has cs, if in the line, ask no more, its place kept.
func (d *Driver) stopAsking(cs *conn) {
	if cs.waits {
		cs.waits = false
		d.line.leave(cs.id, d.L.Context().Now)
	}
}
