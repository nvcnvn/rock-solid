// Package rdmanet is the spike's minimal RDMA network driver: a loop.Driver that opens a TCP
// connection to each peer loop, as the TCP driver does, swaps queue pair numbers in a hello on it
// and from then sends every message as RC SENDs on the pair. The TCP connection stays as the
// pair's liveness: its end, or any failed work completion, ends the pair with one PeerLost.
//
// Messages are a byte stream of frames (data length, inline length, inline, data) cut into SENDs
// of at most chunk bytes: a frame's header and inline bytes come from a small ring the driver
// owns, its data straight from the pool buffer, which is registered. The receiver posts recv
// slots from a ring of its own, copies each frame's data into a fresh pool buffer, and returns
// the slots as credits in the immediate of its own SENDs, or in an empty SEND once half are owed.
package rdmanet

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/spikes/rdma/verbs"
)

const (
	chunk     = 64 << 10 // the largest SEND, and a recv slot's size
	slots     = 32       // recv slots per pair, so credits
	sendDepth = 256      // send WRs outstanding per pair
	segRing   = 4096     // segments queued per pair
	hdrRing   = 1 << 20  // bytes of frame headers queued per pair
	maxQueued = 32 << 20 // bytes queued on a pair at which a send ends it, as the TCP driver's
	helloLen  = 48
	hdrLen    = 6
	postMax   = 128 // WRs per ibv_post_send

	firstBackoff = core.Tick(10_000)
	maxBackoff   = core.Tick(1_000_000)
)

// Config sets up a driver.
type Config struct {
	Self core.NodeID
	Dial func(peer core.NodeID) (int, error)
	Seed uint64
	Dev  *verbs.Device
}

// Driver is a loop's RDMA network driver.
type Driver struct {
	L      *loop.Loop
	cfg    Config
	rand   *core.Rand
	inc    uint64
	serial uint32
	index  map[core.NodeID]int
	peers  []peer
	conns  []conn
	lost   []int
	ev     core.Event

	arena  *verbs.Arena
	ch     *verbs.Channel
	cq     *verbs.CQ
	chConn loop.ConnID
	wcs    uintptr
	swr    uintptr // postMax send WRs and SGEs
	ssge   uintptr
	rwr    uintptr // slots recv WRs and SGEs
	rsge   uintptr
	mrs    []region
	refs   map[core.IOBuf]int
	frees  []core.IOBuf // references to drop once the output being executed has run
	lfd    int
}

type region struct {
	base, end uint64
	mr        verbs.MR
}

type peer struct {
	id      core.NodeID
	conn    loop.ConnID
	up      bool
	dialed  bool
	known   bool
	inc     uint64
	fails   int
	retryAt core.Tick
	lost    bool
}

// seg is a queued SEND: bytes at addr, and the Reply buffer it ends, if any, to free once sent.
type seg struct {
	addr uint64
	n    uint32
	lkey uint32
	buf  core.IOBuf
	hdr  uint32 // the header ring's write position once this segment is sent
}

type conn struct {
	id     loop.ConnID
	open   bool
	listen bool
	peer   int
	dialed bool
	hello  [helloLen]byte
	heard  int

	serial  uint32
	qp      *verbs.QP
	psn     uint32
	ready   bool // the pair may send: RTS, and on the accepting side the dialer's first SEND heard
	greet   bool // an empty SEND is due that readies the accepting side
	credits int
	owed    int
	sqOut   int

	segs               []seg
	done, posted, tail int // segments [done, posted) are in flight, [posted, tail) queued; SENDs complete in order
	queued             int

	hdr        []byte
	hdrMR      verbs.MR
	hdrW, hdrR uint32
	recv       []byte
	recvMR     verbs.MR
	repost     []int

	dec decoder
}

type decoder struct {
	head    [hdrLen]byte
	got     int
	inline  [core.MaxInlineMsg]byte
	ilen    int
	dlen    int
	data    core.IOBuf
	dataGot int
}

// New makes a driver; set L, then call Start, before the loop's first pass.
func New(cfg Config) *Driver {
	r := core.NewRand(cfg.Seed)
	return &Driver{cfg: cfg, rand: r, inc: r.Uint64(), index: map[core.NodeID]int{}, refs: map[core.IOBuf]int{}}
}

// Start makes the driver's CQ and completion channel and puts the channel's fd in the loop's
// epoll set, as a connection the driver reads itself, and listens on listenFd.
func (d *Driver) Start(listenFd int) error {
	d.lfd = listenFd
	var err error
	if d.arena, err = verbs.NewArena(1 << 20); err != nil {
		return err
	}
	if d.ch, err = d.cfg.Dev.NewChannel(); err != nil {
		return err
	}
	if d.cq, err = d.cfg.Dev.NewCQ(4096, d.ch); err != nil {
		return err
	}
	if err = d.cq.Arm(); err != nil {
		return err
	}
	d.wcs = d.arena.Take(64 * verbs.WCSize)
	d.swr, d.ssge = d.arena.Take(postMax*verbs.SendWRSize), d.arena.Take(postMax*verbs.SGESize)
	d.rwr, d.rsge = d.arena.Take(slots*verbs.RecvWRSize), d.arena.Take(slots*verbs.SGESize)
	fd, err := unix.Dup(d.ch.Fd)
	if err != nil {
		return err
	}
	if d.chConn, err = d.L.AddConn(fd, true); err != nil {
		return err
	}
	d.L.Own(d.chConn)
	d.add(d.chConn, conn{peer: -1})
	c, err := d.L.AddListener(listenFd)
	if err != nil {
		return err
	}
	d.add(c, conn{listen: true, peer: -1})
	return nil
}

// Close tears down every pair and the CQ, as the process's exit does; the loop's connections
// are the caller's to close.
func (d *Driver) Close() {
	for i := range d.conns {
		if d.conns[i].qp != nil {
			d.teardown(&d.conns[i])
		}
	}
	for _, r := range d.mrs {
		d.cfg.Dev.DeregMR(r.mr)
	}
	d.cq.Destroy()
}

// Conns lists the loop connections the driver holds.
func (d *Driver) Conns() []loop.ConnID {
	var cs []loop.ConnID
	for _, c := range d.conns {
		if c.open {
			cs = append(cs, c.id)
		}
	}
	return cs
}

func (d *Driver) add(c loop.ConnID, cs conn) {
	for len(d.conns) <= c.Slot() {
		d.conns = append(d.conns, conn{peer: -1})
	}
	cs.id, cs.open = c, true
	d.conns[c.Slot()] = cs
}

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

// Accept takes the connections waiting on listener c.
func (d *Driver) Accept(c loop.ConnID) {
	for range 64 {
		fd, _, err := unix.Accept(d.lfd)
		if err == unix.EINTR || err == unix.ECONNABORTED {
			continue
		}
		if err != nil {
			return
		}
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
		d.add(id, conn{peer: -1})
	}
}

// Read takes a TCP connection's hello bytes, or, for the completion channel, its events.
func (d *Driver) Read(c loop.ConnID, in []byte) {
	if c == d.chConn {
		d.cq.Events(d.ch)
		return
	}
	cs := d.conn(c)
	if cs == nil {
		return
	}
	if cs.heard+len(in) > helloLen {
		d.fail(c) // a hello is all a pair's TCP connection carries
		return
	}
	cs.heard += copy(cs.hello[cs.heard:], in)
	if cs.heard == helloLen {
		d.named(c)
	}
}

func putHello(b []byte, id core.NodeID, inc uint64, qpn, psn uint32, gid [16]byte) []byte {
	binary.LittleEndian.PutUint32(b[0:], id.Node)
	binary.LittleEndian.PutUint32(b[4:], id.Loop)
	binary.LittleEndian.PutUint64(b[8:], inc)
	binary.LittleEndian.PutUint32(b[16:], qpn)
	binary.LittleEndian.PutUint32(b[20:], psn)
	copy(b[24:40], gid[:])
	return b[:helloLen]
}

func getHello(b []byte) (core.NodeID, uint64, verbs.Remote) {
	r := verbs.Remote{QPN: binary.LittleEndian.Uint32(b[16:]), PSN: binary.LittleEndian.Uint32(b[20:])}
	copy(r.GID[:], b[24:40])
	return core.NodeID{Node: binary.LittleEndian.Uint32(b[0:]), Loop: binary.LittleEndian.Uint32(b[4:])}, binary.LittleEndian.Uint64(b[8:]), r
}

// named takes c's hello, as the TCP driver's named does, and connects the pair: an accepting
// side connects its QP, posts its slots and answers; a dialing side connects on the answer and
// sends an empty SEND, which tells the accepting side it may send.
func (d *Driver) named(c loop.ConnID) {
	cs := &d.conns[c.Slot()]
	id, inc, rem := getHello(cs.hello[:])
	debugf("%v named %v dialed=%v rem=%+v", d.cfg.Self, id, cs.dialed, rem)
	if cs.dialed {
		p := &d.peers[cs.peer]
		if p.id != id || p.known || p.conn != c {
			d.fail(c)
			return
		}
		if err := d.connect(cs, rem); err != nil {
			d.fail(c)
			return
		}
		cs.ready, cs.greet = true, true
		p.known, p.inc, p.fails, p.retryAt = true, inc, 0, 0
		return
	}
	if cs.peer >= 0 {
		d.fail(c)
		return
	}
	i := d.peer(id)
	p := &d.peers[i]
	old, replace := p.conn, p.up
	if replace && p.dialed && (!p.known || p.inc == inc) && less(d.cfg.Self, id) {
		d.fail(c)
		return
	}
	cs.peer = i
	if err := d.newPair(cs); err != nil {
		d.fail(c)
		return
	}
	if err := d.connect(cs, rem); err != nil || !d.sendHello(cs) {
		d.fail(c)
		return
	}
	p = &d.peers[i]
	p.conn, p.up, p.dialed, p.known, p.inc, p.fails, p.retryAt = c, true, false, true, inc, 0, 0
	if replace {
		d.L.Close(old)
		d.drop(&d.conns[old.Slot()])
		d.deliver(&core.Event{Kind: core.EvPeerLost, Peer: id})
	}
}

var debugf = func(string, ...any) {}

func less(a, b core.NodeID) bool { return a.Node < b.Node || a.Node == b.Node && a.Loop < b.Loop }

// newPair makes cs's QP and its rings.
func (d *Driver) newPair(cs *conn) error {
	var err error
	d.serial++
	cs.serial = d.serial & 0xffff
	if cs.qp, err = d.cfg.Dev.NewQP(d.arena, d.cq, sendDepth, slots, 1); err != nil {
		return err
	}
	cs.psn = uint32(d.rand.Uint64()) & 0xffffff
	if cs.hdr, err = unix.Mmap(-1, 0, hdrRing, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON); err != nil {
		return err
	}
	if cs.hdrMR, err = d.cfg.Dev.RegMR(cs.hdr, verbs.AccessLocalWrite); err != nil {
		return err
	}
	if cs.recv, err = unix.Mmap(-1, 0, slots*chunk, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON); err != nil {
		return err
	}
	if cs.recvMR, err = d.cfg.Dev.RegMR(cs.recv, verbs.AccessLocalWrite); err != nil {
		return err
	}
	cs.segs = make([]seg, segRing)
	cs.repost = make([]int, 0, slots)
	cs.credits = slots
	return nil
}

// connect moves cs's QP to RTS toward rem and posts every recv slot.
func (d *Driver) connect(cs *conn, rem verbs.Remote) error {
	if err := cs.qp.Connect(cs.psn, rem); err != nil {
		debugf("%v connect: %v", d.cfg.Self, err)
		return err
	}
	for k := range slots {
		cs.repost = append(cs.repost, k)
	}
	return d.postRecvs(cs)
}

func (d *Driver) sendHello(cs *conn) bool {
	pool := d.L.Context().Pool
	b, err := pool.Alloc(helloLen)
	if err != nil {
		return false
	}
	putHello(pool.Bytes(b), d.cfg.Self, d.inc, cs.qp.Num, cs.psn, d.cfg.Dev.GID)
	if !d.L.Queue(cs.id, b, helloLen, true) {
		pool.Free(b)
		return false
	}
	return true
}

// teardown destroys cs's QP and rings, freeing every Reply buffer it still had queued.
func (d *Driver) teardown(cs *conn) {
	if cs.qp == nil {
		return
	}
	cs.qp.Destroy()
	cs.qp = nil
	for k := cs.done; k < cs.tail; k++ {
		if b := cs.segs[k%segRing].buf; b != core.NoBuf {
			d.frees = append(d.frees, b)
		}
	}
	d.cfg.Dev.DeregMR(cs.hdrMR)
	d.cfg.Dev.DeregMR(cs.recvMR)
	_ = unix.Munmap(cs.hdr)
	_ = unix.Munmap(cs.recv)
	if cs.dec.data != core.NoBuf {
		d.L.Context().Pool.Free(cs.dec.data)
	}
}

func (d *Driver) drop(cs *conn) {
	d.teardown(cs)
	*cs = conn{peer: -1}
}

// free drops the references the outputs executed so far let go of, freeing each buffer that
// none holds: never while an output's actions run, since one buffer may go to several peers.
func (d *Driver) free() {
	for _, b := range d.frees {
		if d.refs[b]--; d.refs[b] <= 0 {
			delete(d.refs, b)
			d.L.Context().Pool.Free(b)
		}
	}
	d.frees = d.frees[:0]
}

// Closed reports c ended by the loop.
func (d *Driver) Closed(c loop.ConnID) { d.closed(c, true) }

func (d *Driver) fail(c loop.ConnID) {
	d.L.Close(c)
	d.closed(c, true)
}

func (d *Driver) closed(c loop.ConnID, deliver bool) {
	cs := d.conn(c)
	if cs == nil {
		return
	}
	i := cs.peer
	d.drop(cs)
	if i < 0 {
		return
	}
	p := &d.peers[i]
	if !p.up || p.conn != c {
		return
	}
	p.up = false
	if p.dialed && !p.known {
		p.retryAt = d.wait(&p.fails)
	}
	if deliver {
		d.forgetIdle(i)
		d.deliver(&core.Event{Kind: core.EvPeerLost, Peer: p.id})
		return
	}
	d.lose(i)
}

func (d *Driver) forgetIdle(i int) {
	if p := &d.peers[i]; !p.up && !p.dialed && !p.lost {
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
}

func (d *Driver) wait(fails *int) core.Tick {
	w := min(firstBackoff<<min(*fails, 16), maxBackoff)
	*fails++
	return d.L.Context().Now + w/2 + core.Tick(d.rand.Below(uint64(w/2)+1))
}

func (d *Driver) lose(i int) {
	if !d.peers[i].lost {
		d.peers[i].lost = true
		d.lost = append(d.lost, i)
	}
}

func (d *Driver) deliver(ev *core.Event) {
	d.free()
	d.ev = *ev
	d.L.Deliver(&d.ev)
}

// Execute queues a NetSend on its peer's pair, dialing one if there is none.
func (d *Driver) Execute(a *core.Action) {
	if a.Kind != core.ActNetSend || a.Peer == d.cfg.Self {
		panic(fmt.Sprintf("rdmanet: loop %v's network driver executes no %+v", d.cfg.Self, *a))
	}
	if a.Reply && a.Msg.Buf != core.NoBuf {
		d.refs[a.Msg.Buf]++
		d.frees = append(d.frees, a.Msg.Buf) // the action's own reference
	}
	i := d.peer(a.Peer)
	if d.peers[i].lost {
		return // its pending PeerLost covers this send too
	}
	if !d.peers[i].up && !d.dial(i) {
		d.lose(i)
		return
	}
	cs := &d.conns[d.peers[i].conn.Slot()]
	if !d.frame(cs, a) {
		d.L.Close(cs.id)
		d.closed(cs.id, false)
	}
}

func (d *Driver) dial(i int) bool {
	p := &d.peers[i]
	if d.L.Context().Now < p.retryAt {
		return false
	}
	p.dialed = true
	fd, err := d.cfg.Dial(p.id)
	if err != nil {
		p.retryAt = d.wait(&p.fails)
		return false
	}
	c, err := d.L.AddConn(fd, true)
	if err != nil {
		_ = unix.Close(fd)
		p.retryAt = d.wait(&p.fails)
		return false
	}
	d.add(c, conn{peer: i, dialed: true})
	cs := &d.conns[c.Slot()]
	p = &d.peers[i]
	p.conn, p.up, p.dialed, p.known = c, true, true, false
	return d.newPair(cs) == nil && d.sendHello(cs)
}

// frame queues a's header and inline bytes from the header ring and its data from its pool
// buffer, whose last SEND holds a reference to a Reply buffer until it completes; it queues all
// of the frame or, when the pair's limits cannot take it, none.
func (d *Driver) frame(cs *conn, a *core.Action) bool {
	inline := a.Msg.Inline()
	var data []byte
	if a.Msg.Buf != core.NoBuf {
		data = d.L.Context().Pool.Bytes(a.Msg.Buf)
	}
	n := hdrLen + len(inline)
	if cs.queued+n+len(data) > maxQueued || cs.tail-cs.done+1+(len(data)+chunk-1)/chunk > segRing {
		return false
	}
	w := cs.hdrW
	if int(w%hdrRing)+n > hdrRing {
		w += hdrRing - w%hdrRing // wrap: a segment is contiguous
	}
	if w+uint32(n)-cs.hdrR > hdrRing {
		return false
	}
	var lkey uint32
	if len(data) > 0 {
		var ok bool
		if lkey, ok = d.lkey(data); !ok {
			return false
		}
	}
	b := cs.hdr[w%hdrRing:]
	binary.LittleEndian.PutUint32(b, uint32(len(data)))
	binary.LittleEndian.PutUint16(b[4:], uint16(len(inline)))
	copy(b[hdrLen:], inline)
	cs.hdrW = w + uint32(n)
	addr := uint64(verbs.Addr(cs.hdr)) + uint64(w%hdrRing)
	if last := &cs.segs[(cs.tail-1+segRing)%segRing]; cs.tail > cs.posted && last.buf == core.NoBuf && last.lkey == cs.hdrMR.Lkey &&
		last.addr+uint64(last.n) == addr && last.n+uint32(n) <= chunk {
		last.n += uint32(n)
		last.hdr = cs.hdrW
	} else {
		d.queue(cs, seg{addr: addr, n: uint32(n), lkey: cs.hdrMR.Lkey, buf: core.NoBuf, hdr: cs.hdrW})
	}
	cs.queued += n + len(data)
	base := uint64(verbs.Addr(data))
	for off := 0; off < len(data); off += chunk {
		s := seg{addr: base + uint64(off), n: uint32(min(chunk, len(data)-off)), lkey: lkey, buf: core.NoBuf, hdr: cs.hdrW}
		if off+chunk >= len(data) && a.Reply {
			s.buf = a.Msg.Buf
			d.refs[a.Msg.Buf]++
		}
		d.queue(cs, s)
	}
	return true
}

func (d *Driver) queue(cs *conn, s seg) {
	cs.segs[cs.tail%segRing] = s
	cs.tail++
}

// lkey finds the registered pool region holding b, registering the pool's new regions.
func (d *Driver) lkey(b []byte) (uint32, bool) {
	a := uint64(verbs.Addr(b))
	for range 2 {
		for _, r := range d.mrs {
			if a >= r.base && a+uint64(len(b)) <= r.end {
				return r.mr.Lkey, true
			}
		}
	regions:
		for _, reg := range d.L.Context().Pool.(*loop.Pool).Regions() {
			base := uint64(verbs.Addr(reg))
			for _, r := range d.mrs {
				if r.base == base {
					continue regions
				}
			}
			mr, err := d.cfg.Dev.RegMR(reg, verbs.AccessLocalWrite)
			if err != nil {
				return 0, false
			}
			d.mrs = append(d.mrs, region{base: base, end: base + uint64(len(reg)), mr: mr})
		}
	}
	return 0, false
}

// Flush handles the CQ's completions, delivers what they complete and the PeerLost events
// deferred, then posts what each pair has queued and its credits allow, one post per pair.
func (d *Driver) Flush() bool {
	d.free()
	more := d.reap()
	for k := range d.conns {
		cs := &d.conns[k]
		if cs.open && cs.qp != nil && cs.ready {
			if !d.post(cs) {
				d.fail(cs.id)
			}
		}
	}
	n := len(d.lost)
	for k := range n {
		i := d.lost[k]
		p := &d.peers[i]
		p.lost = false
		id := p.id
		d.forgetIdle(i)
		d.deliver(&core.Event{Kind: core.EvPeerLost, Peer: id})
	}
	d.lost = d.lost[:copy(d.lost, d.lost[n:])]
	d.free()
	return more || len(d.lost) > 0
}

// reap polls up to a budget of completions, then arms the CQ and polls again to close the race
// with a completion that came before the arm; it reports whether completions are left.
func (d *Driver) reap() bool {
	for budget := 0; budget < 1024; {
		got := d.cq.Poll(d.wcs, 64)
		if got == 0 {
			if d.cq.Arm() != nil {
				return true
			}
			if got = d.cq.Poll(d.wcs, 64); got == 0 {
				return false
			}
		}
		budget += got
		for k := range got {
			d.complete(verbs.ReadWC(d.wcs, k))
		}
	}
	return true
}

const (
	recvBit = 1 << 63
	emptyK  = 0xffffff // an empty SEND's segment number
)

// complete takes one work completion: wr_id holds the pair's slot, its serial, so one of a pair
// since torn down is ignored, and the segment or recv slot.
func (d *Driver) complete(wc verbs.WC) {
	debugf("%v wc %+v", d.cfg.Self, wc)
	slot, serial, k := int(wc.ID>>24&0xffff), uint32(wc.ID>>40&0xffff), int(wc.ID&0xffffff)
	if slot >= len(d.conns) {
		return
	}
	cs := &d.conns[slot]
	if !cs.open || cs.qp == nil || cs.serial != serial {
		return
	}
	if wc.Status != 0 {
		d.fail(cs.id)
		return
	}
	if wc.ID&recvBit == 0 {
		cs.sqOut--
		if k == emptyK {
			return
		}
		sg := &cs.segs[cs.done%segRing]
		cs.done++
		cs.queued -= int(sg.n)
		cs.hdrR = sg.hdr
		if sg.buf != core.NoBuf {
			d.frees = append(d.frees, sg.buf)
		}
		return
	}
	if wc.HasImm {
		cs.credits += int(wc.Imm)
	}
	cs.ready = true
	cs.owed++
	cs.repost = append(cs.repost, k)
	if !d.decode(cs, cs.recv[k*chunk:k*chunk+int(wc.ByteLen)]) {
		d.fail(cs.id)
	}
}

// decode feeds in, one SEND's bytes, to cs's frame decoder, delivering each frame completed.
func (d *Driver) decode(cs *conn, in []byte) bool {
	pool := d.L.Context().Pool
	dec := &cs.dec
	for len(in) > 0 {
		switch {
		case dec.got < hdrLen:
			n := copy(dec.head[dec.got:], in)
			dec.got, in = dec.got+n, in[n:]
			if dec.got == hdrLen {
				dec.dlen = int(binary.LittleEndian.Uint32(dec.head[:]))
				dec.ilen = int(binary.LittleEndian.Uint16(dec.head[4:]))
				if dec.ilen > core.MaxInlineMsg || dec.dlen > core.MaxMsgData {
					return false
				}
			}
		case dec.got < hdrLen+dec.ilen:
			n := copy(dec.inline[dec.got-hdrLen:dec.ilen], in)
			dec.got, in = dec.got+n, in[n:]
		default:
			if dec.data == core.NoBuf {
				b, err := pool.Alloc(dec.dlen)
				if err != nil {
					return false
				}
				dec.data, dec.dataGot = b, 0
			}
			n := copy(pool.Bytes(dec.data)[dec.dataGot:dec.dlen], in)
			dec.dataGot, in = dec.dataGot+n, in[n:]
		}
		if dec.got == hdrLen+dec.ilen && (dec.dlen == 0 || dec.data != core.NoBuf && dec.dataGot == dec.dlen) {
			d.ev = core.Event{Kind: core.EvNetRecv, Peer: d.peers[cs.peer].id}
			d.ev.Msg.Len = uint16(copy(d.ev.Msg.Body[:], dec.inline[:dec.ilen]))
			d.ev.Msg.Buf = dec.data
			if dec.dlen == 0 {
				d.ev.Msg.Buf = core.NoBuf
			}
			*dec = decoder{data: core.NoBuf}
			id := cs.id
			d.deliver(&d.ev)
			if d.conn(id) == nil {
				return true // the delivery's actions ended the pair
			}
		}
	}
	return true
}

func (d *Driver) wrID(cs *conn, k int) uint64 {
	return uint64(cs.serial)<<40 | uint64(cs.id.Slot())<<24 | uint64(k&0xffffff)
}

func (d *Driver) postRecvs(cs *conn) error {
	if len(cs.repost) == 0 {
		return nil
	}
	base := uint64(verbs.Addr(cs.recv))
	for j, k := range cs.repost {
		next := uintptr(0)
		if j+1 < len(cs.repost) {
			next = d.rwr + uintptr((j+1)*verbs.RecvWRSize)
		}
		verbs.SetRecvWR(d.rwr+uintptr(j*verbs.RecvWRSize), d.rsge+uintptr(j*verbs.SGESize), recvBit|d.wrID(cs, k), next,
			base+uint64(k*chunk), chunk, cs.recvMR.Lkey)
	}
	cs.repost = cs.repost[:0]
	return cs.qp.PostRecv(d.rwr)
}

// post posts cs's recv slots back, then its queued segments as one chain, each carrying the
// credits owed, keeping one credit back for an empty SEND that returns credits alone.
func (d *Driver) post(cs *conn) bool {
	if d.postRecvs(cs) != nil {
		return false
	}
	n := 0
	add := func(k int, addr uint64, size, lkey uint32) {
		wr, sge := d.swr+uintptr(n*verbs.SendWRSize), d.ssge+uintptr(n*verbs.SGESize)
		verbs.SetSendWR(wr, sge, d.wrID(cs, k), wr+verbs.SendWRSize, addr, size, lkey, verbs.OpSendWithImm, verbs.FlagSignaled, uint32(cs.owed))
		if size == 0 {
			verbs.SetSendWRNoSGE(wr)
		}
		cs.owed = 0
		cs.credits--
		cs.sqOut++
		n++
	}
	for cs.posted < cs.tail && cs.credits > 1 && cs.sqOut < sendDepth && n < postMax {
		s := &cs.segs[cs.posted%segRing]
		add(cs.posted, s.addr, s.n, s.lkey)
		cs.posted++
	}
	if (cs.greet || cs.owed >= slots/2) && cs.credits >= 1 && cs.sqOut < sendDepth && n < postMax {
		cs.greet = false
		add(emptyK, 0, 0, 0)
	}
	if n == 0 {
		return true
	}
	verbs.SetSendWRNext(d.swr+uintptr((n-1)*verbs.SendWRSize), 0)
	err := cs.qp.PostSend(d.swr)
	debugf("%v post %d: %v", d.cfg.Self, n, err)
	return err == nil
}
