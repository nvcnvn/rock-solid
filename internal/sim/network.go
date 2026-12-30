package sim

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// conn is a connection between two loops, as TCP keeps one: each direction delivers in order, and once
// a message on it is lost it loses everything until it fails, which each end learns from one PeerLost.
type conn struct {
	id     uint64
	ends   [2]core.NodeID
	done   [2]bool
	broken bool
}

// link is a one-way path between two nodes: a partition when in cuts, an added delay when in queues.
type link struct {
	from, to uint32
	d        core.Tick
}

func (c *conn) end(id core.NodeID) int {
	switch id {
	case c.ends[0]:
		return 0
	case c.ends[1]:
		return 1
	}
	return -1
}

// Detach copies node id's buffer b into every send of it still in the network, so the node may
// free b while a send of it is on its way, as a client that sent a request again does on the first
// answer to either send; a real driver keeps (Pool.Keep) a buffer it has still to write.
func (s *Scheduler) Detach(id uint32, b core.IOBuf) {
	n := s.nodes[id]
	for i := range s.items {
		it := &s.items[i]
		if it.kind == ChooseDeliver && it.from.Node == id && it.fromGen == n.gen && it.data == nil && it.act.Msg.Buf == b {
			it.data = slices.Clone(n.pool.Bytes(b))
		}
	}
}

// DetachPeer copies out what loop from has on its way to loop peer on any connection, and what its
// pass under way has still to send there, freeing its reply buffers, as Detach does for one buffer:
// at a PeerLost, whichever connection ended, from may free all it sent peer. A pass that takes a
// PeerLost detaches its sends itself; a machine that queues its events calls this as it takes one.
func (s *Scheduler) DetachPeer(from, peer core.NodeID) {
	n := s.nodes[from.Node]
	for i, acts := range n.loops[from.Loop].spent.kept {
		n.loops[from.Loop].spent.kept[i] = slices.DeleteFunc(acts, func(a core.Action) bool {
			mine := a.Kind == core.ActNetSend && a.Peer == peer
			if mine {
				n.absorb(from.Loop, []core.Action{a})
			}
			return mine
		})
	}
	for i := range s.conns {
		if c := &s.conns[i]; c.end(from) >= 0 && c.end(peer) >= 0 {
			s.keepSent(c, c.end(from))
		}
	}
}

// Partition loses every message node a sends to node b from now, and every one b sends to a unless oneWay, until Heal.
func (s *Scheduler) Partition(a, b uint32, oneWay bool) {
	if s.faults != nil {
		s.faults.Record(0, 0, int(a), "node %d is cut off from node %d (one way %v)", a, b, oneWay)
		s.faults.Record(0, 0, int(b), "node %d is cut off from node %d (one way %v)", b, a, oneWay)
	}
	s.cuts = append(s.cuts, link{from: a, to: b})
	if !oneWay {
		s.cuts = append(s.cuts, link{from: b, to: a})
	}
}

// Heal ends every partition between nodes a and b; a connection already broken stays broken until it fails.
func (s *Scheduler) Heal(a, b uint32) {
	if s.faults != nil {
		s.faults.Record(0, 0, int(a), "node %d's link to node %d heals", a, b)
		s.faults.Record(0, 0, int(b), "node %d's link to node %d heals", b, a)
	}
	s.cuts = slices.DeleteFunc(s.cuts, func(c link) bool { return c.from == a && c.to == b || c.from == b && c.to == a })
}

// StopFaults starts a run's quiet period at the time it returns: the scheduler draws no more crash,
// reboot, pause, partition, drop, duplicate, late copy or clock fault, and every partition and queue heals.
// Nodes down or paused come back at their own times, and broken connections fail as they would.
func (s *Scheduler) StopFaults() core.Tick {
	s.set.CrashDen, s.set.RebootDen, s.set.PauseDen, s.set.PartitionDen, s.set.DropDen, s.set.DupDen, s.set.ClockDen, s.late.den = 0, 0, 0, 0, 0, 0, 0, 0
	s.cuts, s.queues = s.cuts[:0], s.queues[:0]
	return s.now
}

// Queue holds every message node from sends to node to for d beyond the network's delay, one way only, as a congested queue on that path does.
func (s *Scheduler) Queue(from, to uint32, d core.Tick) {
	s.queues = slices.DeleteFunc(s.queues, func(q link) bool { return q.from == from && q.to == to })
	if d > 0 {
		s.queues = append(s.queues, link{from: from, to: to, d: d})
	}
}

// Cut reports whether a partition loses every message node from sends to node to.
func (s *Scheduler) Cut(from, to uint32) bool { return s.cut(from, to) }

func (s *Scheduler) cut(from, to uint32) bool {
	return slices.ContainsFunc(s.cuts, func(c link) bool { return c.from == from && c.to == to })
}

func (s *Scheduler) queued(from, to uint32) core.Tick {
	for _, q := range s.queues {
		if q.from == from && q.to == to {
			return q.d
		}
	}
	return 0
}

// send puts a NetSend from loop l of n on its connection, or loses it.
func (s *Scheduler) send(n *Node, l uint32, a *core.Action) {
	if a.Msg.Buf != core.NoBuf && !n.pool.Valid(a.Msg.Buf) {
		panic(fmt.Sprintf("sim: loop %d.%d sends buffer %+v, which its pool does not hold", n.id, l, a.Msg.Buf))
	}
	from := core.NodeID{Node: n.id, Loop: l}
	if a.Peer == from {
		b := a.Msg.Inline()
		panic(fmt.Sprintf("sim: loop %d.%d sends to itself, which a driver refuses: % x", n.id, l, b[:min(len(b), 16)]))
	}
	it := item{kind: ChooseDeliver, node: a.Peer.Node, loop: a.Peer.Loop, act: *a, from: from, fromGen: n.gen, msgType: trace.MsgType(&a.Msg, n.msgType),
		reserve: a.Reserve && a.Msg.Buf != core.NoBuf}
	c := s.connect(from, a.Peer)
	it.conn = c.id
	switch {
	case c.broken:
		s.lose(&it)
	case !s.takes(a.Peer) || c.ends[0] == from && s.unlisted(a.Peer) || s.cut(n.id, a.Peer.Node) || s.chance(s.set.DropNum, s.set.DropDen):
		if s.faults != nil && s.takes(a.Peer) && !(c.ends[0] == from && s.unlisted(a.Peer)) && !s.cut(n.id, a.Peer.Node) {
			s.faults.Record(0, 0, int(a.Peer.Node), "node %d's %s to node %d is dropped", n.id, msgName(it.msgType), a.Peer.Node)
		}
		s.lose(&it)
		s.breakConn(c)
	case s.set.LinkQueue > 0 && s.nodes[from.Node].pool.Used() >= s.set.LinkQueue && s.onLink(c, from) >= s.set.LinkQueue:
		s.full++
		s.lose(&it)
		s.breakConn(c)
	default:
		it.at = s.now + s.set.NetDelay + core.Tick(s.rand.Below(uint64(s.set.NetJitter)+1)) + s.queued(n.id, a.Peer.Node)
		if s.set.SlowIn != 0 && s.chance(1, s.set.SlowIn) {
			it.at += core.Tick(s.rand.Below(uint64(s.set.SlowBy) + 1))
		}
		s.items = append(s.items, it)
		if s.chance(s.set.DupNum, s.set.DupDen) {
			if s.faults != nil {
				s.faults.Record(0, 0, int(a.Peer.Node), "node %d's %s to node %d goes twice", n.id, msgName(it.msgType), a.Peer.Node)
			}
			if s.onDup != nil {
				s.onDup(from, &a.Msg)
			}
			if a.Msg.Buf != core.NoBuf {
				it.data = slices.Clone(n.pool.Bytes(a.Msg.Buf))
			}
			it.act.Reply = false
			s.items = append(s.items, it)
		}
		if s.late.den != 0 && s.late.marks(&a.Msg) && s.chance(1, s.late.den) {
			s.sendLate(n, it)
		}
	}
}

// lateCopies is what LateCopies set, den 0 for no late copy.
type lateCopies struct {
	den   uint64
	by    core.Tick
	marks func(*core.Msg) bool
}

// LateCopies has one in den of the messages marks picks reach their loop a second time, up to by after they were
// sent, after the message itself and with later ones passing it, as when the loop reads an old connection after a newer
// one, or takes up a request it held unread. A copy goes with the loop that was to read it.
func (s *Scheduler) LateCopies(den uint64, by core.Tick, marks func(*core.Msg) bool) {
	s.late = lateCopies{den, by, marks}
}

// sendLate puts a late copy of it on its way.
func (s *Scheduler) sendLate(n *Node, it item) {
	if b := it.act.Msg.Buf; b != core.NoBuf {
		it.data = slices.Clone(n.pool.Bytes(b))
	}
	it.act.Reply, it.late, it.conn = false, true, 0
	it.at = s.now + 1 + core.Tick(s.rand.Below(uint64(s.late.by)))
	s.items = append(s.items, it)
}

// onLink is the bytes of its pool from has on their way on c.
func (s *Scheduler) onLink(c *conn, from core.NodeID) (n int) {
	for i := range s.items {
		if it := &s.items[i]; it.kind == ChooseDeliver && it.conn == c.id && it.from == from && it.act.Msg.Buf != core.NoBuf && it.data == nil {
			n += len(s.nodes[from.Node].pool.Bytes(it.act.Msg.Buf))
		}
	}
	return n
}

// LinksFull is how many connections LinkQueue broke.
func (s *Scheduler) LinksFull() int { return s.full }

// connect is the connection from's sends to to go on, opening one if from has none; a new one fails first, at to, any older one to has not seen fail, as the peer's driver does when the restarted side connects again.
// One to an unlisted node never reaches it, so that end sees nothing of it.
func (s *Scheduler) connect(from, to core.NodeID) *conn {
	for i := range s.conns {
		c := &s.conns[i]
		if e := c.end(from); e >= 0 && c.ends[1-e] == to && !c.done[e] {
			return c
		}
	}
	for i := range s.conns {
		c := &s.conns[i]
		if e := c.end(to); e >= 0 && c.ends[1-e] == from && !c.done[e] {
			s.failAt(c, e, s.now)
		}
	}
	s.connID++
	s.conns = append(s.conns, conn{id: s.connID, ends: [2]core.NodeID{from, to}, done: [2]bool{false, !s.takes(to) || s.unlisted(to)}})
	return &s.conns[len(s.conns)-1]
}

// reachable reports whether the node takes messages: it runs, and no pause that loses them stands it still.
func (n *Node) reachable() bool { return n.up && !(n.paused && n.lossy) }

// takes reports whether loop id exists and its node takes messages; a send to any other loop
// fails its connection, as a dial to a node with no such process or address does.
func (s *Scheduler) takes(id core.NodeID) bool {
	return int(id.Node) < len(s.nodes) && s.nodes[id.Node].reachable() && int(id.Loop) < len(s.nodes[id.Node].loops)
}

func (s *Scheduler) connIndex(id uint64) int {
	return slices.IndexFunc(s.conns, func(c conn) bool { return c.id == id })
}

// breakConn loses every message on c and makes each live end's PeerLost due after a seeded delay up to FailAfter, or never.
func (s *Scheduler) breakConn(c *conn) { s.breakConnKeeping(c, -1) }

// breakConnKeeping breaks c but delivers what end keep already sent, as a crashed process's kernel sends its socket's data before closing it; a keep of -1 keeps nothing.
func (s *Scheduler) breakConnKeeping(c *conn, keep int) {
	if c.broken {
		return
	}
	c.broken = true
	for {
		i := slices.IndexFunc(s.items, func(it item) bool {
			return it.kind == ChooseDeliver && it.conn == c.id && (keep < 0 || it.from != c.ends[keep])
		})
		if i < 0 {
			break
		}
		it := s.remove(i)
		s.lose(&it)
	}
	if s.set.FailAfter == 0 {
		return
	}
	at := s.now + 1 + core.Tick(s.rand.Below(uint64(s.set.FailAfter)))
	for e := range c.ends {
		if !c.done[e] {
			s.failAt(c, e, at)
		}
	}
}

// failAt makes end e's PeerLost for c due by at.
func (s *Scheduler) failAt(c *conn, e int, at core.Tick) {
	c.broken = true
	to := c.ends[e]
	for i := range s.items {
		if it := &s.items[i]; it.kind == ChoosePeerLost && it.conn == c.id && it.node == to.Node && it.loop == to.Loop {
			it.at = min(it.at, at)
			return
		}
	}
	s.items = append(s.items, item{kind: ChoosePeerLost, node: to.Node, loop: to.Loop, at: at, from: c.ends[1-e], conn: c.id})
}

// closeConns ends node id's side of every connection when it goes down, breaking those still up, after what it already sent if sent.
func (s *Scheduler) closeConns(id uint32, sent bool) {
	for i := range s.conns {
		c := &s.conns[i]
		for e, end := range c.ends {
			if end.Node == id && !c.done[e] {
				c.done[e] = true
				keep := -1
				if sent {
					keep = e
				}
				s.breakConnKeeping(c, keep)
			}
		}
	}
	s.conns = slices.DeleteFunc(s.conns, func(c conn) bool { return c.done[0] && c.done[1] })
}

// breakConns breaks every connection node id has not seen fail.
func (s *Scheduler) breakConns(id uint32) {
	for i := range s.conns {
		c := &s.conns[i]
		for e, end := range c.ends {
			if end.Node == id && !c.done[e] {
				s.breakConn(c)
			}
		}
	}
}

// expire queues, for each connection of node id paused until end, its other end's PeerLost at the
// time that end's clocks pass core.PeerTimeout, if before end; peerLost then fails the paused end.
func (s *Scheduler) expire(id uint32, end core.Tick) {
	for i := range s.conns {
		c := &s.conns[i]
		e := slices.IndexFunc(c.ends[:], func(n core.NodeID) bool { return n.Node == id })
		if e < 0 || c.broken || c.done[1-e] || c.ends[1-e].Node == id {
			continue
		}
		other := c.ends[1-e]
		m := s.nodes[other.Node].clock
		if at, ok := m.When(s.now, m.Read(s.now).Boot+core.PeerTimeout); ok && at < end {
			s.items = append(s.items, item{kind: ChoosePeerLost, node: other.Node, loop: other.Loop, at: at, from: c.ends[e], conn: c.id})
		}
	}
}

// head reports whether item i is the first message or PeerLost still on its way from its sender loop to its receiver loop, so each direction delivers in order. A late copy holds up none, and waits for the message it copies, sent right before it.
func (s *Scheduler) head(i int) bool {
	it := &s.items[i]
	for j := range i {
		o := &s.items[j]
		if !o.late && (o.kind == ChooseDeliver || o.kind == ChoosePeerLost) && o.from == it.from && o.node == it.node && o.loop == it.loop {
			return false
		}
	}
	return true
}

// arrived is the first message or PeerLost due at node id that its connection can deliver, or -1; with ReadsFirst planted, a message it marks comes before the others.
func (s *Scheduler) arrived(id uint32) int {
	if first := s.set.ReadsFirst; first != nil {
		for i := range s.items {
			if it := &s.items[i]; it.node == id && it.kind == ChooseDeliver && it.at <= s.now && first(&it.act.Msg) && s.head(i) {
				return i
			}
		}
	}
	for i := range s.items {
		it := &s.items[i]
		if it.node == id && (it.kind == ChooseDeliver || it.kind == ChoosePeerLost) && it.at <= s.now && s.head(i) {
			return i
		}
	}
	return -1
}

// useRetry is how often a message that finds only room kept from it tries again and useWait how long it does, as the TCP
// driver's holdRetry and holdLimit.
const useRetry, useWait = core.Tick(10_000), core.PeerTimeout * 8 / 10

// deliver copies the message's data out of the sender's buffer into one of the receiver's, from its
// reserve for a recovery's image, and hands it over. One that finds only room kept from it goes back to its
// place at among the items, to try again.
func (s *Scheduler) deliver(it item, at int) {
	s.now = max(s.now, it.at)
	from, to := s.nodes[it.from.Node], s.nodes[it.node]
	ev := core.Event{Kind: core.EvNetRecv, Peer: it.from, Msg: it.act.Msg}
	ev.Msg.Buf = core.NoBuf
	if b := it.act.Msg.Buf; b != core.NoBuf {
		data := it.data
		if data == nil {
			if !from.up || from.gen != it.fromGen || !from.pool.Valid(b) {
				s.violate(&it)
				return
			}
			data = from.pool.Bytes(b)
		}
		alloc := to.pool.Alloc
		if it.reserve {
			alloc = to.pool.AllocReserved
		}
		if s.set.Use != nil && !it.reserve {
			use := s.set.Use(it.act.Msg.Inline())
			alloc = func(n int) (core.IOBuf, error) { return to.pool.AllocFor(n, use) }
		}
		rb, err := alloc(len(data))
		if full := (*core.PoolExhaustedError)(nil); errors.As(err, &full) && full.Kept && (it.held == 0 || s.now-it.held < useWait) {
			it.held, it.at = cmp.Or(it.held, s.now), s.now+useRetry
			s.items = slices.Insert(s.items, at, it)
			return
		}
		if err != nil {
			s.lose(&it)
			if !it.late {
				s.breakConn(&s.conns[s.connIndex(it.conn)])
			}
			return
		}
		copy(to.pool.Bytes(rb), data)
		ev.Msg.Buf = rb
		if len(to.received) == cap(to.received) {
			to.prune()
		}
		to.received = append(to.received, rb)
	}
	s.release(&it)
	to.feed(it.loop, &ev)
}

// Unread reports whether a message from peer waits at loop at for room in its pool, as the TCP driver
// holds a connection back, so what peer sent after it waits too.
func (s *Scheduler) Unread(at, peer core.NodeID) bool {
	return slices.ContainsFunc(s.items, func(it item) bool {
		return it.kind == ChooseDeliver && it.held != 0 && it.from == peer && it.node == at.Node && it.loop == at.Loop
	})
}

// peerLost tells one end its connection failed; the connection is gone once both ends know.
func (s *Scheduler) peerLost(it item) {
	s.now = max(s.now, it.at)
	i := s.connIndex(it.conn)
	c := &s.conns[i]
	e := c.end(core.NodeID{Node: it.node, Loop: it.loop})
	if !c.broken && !c.done[1-e] {
		s.keepSent(c, e)
		s.failAt(c, 1-e, s.now)
	}
	c.done[e] = true
	if c.done[0] && c.done[1] {
		s.conns = slices.Delete(s.conns, i, i+1)
	}
	ev := core.Event{Kind: core.EvPeerLost, Peer: it.from}
	s.nodes[it.node].feed(it.loop, &ev)
}

// keepSent copies out what end e sent on c that is still on its way, freeing its reply buffers, as
// the driver frees a failed connection's sends while the kernel still carries them.
func (s *Scheduler) keepSent(c *conn, e int) {
	n := s.nodes[c.ends[e].Node]
	for i := range s.items {
		it := &s.items[i]
		if it.kind != ChooseDeliver || it.conn != c.id || it.from != c.ends[e] || it.fromGen != n.gen || it.data != nil || !n.pool.Valid(it.act.Msg.Buf) {
			continue
		}
		it.data = slices.Clone(n.pool.Bytes(it.act.Msg.Buf))
		if it.act.Reply {
			it.act.Reply = false
			sent := *it
			sent.act.Reply = true
			s.release(&sent)
		}
	}
}

// lose records a message lost on its way, if its sender still runs, and frees it as sent.
func (s *Scheduler) lose(it *item) {
	n := s.nodes[it.from.Node]
	if !n.up || n.gen != it.fromGen {
		return
	}
	to := core.NodeID{Node: it.node, Loop: it.loop}
	s.record(n, it.from.Loop, n.Context().Now, trace.Record{Name: trace.EvDrop, Fields: [trace.MaxFields]uint64{trace.Peer(to), it.msgType}})
	s.release(it)
}

// release frees a reply's buffer, as the driver does once the reply is sent, when no copy of it is left in the network.
func (s *Scheduler) release(it *item) {
	b := it.act.Msg.Buf
	n := s.nodes[it.from.Node]
	if !it.act.Reply || b == core.NoBuf || !n.up || n.gen != it.fromGen {
		return
	}
	for i := range s.items {
		o := &s.items[i]
		if o.kind == ChooseDeliver && o.act.Reply && o.act.Msg.Buf == b && o.from.Node == it.from.Node && o.fromGen == it.fromGen {
			return
		}
	}
	p := n.pool
	if !p.Valid(b) {
		s.violate(it)
		return
	}
	p.Free(b)
}

func (s *Scheduler) violate(it *item) {
	if s.contract == nil {
		s.contract = fmt.Errorf("loop %d.%d freed buffer %+v of a send to %d.%d while the network still held it", it.from.Node, it.from.Loop, it.act.Msg.Buf, it.node, it.loop)
	}
}

// DriverContract is the first time a machine broke the driver contract the network checks: it freed a
// send's buffer before the network was done with it, or had a message to send that no link carries.
func (s *Scheduler) DriverContract() error {
	for _, n := range s.nodes {
		if u := n.pool; s.contract == nil && u != nil && u.Unsent() > 0 {
			s.contract = fmt.Errorf("node %d did not send %d messages over %d bytes", n.id, u.Unsent(), core.MaxMsgData)
		}
	}
	return s.contract
}
