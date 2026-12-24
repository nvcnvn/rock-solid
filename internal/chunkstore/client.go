package chunkstore

import (
	"errors"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// ClientTimer is the timer on which a chunk client sends again a request that a refusal held back
// or that went unanswered.
const ClientTimer core.TimerID = 0x636c6e74

const (
	// ClientRetryAfter is how long a client waits to send again a request whose PG has no primary it
	// can reach, and the first wait of one a primary refused without naming a newer table or
	// answered unfound: 100 ms.
	ClientRetryAfter = core.Tick(100_000)
	// ClientRetryMax is the longest wait of a request refused or answered unfound again and again,
	// each wait doubling the last: 3.2 s.
	ClientRetryMax = 32 * ClientRetryAfter
	// ClientResendAfter is how long a client waits for an answer before it sends a request again: 2 s.
	ClientResendAfter = core.Tick(2_000_000)
)

// readIDs is the bit a client's reads and hellos set in their request IDs, which keeps them out of
// the writes' window.
const readIDs = core.RequestID(1) << 63

// PlainID is a client's request ID without the bit that marks a read's.
func PlainID(id core.RequestID) core.RequestID { return id &^ readIDs }

// ClientRead reports whether frame, which Peek takes, answers a client's read, not one of a chunk replica's.
func ClientRead(frame []byte) bool {
	return Kind(frame[1]) == KindReadReply && len(frame) >= 10 && core.RequestID(le.Uint64(frame[2:]))&readIDs != 0
}

// ErrClientRange reports a client request of no bytes or past the last chunk a file may have.
var ErrClientRange = errors.New("chunkstore: client request of no bytes or past a file's last chunk")

// ClientConfig names a client's session and incarnation, and IDBase the request ID below its
// first. A session incarnation has one Client: its request IDs and the resend table's trims by the
// oldest outstanding are the incarnation's, so IDBase sets apart clients that share an address:
// of different incarnations, or of different starts of a process, whose late answers arrive at
// the next. Timer is the timer its resends go on, ClientTimer if 0. With Unfound, an update answered
// unfound completes so, rather than being sent again.
type ClientConfig struct {
	Session     uint64
	Incarnation uint64
	IDBase      core.RequestID
	Timer       core.TimerID
	Unfound     bool
}

// File names a file's chunks: its volume's pool, the volume and the inode.
type File struct {
	Pool   core.PoolID
	Volume core.VolumeID
	Inode  core.InodeID
}

// Completion is the final answer to one chunk's part of a client request: the request's token, the
// part's range in the file, and the status and version its primary answered with. A read answered
// OK hands the caller Buf, which holds the part's bytes from Off % core.BlockSize; StatusNoSpace is
// ENOSPC. A refused request, and a write answered unfound, is sent again rather than completed.
type Completion struct {
	Token   uint64
	Off     uint64
	Len     uint32
	Status  Status
	Version uint64
	Buf     core.IOBuf
}

// ClientOutput is what a client emits: actions, completions and, when not 0, the table epoch it
// waits for, which SetTable hands it.
type ClientOutput struct {
	Actions []core.Action
	Done    []Completion
	Fetch   uint64
}

// Reset empties the output for reuse.
func (o *ClientOutput) Reset() { o.Actions, o.Done, o.Fetch = o.Actions[:0], o.Done[:0], 0 }

// clientOp is one chunk's part of a request: id 0 until a write is given one; sent once it went to
// peer, again once it went twice, last at the pass of its latest send, due again at at, or once the client holds table epoch
// wait; retry its last wait after a refusal.
type clientOp struct {
	token   uint64
	id      core.RequestID
	kind    Kind
	pool    core.PoolID
	chunk   core.ChunkID
	hash    uint64
	off, n  uint32
	file    uint64
	buf     core.IOBuf
	granted bool
	expect  uint64
	sent    bool
	again   bool
	peer    core.NodeID
	last    core.Tick
	at      core.Tick
	retry   core.Tick
	wait    uint64
	// interval is the PG's when op was last sent.
	interval uint32
	// asked is set while a read's bytes count on its link to peer.
	asked bool
}

// clientPlants are bugs planted in a client, each breaking one rule of its request IDs.
type clientPlants struct {
	// resendNewID sends a write again under a new request ID; oldestOwn names a write's own ID as
	// the oldest outstanding; oldestSent names the lowest sent one, past IDs assigned and not yet
	// sent; refusedFinal takes a refusal as a write's final answer; keepAnswered sends a write
	// again after its final answer; pastWindow assigns IDs past RequestWindow over the oldest;
	// refusedOK completes a refused write OK and sends it again, completing it no more; oldestInHalf
	// counts the oldest over the PG of the table it holds, and madeAsFound over that of its first
	// table, though the pool split since or before.
	resendNewID, oldestOwn, oldestSent, refusedFinal, keepAnswered, pastWindow, refusedOK, oldestInHalf, madeAsFound bool
}

// madePool is how far a chunk's hash shifts right to give its PG of the pool as it was made, 64 for
// a pool of one PG.
type madePool struct {
	id    core.PoolID
	shift uint8
}

// Client is the client side of chunk I/O for one session incarnation, its only one: it sends each chunk's
// writes, punches and reads to the primary the table it holds names for the chunk's PG, after a
// hello naming the session and incarnation on each connection. Writes take request IDs in order,
// each named by every send of its write; a write names the lowest ID with no final answer among the
// writes of its made PG, its chunk's PG as its pool was made, and no ID is taken more than
// RequestWindow past it, so a write waits for an ID rather than run ahead, and holds up its made PG
// alone. A disk raises the watermark a write names in its PG and in every PG that one split from,
// so the lowest ID of a smaller group would have it answer a split sibling's unheard write Stale.
// A refused request goes again once the client holds the table the refusal names, or after
// ClientRetryAfter, and one unanswered after ClientResendAfter, or after its connection is lost.
// It has at most LinkRoom bytes of writes on their way to one storage loop, and asks one for at most as
// many of reads: a request due with no room stays unsent, those after it behind it, until an answer or a probe's says
// that what went before arrived.
// A write sent again and answered at the ctx.Now of its latest send keeps its buffer until a call
// at a later Now (Release): every call of a pass shares one Now, and the caller makes a pass's
// actions before any call at a later Now.
type Client struct {
	cfg   ClientConfig
	table Table
	addrs []core.NodeID
	known []bool
	links []clientLink
	room  int
	// next is the last request ID a write took and nextRead a read's or hello's count; writes holds
	// the writes with an ID and no final answer in ID order, queued those waiting for one.
	next, nextRead uint64
	writes, queued []clientOp
	reads          []clientOp
	// made is the pools the client's tables named, and full the first write of each made PG whose
	// window a pump found used up.
	made  []madePool
	full  []clientOp
	armed core.Tick
	// spent holds the buffers of writes answered at spentAt, the Now of their latest send.
	spent   []core.IOBuf
	spentAt core.Tick
	frame   []byte
	floor   uint64
	plant   clientPlants
}

// NewClient makes a client of cfg's session incarnation.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Timer == 0 {
		cfg.Timer = ClientTimer
	}
	return &Client{cfg: cfg, room: LinkRoom}
}

// SetAddr names the loop that owns disk.
func (c *Client) SetAddr(disk uint32, addr core.NodeID) {
	if int(disk) >= len(c.addrs) {
		c.addrs = append(c.addrs, make([]core.NodeID, int(disk)+1-len(c.addrs))...)
		c.known = append(c.known, make([]bool, int(disk)+1-len(c.known))...)
	}
	c.addrs[disk], c.known[disk] = addr, true
}

// Epoch is the epoch of the table the client holds.
func (c *Client) Epoch() uint64 { return c.table.Epoch }

// Pending is the parts of requests with no final answer.
func (c *Client) Pending() int { return len(c.writes) + len(c.queued) + len(c.reads) }

// LastID is the highest request ID the client has taken, without the read bit: a client that
// replaces it on the same connections takes it as its IDBase, so no answer to this one matches
// a request of its own.
func (c *Client) LastID() core.RequestID {
	return c.cfg.IDBase + core.RequestID(max(c.next, c.nextRead))
}

// Abandon completes every part with no final answer StatusMissing, frees its buffer and forgets
// it, as for a fenced session, whose writes can no longer land, and frees the buffers kept for
// answered writes. Every send must have been executed, as the actions of an earlier output are.
func (c *Client) Abandon(ctx *core.Context, out *ClientOutput) {
	for _, ops := range [][]clientOp{c.writes, c.queued, c.reads} {
		for _, op := range ops {
			out.Done = append(out.Done, Completion{Token: op.token, Off: op.file, Len: op.n, Status: StatusMissing, Buf: core.NoBuf})
			freeBuf(ctx, op.buf)
		}
	}
	c.writes, c.queued, c.reads = c.writes[:0], c.queued[:0], c.reads[:0]
	for i := range c.links {
		c.links[i].asked, c.links[i].held = 0, 0
	}
	c.reap(ctx, true)
}

// DropPunch forgets the punch of token, sending it no more. A copy still under way may land until its
// primary orders a later request of the client, which names an oldest one above it: whoever drops a punch
// sends another of the chunk before it relies on what the chunk holds.
func (c *Client) DropPunch(token uint64) {
	is := func(op clientOp) bool { return op.token == token && op.kind == KindPunch }
	c.writes, c.queued = slices.DeleteFunc(c.writes, is), slices.DeleteFunc(c.queued, is)
}

// SetFloor raises the session-table version every read, write and punch the client sends names as
// its floor: the newest acknowledged version its node holds, below which no primary serves them.
func (c *Client) SetFloor(v uint64) { c.floor = max(c.floor, v) }

// SetTable adopts t if it is newer than the client's table, sending at once what waited for it, what
// has not gone yet and what went to a primary the table no longer names. What went to the same primary in an earlier
// interval of its PG goes again ClientRetryAfter after that, once: a primary that restarted dropped or refused it.
func (c *Client) SetTable(ctx *core.Context, t Table, out *ClientOutput) {
	if t.Epoch <= c.table.Epoch {
		return
	}
	c.table = t
	c.learnMade()
	for _, ops := range [][]clientOp{c.writes, c.reads} {
		for i := range ops {
			op := &ops[i]
			if op.wait != 0 && op.wait <= t.Epoch {
				op.wait, op.at = 0, 0
			}
			switch to, _, e, ok := c.route(op); {
			case !op.sent || !ok || to != op.peer:
				op.at, op.retry = 0, 0
			case e.Interval != op.interval:
				op.at, op.retry = min(op.at, op.last+ClientRetryAfter), 0
			}
		}
	}
	c.pump(ctx, out)
}

// learnMade notes the PG count each pool the table is the first to name was made with: the table's
// if the pool never split, and one PG, which holds whatever the count was, if it did, as the table
// does not say.
func (c *Client) learnMade() {
	for i := range c.table.Pools {
		p := &c.table.Pools[i]
		if len(p.PGs) == 0 || slices.ContainsFunc(c.made, func(m madePool) bool { return m.id == p.ID }) {
			continue
		}
		m := madePool{id: p.ID, shift: 64}
		if p.Split == 0 || c.plant.madeAsFound {
			m.shift = pgShift(len(p.PGs))
		}
		c.made = append(c.made, m)
	}
}

// pgShift is how far a chunk's hash shifts right to give its PG of pgs.
func pgShift(pgs int) uint8 { return uint8(64 - bits.TrailingZeros(uint(pgs))) }

// madeShift is pool's madePool shift: one PG before a table names it.
func (c *Client) madeShift(pool core.PoolID) uint8 {
	if c.plant.oldestInHalf {
		if p := c.table.pool(pool); p != nil {
			return pgShift(len(p.PGs))
		}
	}
	for i := range c.made {
		if c.made[i].id == pool {
			return c.made[i].shift
		}
	}
	return 64
}

// sameMade is the index in ops of the first write of op's made PG, -1 for none.
func (c *Client) sameMade(ops []clientOp, op *clientOp) int {
	shift := c.madeShift(op.pool)
	for i := range ops {
		if ops[i].pool == op.pool && (ops[i].hash^op.hash)>>shift == 0 {
			return i
		}
	}
	return -1
}

// Write writes data at off of file f, one write per chunk it covers, each completing on its own;
// with granted, under the node's space grant. It copies data into pool buffers and fails, issuing
// nothing, when the pool has no room.
func (c *Client) Write(ctx *core.Context, token uint64, f File, off uint64, data []byte, granted bool, out *ClientOutput) error {
	return c.update(ctx, token, f, off, uint64(len(data)), data, granted, 0, out)
}

// Punch zeroes n bytes at off of file f, one punch per chunk it covers, each completing on its own.
func (c *Client) Punch(ctx *core.Context, token uint64, f File, off, n uint64, out *ClientOutput) error {
	return c.PunchAt(ctx, token, f, off, n, 0, out)
}

// PunchAt is Punch that a chunk no longer at version at, when it is not 0, answers StatusMismatch.
func (c *Client) PunchAt(ctx *core.Context, token uint64, f File, off, n, at uint64, out *ClientOutput) error {
	return c.update(ctx, token, f, off, n, nil, false, at, out)
}

func (c *Client) update(ctx *core.Context, token uint64, f File, off, n uint64, data []byte, granted bool, expect uint64, out *ClientOutput) error {
	if !inFile(off, n) {
		return ErrClientRange
	}
	first := len(c.queued)
	for done := uint64(0); done < n; {
		op := part(token, f, off+done, n-done)
		op.granted, op.expect = granted, expect
		if data != nil {
			op.kind = KindWrite
			buf, err := ctx.Pool.Alloc(dataBytes(op.off, op.n))
			if err != nil {
				for _, q := range c.queued[first:] {
					ctx.Pool.Free(q.buf)
				}
				c.queued = c.queued[:first]
				return err
			}
			b, h := ctx.Pool.Bytes(buf), int(op.off%core.BlockSize)
			clear(b[:h])
			clear(b[h+copy(b[h:], data[done:done+uint64(op.n)]):])
			op.buf = buf
		}
		c.queued = append(c.queued, op)
		done += uint64(op.n)
	}
	c.pump(ctx, out)
	return nil
}

// Read reads the committed bytes of n at off of file f, one read per chunk it covers, each
// completing on its own.
func (c *Client) Read(ctx *core.Context, token uint64, f File, off uint64, n uint32, out *ClientOutput) error {
	if !inFile(off, uint64(n)) {
		return ErrClientRange
	}
	for done := uint64(0); done < uint64(n); {
		op := part(token, f, off+done, uint64(n)-done)
		op.kind, op.id = KindRead, c.readID()
		c.reads = append(c.reads, op)
		done += uint64(op.n)
	}
	c.pump(ctx, out)
	return nil
}

func inFile(off, n uint64) bool { return n > 0 && off+n >= off && off+n <= core.ChunkSize<<32 }

// part is the punch of the first chunk of n bytes at file offset off: up to the chunk's end.
func part(token uint64, f File, off, n uint64) clientOp {
	in := uint32(off % core.ChunkSize)
	chunk := core.ChunkID{Volume: f.Volume, Inode: f.Inode, Index: uint32(off / core.ChunkSize)}
	return clientOp{token: token, kind: KindPunch, pool: f.Pool, chunk: chunk, hash: chunk.Hash(),
		off: in, n: uint32(min(n, core.ChunkSize-uint64(in))), file: off}
}

func (c *Client) readID() core.RequestID {
	c.nextRead++
	return readIDs | (c.cfg.IDBase + core.RequestID(c.nextRead))
}

// OnEvent takes an answer from a primary, a lost connection or ClientTimer.
func (c *Client) OnEvent(ctx *core.Context, ev *core.Event, out *ClientOutput) {
	switch ev.Kind {
	case core.EvNetRecv:
		c.recv(ctx, ev, out)
	case core.EvPeerLost:
		c.links = slices.DeleteFunc(c.links, func(l clientLink) bool { return l.peer == ev.Peer })
		for _, ops := range [][]clientOp{c.writes, c.reads} {
			for i := range ops {
				op, again := &ops[i], ctx.Now+ResendAfter
				held := false
				if op.at <= ctx.Now {
					to, _, _, ok := c.route(op)
					held = ok && to == ev.Peer
				}
				// What waits for room stays behind what goes again.
				if sent := op.sent && op.peer == ev.Peer; held || sent && op.at > again {
					op.at = again
				}
				if op.peer == ev.Peer {
					op.asked = false
				}
			}
		}
	case core.EvTimer:
		if ev.Timer != c.cfg.Timer {
			return
		}
		if ctx.Now >= c.armed {
			c.armed = 0
		}
	}
	c.pump(ctx, out)
}

func (c *Client) recv(ctx *core.Context, ev *core.Event, out *ClientOutput) {
	frame, data := Frame(ctx.Pool, &ev.Msg)
	var rp Response
	if DecodeResponse(frame, data, &rp) != nil || rp.Kind == KindAck {
		freeBuf(ctx, ev.Msg.Buf)
		return
	}
	ops := &c.writes
	if rp.Kind == KindReadReply {
		ops = &c.reads
	}
	// ponytail: a linear scan per answer, fine while a client keeps a few dozen requests in flight;
	// a map from ID if it keeps thousands.
	i := slices.IndexFunc(*ops, func(op clientOp) bool { return op.id == rp.ID })
	if l := c.linkTo(ev.Peer); l != nil && (i < 0 || !(*ops)[i].again) {
		l.arrived(rp.ID, i < 0)
	}
	if i < 0 {
		freeBuf(ctx, ev.Msg.Buf)
		return
	}
	op := &(*ops)[i]
	switch {
	case rp.Status == StatusRefused && !(c.plant.refusedFinal && rp.Kind == KindReply) || rp.Kind == KindReply && rp.Status == StatusUnfound && !c.cfg.Unfound:
		if ev.Peer != op.peer {
			break
		}
		c.unask(op)
		if c.plant.refusedOK && rp.Kind == KindReply && op.token != 0 {
			out.Done = append(out.Done, Completion{Token: op.token, Off: op.file, Len: op.n, Status: StatusOK})
			op.token = 0
		}
		if rp.Status == StatusRefused && rp.Epoch > c.table.Epoch {
			op.wait = rp.Epoch
			out.Fetch = max(out.Fetch, rp.Epoch)
		} else {
			op.retry = min(max(2*op.retry, ClientRetryAfter), ClientRetryMax)
			op.at = ctx.Now + op.retry
		}
	case c.plant.keepAnswered && rp.Kind == KindReply:
		out.Done = append(out.Done, Completion{Token: op.token, Off: op.file, Len: op.n, Status: rp.Status, Version: rp.Version})
		op.at = ctx.Now + ClientRetryAfter
	default:
		cp := Completion{Token: op.token, Off: op.file, Len: op.n, Status: rp.Status, Version: rp.Version}
		if rp.Kind == KindReadReply && rp.Status == StatusOK {
			cp.Buf, ev.Msg.Buf = ev.Msg.Buf, core.NoBuf
		}
		if !c.plant.refusedOK || op.token != 0 {
			out.Done = append(out.Done, cp)
		}
		c.unask(op)
		c.release(ctx, op)
		*ops = slices.Delete(*ops, i, i+1)
	}
	freeBuf(ctx, ev.Msg.Buf)
}

// release frees answered op's buffer, or keeps it as spent while a send of this pass names it: one
// that went again at this Now, as the answer may be to an earlier send. An answer to a write's only
// send shows that send went out.
func (c *Client) release(ctx *core.Context, op *clientOp) {
	c.reap(ctx, false)
	if op.buf != core.NoBuf && op.again && op.last == ctx.Now {
		c.spent, c.spentAt = append(c.spent, op.buf), ctx.Now
		return
	}
	freeBuf(ctx, op.buf)
}

// Release frees the buffers kept for answered writes once Now moved past their pass. The owner
// calls it each pass, so a client idle after a pass that kept some holds them no longer.
func (c *Client) Release(ctx *core.Context) { c.reap(ctx, false) }

// reap frees the spent buffers once a later pass began, or with all, at once.
func (c *Client) reap(ctx *core.Context, all bool) {
	if len(c.spent) == 0 || !all && ctx.Now <= c.spentAt {
		return
	}
	for _, b := range c.spent {
		ctx.Pool.Free(b)
	}
	c.spent = c.spent[:0]
}

// number gives the queued writes IDs, in the queue's order, but those whose made PG's window is used up.
func (c *Client) number() {
	if len(c.queued) == 0 {
		return
	}
	kept := c.queued[:0]
	c.full = c.full[:0]
	for i := range c.queued {
		op := c.queued[i]
		if c.sameMade(c.full, &op) >= 0 {
			kept = append(kept, op)
			continue
		}
		if j := c.sameMade(c.writes, &op); j >= 0 && c.next+1-uint64(c.writes[j].id-c.cfg.IDBase) > RequestWindow && !c.plant.pastWindow {
			c.full, kept = append(c.full, op), append(kept, op)
			continue
		}
		c.next++
		op.id = c.cfg.IDBase + core.RequestID(c.next)
		c.writes = append(c.writes, op)
	}
	c.queued = kept
}

// pump numbers the queued writes its windows allow, sends every request due, and arms ClientTimer
// for the next one due.
//
// ponytail: a walk of every request per event, and of the writes in flight for each write numbered
// or sent, fine at a few dozen in flight; a heap by due time and a list per made PG if a client
// keeps thousands.
func (c *Client) pump(ctx *core.Context, out *ClientOutput) {
	c.reap(ctx, false)
	c.number()
	for i := range c.links {
		c.links[i].full, c.links[i].readsFull, c.links[i].held = false, false, 0
	}
	next := core.Tick(0)
	for _, ops := range [][]clientOp{c.writes, c.reads} {
		for i := range ops {
			op := &ops[i]
			if op.wait > c.table.Epoch {
				continue
			}
			if op.at <= ctx.Now {
				switch c.send(ctx, op, out) {
				case sendHeld:
					continue
				case sendNowhere:
					op.at = ctx.Now + ClientRetryAfter
					out.Fetch = max(out.Fetch, c.table.Epoch+1)
				}
			}
			if next == 0 || op.at < next {
				next = op.at
			}
		}
	}
	for i := range c.links {
		l := &c.links[i]
		switch c.probe(ctx, l, out); {
		case l.held == 0:
			l.since = 0
		case l.since == 0:
			l.since = ctx.Now
		}
		if l.full && (next == 0 || l.probeAt < next) {
			next = l.probeAt
		}
	}
	if next != 0 && (c.armed == 0 || next < c.armed) {
		c.armed = next
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: c.cfg.Timer, At: next})
	}
}

// route is the loop of the primary the client's table names for op's chunk, and its PG.
func (c *Client) route(op *clientOp) (core.NodeID, core.PGID, *PGEntry, bool) {
	p := c.table.pool(op.pool)
	if p == nil || len(p.PGs) == 0 {
		return core.NodeID{}, core.PGID{}, nil, false
	}
	pg := core.PGID{Pool: op.pool, Index: core.PGIndexOf(op.hash, uint32(len(p.PGs)))}
	e := &p.PGs[pg.Index]
	disk, ok := e.primary()
	if !ok || int(disk) >= len(c.known) || !c.known[disk] {
		return core.NodeID{}, pg, e, false
	}
	return c.addrs[disk], pg, e, true
}

// What came of a send: it went, it waits for room on its link, or the table names no primary the client can reach.
type sendResult uint8

const (
	sendGone sendResult = iota
	sendHeld
	sendNowhere
)

// send sends op to its chunk's primary, after a hello if the connection has none, once its link takes it.
func (c *Client) send(ctx *core.Context, op *clientOp, out *ClientOutput) sendResult {
	to, pg, e, ok := c.route(op)
	if !ok {
		return sendNowhere
	}
	n := 0
	if op.buf != core.NoBuf {
		n = len(ctx.Pool.Bytes(op.buf))
	}
	l := c.linkTo(to)
	if l != nil && !l.takes(op, n) {
		return sendHeld
	}
	if l == nil {
		c.links = append(c.links, clientLink{peer: to, linkSends: linkSends{room: c.room}})
		l = &c.links[len(c.links)-1]
		c.frame = AppendHello(c.frame[:0], &Hello{ID: c.readID(), Session: c.cfg.Session, Incarnation: c.cfg.Incarnation})
		c.emit(to, core.NoBuf, out)
	}
	if c.plant.resendNewID && op.sent && op.kind != KindRead {
		c.next++
		op.id = c.cfg.IDBase + core.RequestID(c.next)
	}
	f := PGFields{Epoch: c.table.Epoch, PG: pg, Interval: e.Interval}
	if op.kind == KindRead {
		c.frame = AppendRead(c.frame[:0], &Read{ID: op.id, PG: f, Chunk: op.chunk, Off: op.off, Len: op.n, Floor: c.floor})
	} else {
		u := Update{Kind: op.kind, ID: op.id, PG: f, Session: c.cfg.Session, Incarnation: c.cfg.Incarnation,
			Chunk: op.chunk, Off: op.off, Len: op.n, Granted: op.granted, HasExpect: op.expect != 0, Expect: op.expect, Oldest: uint64(c.oldest(op)), Floor: c.floor}
		if c.cfg.Session >= purgerSessions && op.kind == KindPunch {
			u.Shard, u.Term = c.cfg.Session&^purgerSessions, c.cfg.Incarnation
		}
		c.frame = AppendUpdate(c.frame[:0], &u)
	}
	c.emit(to, op.buf, out)
	switch {
	case op.kind == KindRead && !(op.asked && op.peer == to):
		c.unask(op)
		op.asked = true
		l.asked += int(op.n)
	case n > 0:
		l.add(op.id, n)
	}
	op.again = op.sent
	op.sent, op.peer, op.interval, op.last, op.at = true, to, e.Interval, ctx.Now, ctx.Now+ClientResendAfter
	return sendGone
}

// oldest is the lowest request ID with no final answer in op's made PG, which op's send names.
func (c *Client) oldest(op *clientOp) core.RequestID {
	switch {
	case c.plant.oldestOwn:
		return op.id
	case c.plant.oldestSent:
		for i := range c.writes {
			if w := &c.writes[i]; (w.sent || w.id == op.id) && c.sameMade(c.writes[i:i+1], op) == 0 {
				return w.id
			}
		}
	}
	return c.writes[c.sameMade(c.writes, op)].id
}

func (c *Client) emit(to core.NodeID, buf core.IOBuf, out *ClientOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: to}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], c.frame))
	a.Msg.Buf = buf
	out.Actions = append(out.Actions, a)
}
