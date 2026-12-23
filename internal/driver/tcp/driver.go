package tcp

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	// batchBytes is the largest pool buffer a connection's frames are gathered into, one writev
	// frame each: a new one is the bytes already queued on the connection, at least firstBatch,
	// or just the frame when the pool has no more.
	batchBytes = 512 << 10
	firstBatch = 64 << 10
	// holdRetry is how often a held connection asks the pool again, and holdLimit how long it is
	// held, nothing read or decoded, before it closes, as is a frame of which nothing more comes: under the kernel's limit for unacknowledged data, which since Linux
	// 5.11 also ends the peer's side once our window has stayed shut that long, so the hold ends
	// here as no_buffer rather than there as a timeout counted as a break, even with ctx.Now
	// slewed 22.6% slow (8 s × 1.226 < 10 s).
	holdRetry = core.Tick(10_000)
	holdLimit = core.PeerTimeout * 8 / 10
	// tightFor is how long after a hold a read takes no more than copyMax ahead of its frame, so many
	// more links can wait with what they read ahead within maxHeld.
	tightFor = core.Tick(1_000_000)
	// maxHeld bounds the bytes all of a driver's held connections keep on the Go heap.
	maxHeld = 4 << 20
	// maxQueued is the bytes queued on one connection at which a send ends it, so it holds at most
	// that and one frame: above the loop's default 16 MiB queue cap and one pass's 4 MiB of client
	// reads, so a peer that keeps reading is never lost.
	maxQueued = 32 << 20
	// acceptBudget is the most connections one Accept takes.
	acceptBudget = 64
	// firstBackoff and maxBackoff bound the wait after a failed dial or accept, which doubles
	// per failure.
	firstBackoff = core.Tick(10_000)
	maxBackoff   = core.Tick(1_000_000)
)

// Config sets up a driver.
type Config struct {
	// Self is the loop the driver serves.
	Self core.NodeID
	// Dial opens a non-blocking stream to peer's loop, connected or connecting.
	Dial func(peer core.NodeID) (int, error)
	// Seed seeds the driver's backoff jitter and names its incarnation, so it must differ
	// between the loop's starts.
	Seed uint64
	// Share is the bytes of the pool past which the data of messages it bounds takes no more, for one that starts
	// with inline, 0 for one it does not bound, and nil for no bound: its connection is then held, as when the pool
	// has no buffer.
	Share func(inline []byte) int
}

// Driver is a loop's network driver: one connection per peer loop, opened on demand by the first
// send to it or accepted from it, every message checksummed and gathered into the connection's
// batch buffer. Any transport error closes the connection and delivers one PeerLost for its
// peer, and a send to a peer that cannot be reached delivers one by the next pass.
type Driver struct {
	// L is the loop the driver serves, set before its first pass.
	L *loop.Loop
	// breaks are when a connection this side dialed broke after its peer's hello, once the peer
	// named the same incarnation again, the newest maxBreaks within breakWindow, oldest first.
	breaks []linkBreak
	// closes are each peer loop's connection's last close, why and when, and its no_buffer closes.
	closes []linkClose
	cfg    Config
	rand   *core.Rand
	inc    uint64
	index  map[core.NodeID]int
	peers  []peer
	conns  []conn
	// heldLast is when a connection last waited for a buffer, and stallAt when endStalled next looks, 0 for never.
	heldLast, stallAt core.Tick

	lost  []int
	frees []core.IOBuf
	// acceptFails counts the accepts failed in a row on a lasting error.
	acceptFails int
	ev          core.Event
	f           frame
	hello       [helloLen]byte
	// sendUnestablished, a planted bug, queues an Established send behind a connect.
	sendUnestablished bool
}

// peer is a peer loop: its connection while one is up, whether this side dialed it, the
// incarnation the peer named in its hello on it, if heard, the address an accepted connection
// came from, the backoff after failed dials, and when a connection this side dialed broke after
// its hello, while the peer has not named an incarnation since; and the sends lost for want of a
// connection, the newest's time, and the last dial's error, nil once one succeeds.
type peer struct {
	id      core.NodeID
	from    netip.Addr
	conn    loop.ConnID
	up      bool
	dialed  bool
	known   bool
	inc     uint64
	fails   int
	retryAt core.Tick
	lost    bool
	broken  bool
	brokeAt core.Tick

	sendsLost  uint64
	sendLostAt core.Tick
	dialErr    error
}

// conn is a connection's state: its ID, its peer's index once named, -1 before, the address an
// accepted one came from, and its decoder.
type conn struct {
	id     loop.ConnID
	from   netip.Addr
	open   bool
	listen bool
	fd     int
	peer   int
	dialed bool
	dec    decoder
	// moved is when bytes of a partial frame were last read, or c last stopped waiting for a buffer.
	moved core.Tick
	// held is set while c waits for a buffer, since heldAt or the last bytes read or decoded since: stash is what was read but not yet
	// decoded; the frames sent since and not yet queued are over, their heads and inline bytes,
	// and bufs, their data; need is the run it waits for.
	held   bool
	heldAt core.Tick
	stash  []byte
	over   []byte
	bufs   []heldBuf
	need   int
}

// heldBuf is a held frame's data, left in the pool buffer it was sent from, which the driver keeps
// (Pool.Keep) until it is queued: bytes off to n of buf, which go after the first at bytes of over;
// reserve marks a recovery's image.
type heldBuf struct {
	buf        core.IOBuf
	at, off, n int
	reserve    bool
}

// New makes a driver; set L before the loop's first pass.
func New(cfg Config) *Driver {
	r := core.NewRand(cfg.Seed)
	return &Driver{cfg: cfg, rand: r, inc: r.Uint64(), index: map[core.NodeID]int{}}
}

// Listen hands the loop fd, a non-blocking listening socket whose connections the driver accepts.
func (d *Driver) Listen(fd int) error {
	c, err := d.L.AddListener(fd)
	if err != nil {
		return err
	}
	d.add(c, conn{listen: true, fd: fd, peer: -1})
	return nil
}

// add records cs as c's state, c being a connection the loop just added.
func (d *Driver) add(c loop.ConnID, cs conn) {
	for len(d.conns) <= c.Slot() {
		d.conns = append(d.conns, conn{peer: -1})
	}
	cs.id, cs.open, cs.dec.share = c, true, d.cfg.Share
	d.conns[c.Slot()] = cs
}

// conn is c's state, nil once c is closed, whether or not its slot holds a newer connection.
func (d *Driver) conn(c loop.ConnID) *conn {
	if c.Slot() >= len(d.conns) {
		return nil
	}
	cs := &d.conns[c.Slot()]
	if !cs.open || cs.id != c {
		return nil
	}
	return cs
}

func (d *Driver) peer(id core.NodeID) int {
	i, ok := d.index[id]
	if !ok {
		i = len(d.peers)
		d.index[id] = i
		d.peers = append(d.peers, peer{id: id})
	}
	return i
}

// accept is cloexecAccept, which tests replace to fail it.
var accept = cloexecAccept

// Accept takes the connections waiting on listener c, each nameless until its hello. An error
// that lasts while connections wait, such as running out of descriptors, pauses the listener
// for a backoff, as a failed dial does, rather than waking the loop every pass.
func (d *Driver) Accept(c loop.ConnID) {
	lfd := d.conns[c.Slot()].fd
	for range acceptBudget {
		fd, sa, err := accept(lfd)
		switch err {
		case nil:
			d.acceptFails = 0
		case unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM:
			d.L.Pause(c, d.wait(&d.acceptFails))
			return
		case unix.ECONNABORTED, unix.EINTR:
			continue
		default:
			return
		}
		// A unix socket, as stepped tests accept, has no Nagle to turn off.
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
		if unix.SetNonblock(fd, true) != nil {
			_ = unix.Close(fd)
			continue
		}
		id, err := d.L.AddConn(fd, true)
		if err != nil {
			_ = unix.Close(fd)
			return
		}
		d.L.Own(id)
		d.add(id, conn{fd: fd, peer: -1, from: addrOf(sa)})
	}
}

func addrOf(sa unix.Sockaddr) netip.Addr {
	switch a := sa.(type) {
	case *unix.SockaddrInet4:
		return netip.AddrFrom4(a.Addr)
	case *unix.SockaddrInet6:
		return netip.AddrFrom16(a.Addr).Unmap()
	}
	return netip.Addr{}
}

// Peers calls visit with each peer whose connection is up and was accepted, and the address it came from.
func (d *Driver) Peers(visit func(id core.NodeID, from netip.Addr)) {
	for _, p := range d.peers {
		if p.up && !p.dialed && p.from.IsValid() {
			visit(p.id, p.from)
		}
	}
}

// Read reads c's frames until none wait or c's read budget for the pass is spent: a hello names
// its peer, and each message becomes a NetRecv. scratch is the read-ahead the decoder reads small
// frames into. A bad frame closes c. A held c first queues its frames sent meanwhile and decodes
// what it read before, and is held again, unread, while the pool still has no buffer for them.
func (d *Driver) Read(c loop.ConnID, scratch []byte) {
	pool := d.L.Context().Pool
	cs := d.conn(c)
	if cs == nil || !d.unload(c) {
		return
	}
	now := d.L.Context().Now
	if d.heldLast != 0 && now-d.heldLast < tightFor {
		scratch = scratch[:min(copyMax, len(scratch))]
	}
	stash := cs.stash
	in := stash
	cs.stash = nil
	for more := true; ; {
		cs := d.conn(c)
		if cs == nil {
			return
		}
		ok, err := cs.dec.take(pool, &in, &d.f)
		switch {
		case err == ErrFrame || err == ErrChecksum:
			d.fail(c, trace.CloseBadFrame)
			return
		case err != nil:
			cs.need = cs.dec.need()
			if d.hold(c, in) {
				d.conns[c.Slot()].stash = append(stash[:0], in...)
			} else {
				d.fail(c, trace.CloseNoBuffer)
			}
			return
		case ok:
			cs.heldAt = now
			d.onFrame(c)
			continue
		case !more:
			if cs.held {
				cs.held, cs.moved = false, now
			}
			if cs.dec.data != core.NoBuf && d.stallAt == 0 {
				d.stallAt = now + holdLimit
			}
			return
		}
		v, size := cs.dec.space(pool, scratch)
		n, ended := d.L.Readv(c, v)
		if ended {
			d.Closed(c)
			return
		}
		if n > 0 {
			cs.heldAt, cs.moved = now, now
		}
		in = scratch[:cs.dec.read(n)]
		more = n == size
	}
}

func (d *Driver) onFrame(c loop.ConnID) {
	cs := &d.conns[c.Slot()]
	switch {
	case d.f.kind == kindHello:
		d.named(c)
	case cs.peer < 0 || cs.dialed && !d.peers[cs.peer].known:
		if d.f.data != core.NoBuf {
			d.L.Context().Pool.Free(d.f.data)
		}
		d.fail(c, trace.CloseBadFrame)
	default:
		d.ev = core.Event{Kind: core.EvNetRecv, Peer: d.peers[cs.peer].id}
		d.ev.Msg.Len = uint16(copy(d.ev.Msg.Body[:], d.f.inline))
		d.ev.Msg.Buf = d.f.data
		d.deliver(&d.ev)
	}
}

// named takes c's hello. A dialed connection's must name the loop dialed. An accepted one makes c
// its peer's connection in place of an older one, whose PeerLost follows, unless both sides
// dialed at once and this side's address is the lower: then its own dial stands and c is
// refused, so both sides keep the same connection. A dial at once is one whose hello is not yet
// heard or named the same incarnation; a peer that restarted names another.
func (d *Driver) named(c loop.ConnID) {
	cs := &d.conns[c.Slot()]
	id, inc := getHello(d.f.inline)
	if cs.dialed {
		p := &d.peers[cs.peer]
		if p.id != id || p.known || p.conn != c {
			d.fail(c, trace.CloseBadFrame)
			return
		}
		d.rehello(p, inc)
		p.known, p.inc, p.fails, p.retryAt = true, inc, 0, 0
		return
	}
	if cs.peer >= 0 {
		d.fail(c, trace.CloseBadFrame)
		return
	}
	i := d.peer(id)
	p := &d.peers[i]
	old, replace := p.conn, p.up
	if replace && p.dialed && (!p.known || p.inc == inc) && less(d.cfg.Self, id) {
		d.fail(c, trace.CloseReplaced)
		return
	}
	cs.peer = i
	if !d.send(c, kindHello, putHello(d.hello[:], d.cfg.Self, d.inc), core.NoBuf) {
		d.forgetIdle(i)
		return
	}
	p = &d.peers[i]
	d.rehello(p, inc)
	p.conn, p.up, p.dialed, p.known, p.inc, p.fails, p.retryAt, p.from = c, true, false, true, inc, 0, 0, d.conns[c.Slot()].from
	if replace {
		d.closing(id, trace.CloseReplaced, 0, 0)
		d.L.Close(old)
		d.drop(&d.conns[old.Slot()])
		d.ev = core.Event{Kind: core.EvPeerLost, Peer: id}
		d.deliver(&d.ev)
	}
}

func less(a, b core.NodeID) bool {
	return a.Node < b.Node || a.Node == b.Node && a.Loop < b.Loop
}

// Closed reports c ended by the loop: an EOF, a reset or a failed write.
func (d *Driver) Closed(c loop.ConnID) {
	e := d.L.Ended(c)
	why := trace.CloseError
	switch e {
	case 0:
		why = trace.ClosePeer
	case unix.ECONNRESET, unix.EPIPE:
		why = trace.CloseReset
	case unix.ETIMEDOUT:
		why = trace.CloseTimeout
	}
	d.closed(c, true, why, e)
}

// fail closes c for a transport error the driver found.
func (d *Driver) fail(c loop.ConnID, why trace.Close) {
	d.L.Close(c)
	d.closed(c, true, why, 0)
}

// closed forgets c, discarding a partial frame, and, when c was its peer's connection, delivers
// the peer's PeerLost now, or when deliver is false by the next pass. A dial that ends before
// its peer's hello starts or lengthens the peer's backoff. A peer that dialed in, which this side
// never dialed since, is forgotten with its PeerLost, now or by the next pass, so peers that
// connect once under fresh IDs, as the operator's command line does, leave nothing behind. A
// close for one of this side's limits (no buffer, too big, queue full) is no break of the link. The
// close of a peer's connection is recorded with why and its errno when this side dialed it or
// closed it for a limit of its own; as for breaks, the dialing side records the others.
func (d *Driver) closed(c loop.ConnID, deliver bool, why trace.Close, errno unix.Errno) {
	cs := d.conn(c)
	if cs == nil {
		return
	}
	i, need := cs.peer, cs.need
	d.drop(cs)
	if i < 0 {
		return
	}
	p := &d.peers[i]
	if !p.up || p.conn != c {
		return
	}
	if p.dialed || why.Own() {
		d.closing(p.id, why, errno, need)
	}
	if p.dialed && p.known && why != trace.CloseNoBuffer && !why.OverLimit() {
		p.broken, p.brokeAt = true, d.L.Context().Now
	}
	p.up = false
	if p.dialed && !p.known {
		d.backoff(p)
	}
	if deliver {
		d.ev = core.Event{Kind: core.EvPeerLost, Peer: p.id}
		d.forgetIdle(i)
		d.deliver(&d.ev)
		return
	}
	d.lose(i)
}

// drop forgets cs, its partial frame and the frames it holds.
func (d *Driver) drop(cs *conn) {
	pool := d.L.Context().Pool
	cs.dec.reset(pool)
	for _, h := range cs.bufs {
		pool.Release(h.buf)
	}
	*cs = conn{peer: -1}
}

// linkClose is a peer loop's connection's last close: why, its errno and when; and its closes for
// no_buffer while its closes came within breakWindow of each other, when the last was and the
// pool run its frame waited for; and the same for its closes over a limit.
type linkClose struct {
	peer    core.NodeID
	why     trace.Close
	errno   unix.Errno
	at      core.Tick
	noBufs  uint32
	noBufAt core.Tick
	need    int
	overs   uint32
	overAt  core.Tick
}

// closing records the close of peer's connection, in the recorder too, keeping the newest
// maxBreaks peers' within breakWindow; a no_buffer close's frame waited for a run of need bytes.
func (d *Driver) closing(peer core.NodeID, why trace.Close, errno unix.Errno, need int) {
	now := d.L.Context().Now
	d.L.Note(trace.Record{Name: trace.EvLinkClosed, Fields: [trace.MaxFields]uint64{trace.Peer(peer), uint64(why), uint64(errno)}})
	next := linkClose{peer: peer, why: why, errno: errno, at: now}
	if i := slices.IndexFunc(d.closes, func(c linkClose) bool { return c.peer == peer && now-c.at <= breakWindow }); i >= 0 {
		next.noBufs, next.noBufAt, next.need = d.closes[i].noBufs, d.closes[i].noBufAt, d.closes[i].need
		next.overs, next.overAt = d.closes[i].overs, d.closes[i].overAt
	}
	if why.OverLimit() {
		next.overs, next.overAt = next.overs+1, now
	}
	if why == trace.CloseNoBuffer {
		next.noBufs, next.noBufAt, next.need = next.noBufs+1, now, need
	}
	d.closes = slices.DeleteFunc(d.closes, func(c linkClose) bool { return c.peer == peer || now-c.at > breakWindow })
	if len(d.closes) == maxBreaks {
		d.closes = slices.Delete(d.closes, 0, 1)
	}
	d.closes = append(d.closes, next)
}

// breakWindow is how far back Breaks counts.
const breakWindow = core.Tick(3_600_000_000)

// maxBreaks bounds the breaks kept; a peer past it is lossy already.
const maxBreaks = 64

type linkBreak struct {
	peer core.NodeID
	at   core.Tick
}

// rehello takes a hello naming inc from peer p: a break of p's last connection counts if p names
// the incarnation it named before, and never if p restarted.
func (d *Driver) rehello(p *peer, inc uint64) {
	if !p.broken {
		return
	}
	p.broken = false
	if p.inc != inc {
		return
	}
	now := d.L.Context().Now
	d.breaks = slices.DeleteFunc(d.breaks, func(b linkBreak) bool { return now-b.at > breakWindow })
	i, _ := slices.BinarySearchFunc(d.breaks, p.brokeAt, func(b linkBreak, at core.Tick) int { return cmp.Compare(b.at, at) })
	d.breaks = slices.Insert(d.breaks, i, linkBreak{p.id, p.brokeAt})
	if len(d.breaks) > maxBreaks {
		d.breaks = slices.Delete(d.breaks, 0, 1)
	}
}

// Link is a peer node's link as a loop's driver saw it: its breaks within the last hour, the most
// any one of the node's loops had, since one fault breaks every loop's connection at once; and the
// age of the newest break, Broke; and the newest close the driver recorded within the hour of a
// connection to one of them, why, its errno and its age, Why CloseNone for none; and while a
// connection to it is held for a buffer, how long it has been, Held, and the bytes waiting
// meanwhile, HeldBytes, of which HeldReserve is a recovery's image; and its connections this side closed for no_buffer while their
// closes came within the hour of each other, NoBuffer, and the newest's age, NoBufferAge, and those it closed for more than a link
// holds or a message carries, OverLimit and OverLimitAge; and the
// sends its loops lost for want of a connection since the driver started, SendsLost, the newest's
// age, SendLostAge, and why the last dial failed.
type Link struct {
	Node        uint32
	Lost        uint32
	Broke       core.Tick
	Why         trace.Close
	Errno       unix.Errno
	Age         core.Tick
	Held        core.Tick
	HeldBytes   int
	HeldReserve int

	NoBuffer    uint32
	NoBufferAge core.Tick

	OverLimit    uint32
	OverLimitAge core.Tick

	SendsLost   uint64
	SendLostAge core.Tick
	DialErr     error
}

// Reason is why the link's connection last closed, with its errno's name when it has one.
func (l *Link) Reason() string {
	if l.Errno != 0 {
		return l.Why.String() + " " + unix.ErrnoName(l.Errno)
	}
	return l.Why.String()
}

// SendLostWhy is why the link's last lost send found no connection: the last dial's errno name,
// the dialer's own error, hello_not_queued when it connected but could not queue its hello, or
// dial_backoff when the dial before it reached the peer.
func (l *Link) SendLostWhy() string {
	var e unix.Errno
	switch {
	case l.DialErr == nil:
		return "dial_backoff"
	case errors.As(l.DialErr, &e):
		return unix.ErrnoName(e)
	}
	return l.DialErr.Error()
}

// Starved is the loop's closes for no_buffer, summed over its peer loops whose closes came within
// the hour of each other, the newest's age and the pool run its frame waited for, n 0 for none.
func (d *Driver) Starved() (n uint32, age core.Tick, need int) {
	now := d.L.Context().Now
	for _, c := range d.closes {
		if now-c.at > breakWindow || c.noBufs == 0 {
			continue
		}
		if n == 0 || now-c.noBufAt < age {
			age, need = now-c.noBufAt, c.need
		}
		n += c.noBufs
	}
	return n, age, need
}

// Links calls f with each peer node whose link broke or closed, or lost a send, within the last
// hour, or is held now. A break
// counts only once the peer loop answers again under the same incarnation, so a node that
// stopped or restarted counts none.
func (d *Driver) Links(f func(Link)) {
	now := d.L.Context().Now
	var links []Link
	at := func(node uint32) *Link {
		i := slices.IndexFunc(links, func(l Link) bool { return l.Node == node })
		if i < 0 {
			links, i = append(links, Link{Node: node}), len(links)
		}
		return &links[i]
	}
	counted := make(map[core.NodeID]uint32)
	for _, b := range d.breaks {
		if age := now - b.at; age <= breakWindow {
			counted[b.peer]++
			l := at(b.peer.Node)
			l.Lost, l.Broke = max(l.Lost, counted[b.peer]), age
		}
	}
	for _, c := range d.closes {
		if age := now - c.at; age <= breakWindow {
			l := at(c.peer.Node)
			if l.Why == trace.CloseNone || age < l.Age {
				l.Why, l.Errno, l.Age = c.why, c.errno, age
			}
			if c.noBufs != 0 && (l.NoBuffer == 0 || now-c.noBufAt < l.NoBufferAge) {
				l.NoBufferAge = now - c.noBufAt
			}
			l.NoBuffer += c.noBufs
			if c.overs != 0 && (l.OverLimit == 0 || now-c.overAt < l.OverLimitAge) {
				l.OverLimitAge = now - c.overAt
			}
			l.OverLimit += c.overs
		}
	}
	for i := range d.conns {
		if c := &d.conns[i]; c.open && c.held && c.peer >= 0 {
			l := at(d.peers[c.peer].id.Node)
			l.Held, l.HeldBytes = max(l.Held, now-c.heldAt), l.HeldBytes+len(c.stash)+c.waiting()
			for _, h := range c.bufs {
				if h.reserve {
					l.HeldReserve += h.n - h.off
				}
			}
		}
	}
	for _, p := range d.peers {
		if age := now - p.sendLostAt; p.sendsLost != 0 && age <= breakWindow {
			l := at(p.id.Node)
			if l.SendsLost == 0 || age < l.SendLostAge {
				l.SendLostAge, l.DialErr = age, p.dialErr
			}
			l.SendsLost += p.sendsLost
		}
	}
	for _, l := range links {
		f(l)
	}
}

// forgetIdle forgets peer i if it dialed in and this side never dialed it, and it has no
// connection and no PeerLost waiting.
func (d *Driver) forgetIdle(i int) {
	if p := &d.peers[i]; !p.up && !p.dialed && !p.lost {
		d.forget(i)
	}
}

// forget drops peer i, which no connection names and no PeerLost waits on, moving the last peer
// into its place.
func (d *Driver) forget(i int) {
	last := len(d.peers) - 1
	delete(d.index, d.peers[i].id)
	if i != last {
		d.peers[i] = d.peers[last]
		d.index[d.peers[i].id] = i
		for k := range d.conns {
			if d.conns[k].peer == last {
				d.conns[k].peer = i
			}
		}
		for k, j := range d.lost {
			if j == last {
				d.lost[k] = i
			}
		}
	}
	d.peers = d.peers[:last]
}

func (d *Driver) backoff(p *peer) { p.retryAt = d.wait(&p.fails) }

// wait counts one more failure in a row in fails and returns when to try again.
func (d *Driver) wait(fails *int) core.Tick {
	w := min(firstBackoff<<min(*fails, 16), maxBackoff)
	*fails++
	return d.L.Context().Now + w/2 + core.Tick(d.rand.Below(uint64(w/2)+1))
}

// lose queues one PeerLost for peer i, delivered by the next Flush.
func (d *Driver) lose(i int) {
	if !d.peers[i].lost {
		d.peers[i].lost = true
		d.lost = append(d.lost, i)
	}
}

// deliver hands ev to the loop once every Reply buffer sent is freed: no action of an output is
// left to execute when a driver may deliver.
func (d *Driver) deliver(ev *core.Event) {
	d.free()
	d.L.Deliver(ev)
}

func (d *Driver) free() {
	if len(d.frees) == 0 {
		return
	}
	slices.SortFunc(d.frees, func(a, b core.IOBuf) int {
		return cmp.Or(cmp.Compare(a.Slot, b.Slot), cmp.Compare(a.Gen, b.Gen))
	})
	pool := d.L.Context().Pool
	for _, b := range slices.Compact(d.frees) {
		pool.Free(b)
	}
	d.frees = d.frees[:0]
}

// Execute sends a NetSend on its peer's connection, dialing one if there is none and the peer is
// not in backoff; a send that cannot go out delivers its peer's PeerLost by the next pass. An
// Established send goes only on a connection whose peer's hello was heard: on one still
// connecting it is dropped, as a send lost on the way, since it would be written once the connect
// completes, maybe to another start of the peer. A
// Reply's buffer is freed once every action of its output has run, since one buffer may go to
// several peers. A send to the driver's own loop is its machine's bug.
func (d *Driver) Execute(a *core.Action) {
	if a.Kind != core.ActNetSend || a.Peer == d.cfg.Self {
		panic(fmt.Sprintf("tcp: loop %v's network driver executes no %+v", d.cfg.Self, *a))
	}
	if a.Msg.Buf != core.NoBuf && a.Reply {
		d.frees = append(d.frees, a.Msg.Buf)
	}
	i := d.peer(a.Peer)
	p := &d.peers[i]
	if !p.up && !d.dial(i) {
		d.peers[i].sendsLost++
		d.peers[i].sendLostAt = d.L.Context().Now
		d.lose(i)
		return
	}
	if a.Established && !d.peers[i].known && !d.sendUnestablished {
		return
	}
	c, kind := d.peers[i].conn, byte(kindMsg)
	if a.Reserve && a.Msg.Buf != core.NoBuf {
		kind = kindReserve
	}
	if !d.send(c, kind, a.Msg.Inline(), a.Msg.Buf) {
		d.lose(i)
	}
}

// dial opens a connection to peer i and queues its hello, unless the peer is in backoff.
func (d *Driver) dial(i int) bool {
	p := &d.peers[i]
	if d.L.Context().Now < p.retryAt {
		return false
	}
	p.dialed = true
	fd, err := d.cfg.Dial(p.id)
	p.dialErr = err
	if err != nil {
		d.backoff(p)
		return false
	}
	c, err := d.L.AddConn(fd, true)
	if err != nil {
		_ = unix.Close(fd)
		p.dialErr = err
		d.backoff(p)
		return false
	}
	d.L.Own(c)
	d.add(c, conn{fd: fd, peer: i, dialed: true})
	p = &d.peers[i]
	p.conn, p.up, p.dialed, p.known = c, true, true, false
	if !d.send(c, kindHello, putHello(d.hello[:], d.cfg.Self, d.inc), core.NoBuf) {
		d.peers[i].dialErr = errHelloNotQueued
		return false
	}
	return true
}

// errHelloNotQueued is why a dial that connected lost its send: the connection took no hello.
var errHelloNotQueued = errors.New("hello_not_queued")

// refuse closes c for a limit of this side's, its PeerLost deferred, and reports false.
func (d *Driver) refuse(c loop.ConnID, why trace.Close) bool {
	d.L.Close(c)
	d.closed(c, false, why, 0)
	return false
}

// Flush frees the Reply buffers sent and delivers the PeerLost events Execute deferred; those
// their handlers defer wait for the next pass.
func (d *Driver) Flush() bool {
	d.free()
	d.endStalled()
	n := len(d.lost)
	for k := range n {
		i := d.lost[k]
		p := &d.peers[i]
		p.lost = false
		d.ev = core.Event{Kind: core.EvPeerLost, Peer: p.id}
		d.forgetIdle(i)
		d.deliver(&d.ev)
	}
	d.lost = d.lost[:copy(d.lost, d.lost[n:])]
	return len(d.lost) > 0
}

// endStalled closes each connection whose frame has a buffer but got no byte for holdLimit: its peer's process
// stopped inside the frame while its kernel answers keepalives, so no timeout of the socket's ends it. A process stopped itself finds the bytes
// that came meanwhile first, as a pass reads before its Flush, and a connection held is hold's to end. The passes a
// loop makes for its own timers, one a second or more, are the ones that look.
func (d *Driver) endStalled() {
	now := d.L.Context().Now
	if d.stallAt == 0 || now < d.stallAt {
		return
	}
	d.stallAt = 0
	for i := range d.conns {
		cs := &d.conns[i]
		switch {
		case !cs.open || cs.dec.data == core.NoBuf:
		case !cs.held && now-cs.moved >= holdLimit:
			d.fail(cs.id, trace.CloseStalled)
		default:
			at := now + holdLimit
			if !cs.held {
				at = cs.moved + holdLimit
			}
			if d.stallAt == 0 || at < d.stallAt {
				d.stallAt = at
			}
		}
	}
}
