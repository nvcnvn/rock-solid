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
	// untaken says that every send of the write under its ID was refused as untaken: nothing took it, nor can.
	untaken bool
	peer    core.NodeID
	last    core.Tick
	at      core.Tick
	retry   core.Tick
	wait    uint64
	// interval is the PG's when op was last sent.
	interval uint32
	// made is the place in Client.made of a write's pool; prev and next are its neighbors' links in its madePG's list.
	made, prev, next int32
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
	// table, though the pool split since or before; renewResent gives up the ID of a write sent more than once,
	// renewRefused that of one whose refusal does not say it was not taken, keepUntaken gives up none, and renewAtOnce gives each up
	// at the refusal, though no other write needs the window.
	resendNewID, oldestOwn, oldestSent, refusedFinal, keepAnswered, pastWindow, refusedOK, oldestInHalf, madeAsFound, renewResent, renewRefused, keepUntaken, renewAtOnce bool
}

// madePG is the unanswered writes of one PG of a pool as it was made but those that gave up their ID, a list in the order they were
// asked for or came back to it: links to the oldest, the newest and the first with no ID yet, each a slot of Client.ops
// plus 1, or 0 for none.
type madePG struct{ oldest, newest, queued int32 }

// madePool is a pool's made PGs: shift is how far a chunk's hash shifts right to give its place in
// pgs, 64 for one PG, as every pool has until a table names it. pgs is nil until the pool's first write.
type madePool struct {
	id    core.PoolID
	shift uint8
	named bool
	pgs   []madePG
}

// Client is the client side of chunk I/O for one session incarnation, its only one: it sends each chunk's
// writes, punches and reads to the primary the table it holds names for the chunk's PG, after a
// hello naming the session and incarnation on each connection. Writes take request IDs in order,
// each named by every send of its write, but one whose every send was refused as untaken, which nothing took nor can: while it waits
// to go again it gives its ID up to a write of its made PG that the window stops, and takes a new one when it goes. A write names the lowest ID with no final answer among the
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
	// window is RequestWindow but in tests.
	window uint64
	// next is the last request ID a write took and nextRead a read's or hello's count.
	next, nextRead uint64
	// ops holds every part with no final answer, free its empty slots. writes is the slots of the
	// writes with an ID, in ID order, and reads those of the reads; waiting counts the writes with
	// none, which their made PGs' lists alone hold, and untaken is the slots of those that gave their ID up and are in no such list. fresh is one call's new or dropped slots.
	ops           []clientOp
	free          []int32
	writes, reads []int32
	untaken       []int32
	waiting       int
	fresh         []int32
	made          []madePool
	// looks counts the ops reached through a made PG's list, for tests of what an event costs.
	looks uint64
	armed core.Tick
	// spent holds the buffers of writes answered at spentAt, the Now of their latest send.
	spent   []core.IOBuf
	spentAt core.Tick
	frame   []byte
	floor   uint64
	// until is when the session's lease ends (SetLease), and unleased is set while the last pump kept back a write for it.
	until    core.Tick
	unleased bool
	plant    clientPlants
}

// NewClient makes a client of cfg's session incarnation.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Timer == 0 {
		cfg.Timer = ClientTimer
	}
	return &Client{cfg: cfg, room: LinkRoom, window: RequestWindow, until: ^core.Tick(0)}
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
func (c *Client) Pending() int { return len(c.writes) + c.waiting + len(c.untaken) + len(c.reads) }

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
	missing := func(op *clientOp) {
		out.Done = append(out.Done, Completion{Token: op.token, Off: op.file, Len: op.n, Status: StatusMissing, Buf: core.NoBuf})
		freeBuf(ctx, op.buf)
	}
	for _, s := range c.writes {
		missing(&c.ops[s])
	}
	for i := range c.made {
		pgs := c.made[i].pgs
		for j := range pgs {
			for l := pgs[j].queued; l != 0; l = c.op(l).next {
				missing(c.op(l))
			}
		}
		clear(pgs)
	}
	for _, slots := range [][]int32{c.untaken, c.reads} {
		for _, s := range slots {
			missing(&c.ops[s])
		}
	}
	c.ops, c.free, c.writes, c.untaken, c.reads, c.waiting = c.ops[:0], c.free[:0], c.writes[:0], c.untaken[:0], c.reads[:0], 0
	for i := range c.links {
		c.links[i].asked, c.links[i].held = 0, 0
	}
	c.reap(ctx, true)
}

// DropPunch forgets the punch of token, sending it no more. A copy still under way may land until its
// primary orders a later request of the client, which names an oldest one above it: whoever drops a punch
// sends another of the chunk before it relies on what the chunk holds.
func (c *Client) DropPunch(token uint64) {
	c.fresh = c.fresh[:0]
	for s := range c.ops {
		if op := &c.ops[s]; op.token == token && op.kind == KindPunch {
			c.leave(int32(s))
			c.fresh = append(c.fresh, int32(s))
		}
	}
	c.writes = slices.DeleteFunc(c.writes, func(s int32) bool { return c.ops[s].token == token && c.ops[s].kind == KindPunch })
	// Only once all are gone: an ID given to one of them would use up the other writes' windows.
	for _, s := range c.fresh {
		c.number(c.madePG(&c.ops[s]))
	}
	for _, s := range c.fresh {
		c.empty(s)
	}
}

// SetFloor raises the session-table version every read, write and punch the client sends names as
// its floor: the newest acknowledged version its node holds, below which no primary serves them.
func (c *Client) SetFloor(v uint64) { c.floor = max(c.floor, v) }

// SetLease names the ctx.Now at which the session's lease ends, on whichever clock ends it first: from then on no write or
// punch goes out for the first time, whatever held it back before, until a call names a later end. Without a call the
// lease never ends. The owner calls it before any call that may send, and once the lease runs again.
func (c *Client) SetLease(ctx *core.Context, until core.Tick, out *ClientOutput) {
	if c.until = until; c.unleased && ctx.Now < until {
		c.pump(ctx, out)
	}
}

// SetTable adopts t if it is newer than the client's table, sending at once what waited for it, what
// has not gone yet and what went to a primary the table no longer names. What went to the same primary in an earlier
// interval of its PG goes again ClientRetryAfter after that, once: a primary that restarted dropped or refused it.
func (c *Client) SetTable(ctx *core.Context, t Table, out *ClientOutput) {
	if t.Epoch <= c.table.Epoch {
		return
	}
	c.table = t
	c.learnMade()
	for _, slots := range [][]int32{c.writes, c.untaken, c.reads} {
		for _, s := range slots {
			op := &c.ops[s]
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
		if len(p.PGs) == 0 {
			continue
		}
		m := &c.made[c.madePool(p.ID)]
		if m.named && !c.plant.oldestInHalf {
			continue
		}
		m.named = true
		if p.Split == 0 || c.plant.madeAsFound || c.plant.oldestInHalf {
			c.regroup(m, uint8(64-bits.TrailingZeros(uint(len(p.PGs)))))
		}
	}
}

// InheritMade has a client that replaces old, as at a new session, count its writes over the PGs old
// knew the pools were made with, which a table of a pool that split since no longer tells. It comes
// before the client's first table and write.
func (c *Client) InheritMade(old *Client) {
	for _, m := range old.made {
		if m.named {
			m.pgs = nil
			c.made = append(c.made, m)
		}
	}
}

// madePool is the place in c.made of pool.
func (c *Client) madePool(pool core.PoolID) int32 {
	i := slices.IndexFunc(c.made, func(m madePool) bool { return m.id == pool })
	if i < 0 {
		i = len(c.made)
		c.made = append(c.made, madePool{id: pool, shift: 64})
	}
	return int32(i)
}

// madePG is the made PG of write op.
func (c *Client) madePG(op *clientOp) *madePG {
	m := &c.made[op.made]
	if m.pgs == nil {
		m.pgs = make([]madePG, 1<<(64-m.shift))
	}
	return &m.pgs[op.hash>>m.shift]
}

// regroup divides m's writes, each PG's in its order, over the PGs that shift gives, each of which
// is part of one m had.
func (c *Client) regroup(m *madePool, shift uint8) {
	old := m.pgs
	m.shift, m.pgs = shift, nil
	for i := range old {
		for l := old[i].oldest; l != 0; {
			op := c.op(l)
			s := l - 1
			l = op.next
			c.join(s)
			c.number(c.madePG(op))
		}
	}
}

// op is the write that link l of a made PG's list names.
func (c *Client) op(l int32) *clientOp {
	c.looks++
	return &c.ops[l-1]
}

// join puts the write in slot s last in its made PG.
func (c *Client) join(s int32) {
	op := &c.ops[s]
	g := c.madePG(op)
	op.prev, op.next = g.newest, 0
	if g.newest != 0 {
		c.op(g.newest).next = s + 1
	} else {
		g.oldest = s + 1
	}
	g.newest = s + 1
	if op.id == 0 && g.queued == 0 {
		g.queued = s + 1
	}
}

// leave takes the write in slot s out of its made PG.
func (c *Client) leave(s int32) {
	op := &c.ops[s]
	g := c.madePG(op)
	if op.id == 0 {
		c.waiting--
	}
	if g.queued == s+1 {
		g.queued = op.next
	}
	if op.prev != 0 {
		c.op(op.prev).next = op.next
	} else {
		g.oldest = op.next
	}
	if op.next != 0 {
		c.op(op.next).prev = op.prev
	} else {
		g.newest = op.prev
	}
}

// number gives the writes of g that wait for an ID theirs, in their order, up to its window's end.
func (c *Client) number(g *madePG) {
	for g.queued != 0 {
		if g.oldest != g.queued && c.next+1-uint64(c.op(g.oldest).id-c.cfg.IDBase) > c.window && !c.plant.pastWindow {
			if !c.op(g.oldest).untaken {
				return
			}
			c.giveUp(g.oldest - 1)
			continue
		}
		op := c.op(g.queued)
		c.next++
		op.id = c.cfg.IDBase + core.RequestID(c.next)
		c.writes = append(c.writes, g.queued-1)
		c.waiting--
		g.queued = op.next
	}
}

// giveUp takes its ID from the untaken write in slot s, which goes again under a new one.
func (c *Client) giveUp(s int32) {
	c.leave(s)
	i := slices.Index(c.writes, s)
	c.writes = slices.Delete(c.writes, i, i+1)
	c.ops[s].id, c.ops[s].untaken = 0, false
	c.untaken = append(c.untaken, s)
}

// fill puts op in an empty slot.
func (c *Client) fill(op clientOp) int32 {
	if n := len(c.free); n > 0 {
		s := c.free[n-1]
		c.free = c.free[:n-1]
		c.ops[s] = op
		return s
	}
	c.ops = append(c.ops, op)
	return int32(len(c.ops) - 1)
}

// empty gives slot s back.
func (c *Client) empty(s int32) {
	c.ops[s] = clientOp{}
	c.free = append(c.free, s)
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
	made := c.madePool(f.Pool)
	c.fresh = c.fresh[:0]
	for done := uint64(0); done < n; {
		op := part(token, f, off+done, n-done)
		op.granted, op.expect, op.made = granted, expect, made
		if data != nil {
			op.kind = KindWrite
			buf, err := ctx.Pool.Alloc(dataBytes(op.off, op.n))
			if err != nil {
				for _, s := range c.fresh {
					ctx.Pool.Free(c.ops[s].buf)
					c.empty(s)
				}
				return err
			}
			b, h := ctx.Pool.Bytes(buf), int(op.off%core.BlockSize)
			clear(b[:h])
			clear(b[h+copy(b[h:], data[done:done+uint64(op.n)]):])
			op.buf = buf
		}
		c.fresh = append(c.fresh, c.fill(op))
		done += uint64(op.n)
	}
	for _, s := range c.fresh {
		c.join(s)
		c.waiting++
		c.number(c.madePG(&c.ops[s]))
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
		c.reads = append(c.reads, c.fill(op))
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
		if l := c.linkTo(ev.Peer); l != nil {
			*l = clientLink{peer: l.peer, linkSends: linkSends{room: c.room}, lost: true, one: true}
		}
		for _, slots := range [][]int32{c.writes, c.untaken, c.reads} {
			for _, s := range slots {
				op, again := &c.ops[s], ctx.Now+ResendAfter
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
	slots := &c.writes
	if rp.Kind == KindReadReply {
		slots = &c.reads
	}
	// ponytail: a linear scan per answer, fine while a client keeps a few dozen requests in flight;
	// a map from ID if it keeps thousands.
	i := slices.IndexFunc(*slots, func(s int32) bool { return c.ops[s].id == rp.ID })
	if l := c.linkTo(ev.Peer); l != nil && (i < 0 || !c.ops[(*slots)[i]].again) && len(l.arrived(rp.ID, i < 0)) > 0 {
		l.one = false
	}
	if i < 0 {
		freeBuf(ctx, ev.Msg.Buf)
		return
	}
	s := (*slots)[i]
	op := &c.ops[s]
	switch {
	case (rp.Status == StatusRefused || rp.Status == StatusUntaken) && !(c.plant.refusedFinal && rp.Kind == KindReply) || rp.Kind == KindReply && rp.Status == StatusUnfound && !c.cfg.Unfound:
		if ev.Peer != op.peer {
			break
		}
		c.unask(op)
		if c.plant.refusedOK && rp.Kind == KindReply && op.token != 0 {
			out.Done = append(out.Done, Completion{Token: op.token, Off: op.file, Len: op.n, Status: StatusOK})
			op.token = 0
		}
		if rp.Status != StatusUnfound && rp.Epoch > c.table.Epoch {
			op.wait = rp.Epoch
			out.Fetch = max(out.Fetch, rp.Epoch)
		} else {
			op.retry = min(max(2*op.retry, ClientRetryAfter), ClientRetryMax)
			op.at = ctx.Now + op.retry
		}
		untaken := rp.Status == StatusUntaken && !c.plant.keepUntaken || rp.Status == StatusRefused && c.plant.renewRefused
		if op.kind == KindWrite && untaken && (!op.again || c.plant.renewResent) {
			g := c.madePG(op)
			if op.untaken = true; c.plant.renewAtOnce {
				c.giveUp(s)
			}
			c.number(g)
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
		*slots = slices.Delete(*slots, i, i+1)
		if rp.Kind == KindReply {
			c.leave(s)
			c.number(c.madePG(op))
		}
		c.empty(s)
	}
	freeBuf(ctx, ev.Msg.Buf)
}

// renew puts each write that gave its ID up and is due again last in its made PG, for a new ID.
func (c *Client) renew(now core.Tick) {
	n := 0
	// number may append a write whose ID it takes, which may be due too.
	for i := 0; i < len(c.untaken); i++ {
		s := c.untaken[i]
		op := &c.ops[s]
		if op.wait > c.table.Epoch || op.at > now {
			c.untaken[n] = s
			n++
			continue
		}
		op.sent, op.again = false, false
		c.join(s)
		c.waiting++
		c.number(c.madePG(op))
	}
	c.untaken = c.untaken[:n]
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

// pump sends every request due that has an ID, and arms ClientTimer for the next one due.
//
// ponytail: a walk of every request in flight per event, fine at a few dozen; a heap by due time if
// a client keeps thousands.
func (c *Client) pump(ctx *core.Context, out *ClientOutput) {
	c.reap(ctx, false)
	c.renew(ctx.Now)
	c.unleased = false
	for i := range c.links {
		c.links[i].full, c.links[i].readsFull, c.links[i].held = false, false, 0
	}
	next := core.Tick(0)
	for _, s := range c.untaken {
		if op := &c.ops[s]; op.wait <= c.table.Epoch && (next == 0 || op.at < next) {
			next = op.at
		}
	}
	for _, slots := range [][]int32{c.reads, c.writes} {
		for _, s := range slots {
			op := &c.ops[s]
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

// What came of a send: it went, it waits for room on its link or for a lease, or the table names no primary the client can reach.
type sendResult uint8

const (
	sendGone sendResult = iota
	sendHeld
	sendNowhere
)

// send sends op to its chunk's primary, after a hello if the connection has none, once its link takes it.
func (c *Client) send(ctx *core.Context, op *clientOp, out *ClientOutput) sendResult {
	if op.kind != KindRead && !op.sent && ctx.Now >= c.until {
		c.unleased = true
		return sendHeld
	}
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
		c.links = append(c.links, clientLink{peer: to, linkSends: linkSends{room: c.room}, lost: true})
		l = &c.links[len(c.links)-1]
	}
	if l.lost {
		l.lost = false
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
		l.add(linkSend{id: op.id, n: n})
	}
	op.again, op.untaken = op.sent && !op.untaken, false
	op.sent, op.peer, op.interval, op.last, op.at = true, to, e.Interval, ctx.Now, ctx.Now+ClientResendAfter
	return sendGone
}

// oldest is the lowest request ID with no final answer in op's made PG, which op's send names.
func (c *Client) oldest(op *clientOp) core.RequestID {
	switch {
	case c.plant.oldestOwn:
		return op.id
	case c.plant.oldestSent:
		for l := c.madePG(op).oldest; l != 0; l = c.op(l).next {
			if w := c.op(l); w.sent || w == op {
				return w.id
			}
		}
	}
	return c.op(c.madePG(op).oldest).id
}

func (c *Client) emit(to core.NodeID, buf core.IOBuf, out *ClientOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: to}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], c.frame))
	a.Msg.Buf = buf
	out.Actions = append(out.Actions, a)
}
