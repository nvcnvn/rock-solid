package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// LinkRoom is the bytes of writes a chunk client has on their way to one storage loop at most, those of reads it has asked one for,
// and those of copies a primary has on their way to one member: 12 MiB each. The TCP driver closes a link with 32 MiB
// queued and what was on it is lost, so whoever sent more than that again at once would lose it for ever; the rest is for what else
// uses the link: a new session's client beside the last one's, the images a member asks for, peering, Raft and leases.
const LinkRoom = 12 << 20

// linkSend is a message on its way by its request ID, of n bytes in its buffer, 0 for a probe: one its receiver answers at once.
// A primary's copy names its version's member k.
type linkSend struct {
	id core.RequestID
	n  int
	k  int
}

// linkSends is what one side sent on a connection and does not know to have arrived, in order, from sends[head] on, and its bytes,
// of which it has at most room on their way.
type linkSends struct {
	room  int
	sends []linkSend
	head  int
	bytes int
}

// fits reports whether n bytes more have room, as any do on a link with nothing else on its way.
func (l *linkSends) fits(n int) bool { return l.bytes == 0 || l.bytes+n <= l.room }

func (l *linkSends) add(s linkSend) {
	if l.head > 0 && len(l.sends) == cap(l.sends) {
		l.sends, l.head = l.sends[:copy(l.sends, l.sends[l.head:])], 0
	}
	l.sends = append(l.sends, s)
	l.bytes += s.n
}

// arrived takes the answer to send id, a probe or not: a connection keeps order, so what went before id has arrived too.
// It returns those and id, until the next add, or nothing if id was not on its way.
func (l *linkSends) arrived(id core.RequestID, probe bool) []linkSend {
	i := slices.IndexFunc(l.sends[l.head:], func(s linkSend) bool { return s.id == id && (s.n == 0) == probe })
	came := l.sends[l.head : l.head+i+1]
	for _, s := range came {
		l.bytes -= s.n
	}
	if l.head += i + 1; l.head == len(l.sends) {
		l.sends, l.head = l.sends[:0], 0
	}
	return came
}

func (l *linkSends) probing() bool {
	return slices.ContainsFunc(l.sends[l.head:], func(s linkSend) bool { return s.n == 0 })
}
