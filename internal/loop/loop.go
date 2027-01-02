package loop

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync/atomic"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/trace"
	"golang.org/x/sys/unix"
)

// Machine is the state machine a loop runs; one that owns several dispatches to them itself.
type Machine interface {
	OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action
}

// Driver turns the bytes a loop reads from a connection into events and executes the actions
// the loop does not itself, which are all but SetTimer.
type Driver interface {
	// Read consumes all of in, read from c, handing the loop each event it completes through
	// Deliver; for a connection the driver owns, in is the loop's read buffer, a scratch space
	// the driver may read c into with Readv.
	Read(c ConnID, in []byte)
	// Closed reports that c reached its end or failed and the loop closed it.
	Closed(c ConnID)
	// Execute runs a NetSend or disk action; it must not call Deliver, whose action buffer it is reading from.
	Execute(a *core.Action)
	// Accept reports that listener c has connections waiting.
	Accept(c ConnID)
	// Flush runs once a pass, after the loop has handled its events and before it writes: the
	// driver delivers what Execute deferred, and reports whether it holds more for the next pass.
	Flush() bool
}

// Disk is a ring of disk I/O a loop drives: the loop watches Fd, collects completions every pass
// and submits once at the end of a pass.
type Disk interface {
	// Fd turns readable when completions arrive.
	Fd() int
	// Reap appends every completion waiting to evs.
	Reap(evs []core.Event) []core.Event
	// Submit hands the kernel what Execute queued since the last Submit, in one io_uring_enter
	// that never waits, and returns that call, Submit 0 when it made none.
	Submit() Enter
	// Waiting reports a completion to reap, or a queued submission the ring can take now,
	// either of which the loop must not block on.
	Waiting() bool
}

// Enter is one io_uring_enter: the entries and min_complete passed, the entries the kernel took
// and the error it returned.
type Enter struct {
	Submit, Wait, Took uint32
	Errno              unix.Errno
}

// ConnID is the number a loop gives a connection, the one its trace records name it by: its
// slot in the low 32 bits and, above them, how many connections held the slot before it, so an
// ID kept past its connection's close names nothing; it is also the connection's epoll token, so a
// readiness reported for a connection closed in the same pass names nothing either.
type ConnID uint64

// Slot is c's slot, the index of its entry in the loop's connections.
func (c ConnID) Slot() int { return int(uint32(c)) }

// Config sets up a loop; zero fields take their defaults.
type Config struct {
	Node uint32
	ID   uint16
	Pool core.BufPool
	// ReadBudget is the most a pass reads from one connection, 256 KiB by default.
	ReadBudget int
	// InboxSize is the events the inbox holds, a power of two, 1,024 by default.
	InboxSize int
	// InboxBudget is the most inbox events a pass handles, 256 by default.
	InboxBudget int
	// QueueCap is the bytes queued for writing above which the loop stops reading clients, 16 MiB by default.
	QueueCap int
	// Trace, when set, receives a record of every event, action and syscall.
	Trace *trace.Ring
	// Kept, when set beside Trace, receives a copy of each record whose name a recorder persists.
	Kept    *trace.Ring
	MsgType func(*core.Msg) uint64
	// PlantBlock plants a loop that blocks in Wait with work pending, for a run that must catch it.
	PlantBlock bool
}

// maxIOV is the most frames a connection holds queued, and so the most one writev gathers.
const maxIOV = 64

// Loop is one event loop: its kernel, its machine and driver, connections, timers and inbox.
type Loop struct {
	cfg     Config
	k       Kernel
	m       Machine
	d       Driver
	ctx     core.Context
	clocks  core.Clocks
	pass    uint64
	ready   []Ready
	rbuf    []byte
	conns   []conn
	dirty   []ConnID
	closing []ConnID
	hot     int
	queued  int
	capped  bool
	timers  core.Timers
	fire    []core.TimerID
	armed   core.Tick
	inbox   *Inbox
	disk    Disk
	evs     []core.Event
	later   bool
	paused  []ConnID
	drain   [8]byte
	ev      core.Event
	out     []core.Action
	iov     [maxIOV]unix.Iovec
	stopped atomic.Bool
	// lostAt starts the second in which the kept ring took a PeerLost of each of lostNodes, and
	// turned away lostDropped of other nodes.
	lostAt      core.Tick
	lostNodes   [lostBudget]uint32
	lostN       int
	lostDropped uint64
	// shards, handoffs and logs are the round driver's: the shards on this loop, their hand-offs
	// to each disk's owner, and the logs this loop owns; held is the mail for IDs not yet added,
	// in arrival order, and added says a shard was added since it was last looked at; starved
	// counts the batches its logs failed with ErrBatchStarved.
	shards   []shard
	handoffs []*handoff
	logs     []*Log
	unposted int
	held     []Mail
	added    bool
	starved  uint64
}

type conn struct {
	id   ConnID
	fd   int
	open bool
	// held keeps a slot whose failed write the driver has not been told of from being reused.
	held    bool
	peer    bool
	dirty   bool
	blocked bool
	out     bool
	muted   bool
	listen  bool
	own     bool
	// err is the errno a read or write failed with when the loop closed the connection, 0 for an
	// end of stream or a close the driver asked for.
	err    unix.Errno
	left   int
	queued int
	until  core.Tick
	frames [maxIOV]frame
	head   int
	n      int
	// corked is set from Cork to Uncork, and before then counts the frames queued earlier.
	corked bool
	before int
	// first is QueueFirst's bytes until they are written.
	first []byte
}

type frame struct {
	buf  core.IOBuf
	off  uint32
	len  uint32
	free bool
	// kept is a frame queued in place in a buffer it holds a Keep on, released once written.
	kept bool
	// first is QueueFirst's frame, whose bytes are the connection's first and not buf's.
	first bool
}

// New makes a loop over k running m, whose connections' bytes go to d, and reads k's clocks: the
// first pass delivers Resumed if the node stood still since.
func New(cfg Config, k Kernel, m Machine, d Driver) *Loop {
	if cfg.ReadBudget == 0 {
		cfg.ReadBudget = 256 << 10
	}
	if cfg.InboxSize == 0 {
		cfg.InboxSize = 1024
	}
	if cfg.InboxBudget == 0 {
		cfg.InboxBudget = 256
	}
	if cfg.QueueCap == 0 {
		cfg.QueueCap = 16 << 20
	}
	return &Loop{
		cfg:    cfg,
		k:      k,
		m:      m,
		d:      d,
		ctx:    core.Context{Pool: cfg.Pool},
		clocks: k.Clocks(),
		ready:  make([]Ready, 0, 1024),
		rbuf:   make([]byte, cfg.ReadBudget),
		inbox:  newInbox(cfg.InboxSize, k),
		out:    make([]core.Action, 0, 64),
		fire:   make([]core.TimerID, 0, 64),
	}
}

// Inbox is the loop's inbox, which any goroutine may post to.
func (l *Loop) Inbox() *Inbox { return l.inbox }

// Context is the loop's context as of its latest pass.
func (l *Loop) Context() *core.Context { return &l.ctx }

// Passes is the number of passes the loop has made.
func (l *Loop) Passes() uint64 { return l.pass }

// AddConn takes over fd, a non-blocking stream to a peer loop or, without peer, a client, and
// returns its ID, in the lowest slot free.
func (l *Loop) AddConn(fd int, peer bool) (ConnID, error) {
	fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return 0, fmt.Errorf("loop: flags of fd %d: %w", fd, err)
	}
	if fl&unix.O_NONBLOCK == 0 {
		return 0, fmt.Errorf("loop: fd %d is blocking", fd)
	}
	id := len(l.conns)
	for i := range l.conns {
		if !l.conns[i].open && !l.conns[i].held {
			id = i
			break
		}
	}
	if id >= int(TokenDisk&math.MaxUint32) {
		return 0, errors.New("loop: out of connection IDs")
	}
	c := ConnID(id)
	if id == len(l.conns) {
		l.conns = append(l.conns, conn{})
	} else {
		c = l.conns[id].id + 1<<32
	}
	l.syscall(trace.SysEpollCtl, uint64(c), 1, 0)
	if err := l.k.Watch(fd, uint64(c)); err != nil {
		return 0, err
	}
	l.conns[id] = conn{id: c, fd: fd, open: true, peer: peer}
	if cap(l.dirty) < len(l.conns) {
		l.dirty = append(make([]ConnID, 0, 2*len(l.conns)), l.dirty...)
		l.closing = append(make([]ConnID, 0, 2*len(l.conns)), l.closing...)
	}
	if !peer && l.capped {
		l.conns[id].muted = true
		l.interest(c)
	}
	return c, nil
}

// AddListener takes over fd, a non-blocking listening socket, as a connection the loop reports
// to its driver's Accept, before any connection's bytes, whenever connections wait on it.
func (l *Loop) AddListener(fd int) (ConnID, error) {
	c, err := l.AddConn(fd, true)
	if err == nil {
		l.conns[c.Slot()].listen = true
	}
	return c, err
}

// AttachDisk makes d the loop's disk ring, watched under TokenDisk; a loop has at most one.
func (l *Loop) AttachDisk(d Disk) error {
	if l.disk != nil {
		return errors.New("loop: a disk ring is attached already")
	}
	l.syscall(trace.SysEpollCtl, uint64(TokenDisk), 1, 0)
	if err := l.k.Watch(d.Fd(), TokenDisk); err != nil {
		return err
	}
	l.disk = d
	l.evs = make([]core.Event, 0, 256)
	return nil
}

// Queue queues the first n bytes of b to be written to c in this pass's writev, freeing b once
// written when free is set; false when c holds maxIOV frames already, is closed, or n is not in
// 1 to b's length.
func (l *Loop) Queue(c ConnID, b core.IOBuf, n int, free bool) bool {
	cn := l.conn(c)
	if cn == nil || cn.n == maxIOV || n <= 0 || n > len(l.ctx.Pool.Bytes(b)) {
		return false
	}
	l.push(cn, c, frame{buf: b, len: uint32(n), free: free})
	return true
}

// QueueKept queues bytes from off to end of b, a buffer its owner may free first, to be written to
// c in place: the loop keeps b (Keep) until they are written or c closes, and never grows the
// frame; false as Queue.
func (l *Loop) QueueKept(c ConnID, b core.IOBuf, off, end int) bool {
	cn := l.conn(c)
	if cn == nil || cn.n == maxIOV || off < 0 || end <= off || end > len(l.ctx.Pool.Bytes(b)) {
		return false
	}
	l.ctx.Pool.Keep(b)
	l.push(cn, c, frame{buf: b, off: uint32(off), len: uint32(end), kept: true})
	return true
}

// QueueFirst queues b, on the Go heap and the loop's until written, as the first bytes ever sent on c,
// so that a connection opens with the pool full.
func (l *Loop) QueueFirst(c ConnID, b []byte) {
	cn := l.conn(c)
	if cn == nil {
		return
	}
	if cn.n != 0 || len(b) == 0 {
		panic(fmt.Sprintf("loop: %d first bytes for connection %d behind %d frames", len(b), c, cn.n))
	}
	cn.first = b
	l.push(cn, c, frame{len: uint32(len(b)), first: true})
}

func (l *Loop) push(cn *conn, c ConnID, f frame) {
	cn.frames[(cn.head+cn.n)%maxIOV] = f
	cn.n++
	n := int(f.len - f.off)
	cn.queued += n
	l.queued += n
	if !cn.dirty {
		cn.dirty = true
		l.dirty = append(l.dirty, c)
	}
}

// done gives back a frame of cn written or dropped.
func (l *Loop) done(cn *conn, f *frame) {
	switch {
	case f.first:
		cn.first = nil
	case f.free:
		l.ctx.Pool.Free(f.buf)
	case f.kept:
		l.ctx.Pool.Release(f.buf)
	}
}

// Own makes the driver read c itself, into buffers it chooses: when c is readable the loop calls
// Read(c, scratch), and the driver reads with Readv, into scratch or its own buffers.
func (l *Loop) Own(c ConnID) {
	if cn := l.conn(c); cn != nil {
		cn.own = true
	}
}

// Readv reads from c, a connection the driver owns, into bufs in one readv, within what is left
// of c's read budget for the pass, and returns the bytes read: 0 when none wait or the budget is
// spent. ended reports that c reached its end or failed, and the loop closed it; the driver then
// takes it as Closed, which the loop does not call.
func (l *Loop) Readv(c ConnID, bufs [][]byte) (n int, ended bool) {
	cn := l.conn(c)
	if cn == nil {
		return 0, true
	}
	k, left := 0, cn.left
	for _, b := range bufs {
		if k == maxIOV || left == 0 {
			break
		}
		if m := min(len(b), left); m > 0 {
			l.iov[k].Base = &b[0]
			l.iov[k].SetLen(m)
			k++
			left -= m
		}
	}
	if k == 0 {
		return 0, false
	}
	n, err := rawReadv(cn.fd, l.iov[:k])
	l.syscall(trace.SysRead, uint64(c), uint64(max(n, 0)), 0)
	clear(l.iov[:k])
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
		return 0, false
	case err != 0 || n == 0:
		cn.err = err
		l.Close(c)
		return 0, true
	}
	cn.left -= n
	if cn.left == 0 {
		l.hot++
	}
	return n, false
}

// Tail is the buffer of the last frame queued on c and the bytes it queues, or false when c has
// none queued, or its last is QueueKept's, QueueFirst's or from before Cork: a buffer whose frame was written in full is gone, freed
// if Queue was asked to.
func (l *Loop) Tail(c ConnID) (core.IOBuf, int, bool) {
	cn := l.conn(c)
	if cn == nil || cn.n == 0 || cn.corked && cn.n == cn.before {
		return core.NoBuf, 0, false
	}
	f := &cn.frames[(cn.head+cn.n-1)%maxIOV]
	if f.kept || f.first {
		return core.NoBuf, 0, false
	}
	return f.buf, int(f.len), true
}

// Grow queues n more bytes of the buffer Tail reports, which must hold them.
func (l *Loop) Grow(c ConnID, n int) {
	cn := l.conn(c)
	if cn == nil || cn.n == 0 || n <= 0 {
		panic(fmt.Sprintf("loop: growing connection %d's last frame by %d bytes", c, n))
	}
	f := &cn.frames[(cn.head+cn.n-1)%maxIOV]
	if int(f.len)+n > len(l.ctx.Pool.Bytes(f.buf)) {
		panic(fmt.Sprintf("loop: growing connection %d's last frame by %d bytes", c, n))
	}
	f.len += uint32(n)
	cn.queued += n
	l.queued += n
	if !cn.dirty {
		cn.dirty = true
		l.dirty = append(l.dirty, c)
	}
}

// Cork keeps what is queued on c from now on unwritten until Uncork.
func (l *Loop) Cork(c ConnID) {
	if cn := l.conn(c); cn != nil {
		cn.corked, cn.before = true, cn.n
	}
}

// Uncork lets what Cork kept go out at the end of the pass.
func (l *Loop) Uncork(c ConnID) {
	cn := l.conn(c)
	if cn == nil || !cn.corked {
		return
	}
	if cn.corked = false; cn.n > 0 && !cn.dirty {
		cn.dirty = true
		l.dirty = append(l.dirty, c)
	}
}

// ready is how many of the frames queued may be written.
func (cn *conn) ready() int {
	if cn.corked {
		return cn.before
	}
	return cn.n
}

// Queued is the bytes queued for writing over every connection.
func (l *Loop) Queued() int { return l.queued }

// QueuedOn is the bytes queued for writing to c, 0 once c is closed.
func (l *Loop) QueuedOn(c ConnID) int {
	if cn := l.conn(c); cn != nil {
		return cn.queued
	}
	return 0
}

// Pause stops reporting c until the first pass at or after until: a listener to Accept, for an
// accept error that lasts while it stays readable; a peer connection to Read, for a driver that
// holds it back, which that pass then reads whether or not bytes wait. A paused peer that hangs up
// is closed and reported Closed. A connection paused already keeps its pause's end.
func (l *Loop) Pause(c ConnID, until core.Tick) {
	cn := l.conn(c)
	if cn == nil || !cn.listen && !cn.peer {
		return
	}
	if !cn.muted {
		cn.muted, cn.until = true, until
		l.interest(c)
		l.paused = append(l.paused, c)
	}
}

// Unpause ends c's pause, if it has one, in the next pass.
func (l *Loop) Unpause(c ConnID) {
	if cn := l.conn(c); cn != nil {
		cn.until = l.ctx.Now
	}
}

// resume watches again each paused connection whose pause is over, and reads a paused peer.
func (l *Loop) resume() {
	k := 0
	for _, c := range l.paused {
		cn := l.conn(c)
		switch {
		case cn == nil:
		case cn.until > l.ctx.Now:
			l.paused[k] = c
			k++
		default:
			cn.muted = false
			l.interest(c)
			if !cn.listen {
				l.ready = append(l.ready, Ready{Token: uint64(c), In: true})
			}
		}
	}
	l.paused = l.paused[:k]
}

// deadline is the earliest timer or end of a pause, false when there is none.
func (l *Loop) deadline() (core.Tick, bool) {
	at, ok := l.timers.Earliest()
	for _, c := range l.paused {
		if cn := l.conn(c); cn != nil && (!ok || cn.until < at) {
			at, ok = cn.until, true
		}
	}
	return at, ok
}

// Pending is what a loop still has to do.
type Pending struct {
	// Work is set while the loop must not block: an inbox event queued, a timer due, a frame
	// queued since the last flush, a connection that filled its read budget in the last pass,
	// events the driver deferred, or a failed write reported to it after its Flush.
	Work bool
	// Deadline is the earliest timer or end of a pause, 0 when there is none.
	Deadline core.Tick
}

// Pending reports what the loop still has to do.
func (l *Loop) Pending() Pending {
	var p Pending
	if at, ok := l.deadline(); ok {
		p.Deadline = at
		p.Work = at <= l.ctx.Now
	}
	p.Work = p.Work || l.hot > 0 || l.later || l.unposted > 0 || l.sendable() || len(l.dirty) > 0 || l.inbox.ready() || l.disk != nil && l.disk.Waiting()
	return p
}

// Pass is one turn of the loop: wait, read the clocks, note a stop in the context's Stood, deliver
// Resumed if the node stood still since the last pass, fire the timers due, watch again the
// connections whose pause is over, deliver disk completions, handle the inbox, then peer
// connections before clients, write each connection once, stop or resume reading clients at the
// queue cap, submit disk I/O and arm the timer. Now and Raw never go back: a reading below the last one leaves them where they were,
// and delivers Resumed.
func (l *Loop) Pass() {
	p := l.Pending()
	l.turn(p, p)
}

// PassAfter is Pass by a kernel that makes it only once the loop has something to do: rest is what was pending as the loop went to wait.
func (l *Loop) PassAfter(rest Pending) { l.turn(l.Pending(), rest) }

func (l *Loop) turn(p, rest Pending) {
	l.ready = l.k.Wait(l.ready[:0], l.cfg.PlantBlock || !p.Work)
	c := l.k.Clocks()
	resumed := core.Resumed(l.clocks, c, core.ResumeThreshold)
	due, bound := l.clocks.Boot, rest.Work || rest.Deadline != 0
	if !rest.Work {
		due = max(due, rest.Deadline)
	}
	l.clocks = c
	l.ctx.Now, l.ctx.Raw = max(l.ctx.Now, c.Boot), max(l.ctx.Raw, c.Raw)
	l.ctx.Slept, l.ctx.Marker = c.Boot-c.Mono, c.Marker
	if bound && c.Boot >= due+core.StopAfter {
		l.ctx.Stood = l.ctx.Now
	}
	l.pass++
	l.hot = 0
	l.syscall(trace.SysEpollWait, uint64(len(l.ready)), 0, 0)
	for _, lg := range l.logs {
		if lg.log != nil {
			lg.log.Hold()
		}
	}
	if resumed {
		l.ev = core.Event{Kind: core.EvResumed}
		l.Deliver(&l.ev)
	}
	l.fire = l.fire[:0]
	for {
		id, ok := l.timers.PopDue(l.ctx.Now)
		if !ok {
			break
		}
		l.fire = append(l.fire, id)
	}
	for _, id := range l.fire {
		// A timer an earlier one's handler armed again waits for its new deadline.
		if l.timers.Armed(id) {
			continue
		}
		l.ev = core.Event{Kind: core.EvTimer, Timer: id}
		if id == poolWaitTimer && len(l.logs) > 0 {
			l.record(trace.EventRecord(&l.ev, l.cfg.MsgType))
			continue
		}
		if id == disklog.TrimTimer && len(l.logs) > 0 {
			l.record(trace.EventRecord(&l.ev, l.cfg.MsgType))
			recovering := false
			for _, lg := range l.logs {
				if lg.log != nil {
					lg.onDisk(&l.ev)
				} else {
					recovering = true
				}
			}
			if !recovering {
				continue
			}
			l.ev = core.Event{Kind: core.EvTimer, Timer: id}
		}
		l.Deliver(&l.ev)
	}
	if l.armed <= l.ctx.Now {
		l.armed = 0
	}
	l.resume()
	for _, r := range l.ready {
		switch r.Token {
		case TokenWake:
			l.inbox.notified.Store(false)
		case TokenDisk:
			n, _ := rawRead(l.disk.Fd(), l.drain[:])
			l.syscall(trace.SysRead, uint64(TokenDisk), uint64(max(n, 0)), 0)
		}
	}
	if l.disk != nil {
		l.evs = l.disk.Reap(l.evs[:0])
		for i := range l.evs {
			ev := &l.evs[i]
			if lg := l.logOf(ev.IO); lg != nil {
				l.record(trace.EventRecord(ev, l.cfg.MsgType))
				lg.onDisk(ev)
				continue
			}
			l.Deliver(ev)
		}
	}
	for range l.cfg.InboxBudget {
		if !l.inbox.pop(&l.ev) {
			break
		}
		if l.ev.Kind == core.EvHandoff || l.ev.Kind == core.EvNotice || l.ev.Kind == core.EvMail {
			l.handoff(&l.ev)
			continue
		}
		l.Deliver(&l.ev)
	}
	l.handle(true)
	l.handle(false)
	l.endRounds()
	l.later = l.d.Flush()
	l.flush()
	l.applyCap()
	if l.disk != nil {
		if e := l.disk.Submit(); e.Submit > 0 {
			l.record(trace.Record{Name: trace.SysIOUringEnter, Fields: [trace.MaxFields]uint64{uint64(e.Submit), uint64(e.Wait), uint64(e.Took), uint64(e.Errno)}})
		}
	}
	if at, ok := l.deadline(); ok && at != l.armed {
		l.armed = at
		l.syscall(trace.SysTimerfdSettime, uint64(at), 0, 0)
		l.k.Arm(at)
	}
}

// Run makes passes until Stop, on an OS thread no other goroutine uses: the kernel completes disk I/O on the thread that submitted it,
// and not while that thread sleeps uninterruptibly, which may be until the I/O completes.
func (l *Loop) Run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for !l.stopped.CompareAndSwap(true, false) {
		l.Pass()
	}
}

// Stop ends the current or next Run after its current pass; any goroutine may call it.
func (l *Loop) Stop() {
	l.stopped.Store(true)
	l.k.Wake()
}

// Deliver hands ev to the machine and executes the actions it emits.
func (l *Loop) Deliver(ev *core.Event) {
	l.record(trace.EventRecord(ev, l.cfg.MsgType))
	l.out = l.m.OnEvent(&l.ctx, ev, l.out[:0])
	l.execute()
}

// execute records and executes the actions in l.out.
func (l *Loop) execute() {
	for i := range l.out {
		a := &l.out[i]
		l.record(trace.ActionRecord(a, l.cfg.MsgType))
		if a.Kind == core.ActSetTimer {
			l.timers.Set(a.Timer, a.At)
		} else {
			l.d.Execute(a)
		}
	}
}

func (l *Loop) handle(peer bool) {
	for _, r := range l.ready {
		if r.Token >= TokenDisk {
			continue
		}
		c := ConnID(r.Token)
		cn := l.conn(c)
		if cn == nil || cn.peer != peer {
			continue
		}
		if cn.listen {
			if r.In {
				l.d.Accept(c)
			}
			continue
		}
		if r.Out && cn.blocked {
			cn.blocked = false
			if !cn.dirty {
				cn.dirty = true
				l.dirty = append(l.dirty, c)
			}
		}
		switch {
		case r.Hup && cn.muted && peer:
			if e, err := unix.GetsockoptInt(cn.fd, unix.SOL_SOCKET, unix.SO_ERROR); err == nil {
				cn.err = unix.Errno(e)
			}
			l.Close(c)
			l.d.Closed(c)
		case (r.In || r.Hup) && (peer || l.queued < l.cfg.QueueCap):
			l.read(c)
		case r.Hup && cn.muted:
			// A muted client is reported only for a hang-up or error, which no mask stops: it
			// would be reported every pass until the cap clears.
			l.Close(c)
			l.d.Closed(c)
		}
	}
}

func (l *Loop) read(c ConnID) {
	cn := &l.conns[c.Slot()]
	if cn.own {
		cn.left = l.cfg.ReadBudget
		l.d.Read(c, l.rbuf)
		return
	}
	n, err := rawRead(cn.fd, l.rbuf)
	l.syscall(trace.SysRead, uint64(c), uint64(max(n, 0)), 0)
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
	case err != 0 || n == 0:
		l.Close(c)
		l.d.Closed(c)
	default:
		if n == len(l.rbuf) {
			l.hot++
		}
		l.d.Read(c, l.rbuf[:n])
	}
}

// Close closes c, freeing what it still had queued.
func (l *Loop) Close(c ConnID) {
	cn := l.conn(c)
	if cn == nil {
		return
	}
	for ; cn.n > 0; cn.n-- {
		f := &cn.frames[cn.head]
		l.queued -= int(f.len - f.off)
		cn.queued -= int(f.len - f.off)
		l.done(cn, f)
		cn.head = (cn.head + 1) % maxIOV
	}
	cn.open = false
	l.syscall(trace.SysEpollCtl, uint64(c), 0, 0)
	_ = l.k.Unwatch(cn.fd)
	l.syscall(trace.SysClose, uint64(c), 0, 0)
	_ = unix.Close(cn.fd)
}

// Ended is the errno c's read or write failed with when the loop closed it, 0 for an end of stream,
// a close its driver asked for, or a slot a newer connection took since.
func (l *Loop) Ended(c ConnID) unix.Errno {
	if cn := &l.conns[c.Slot()]; cn.id == c {
		return cn.err
	}
	return 0
}

// conn is c's state, nil once c is closed, whether or not its slot holds a newer connection.
func (l *Loop) conn(c ConnID) *conn {
	cn := &l.conns[c.Slot()]
	if cn.id != c || !cn.open {
		return nil
	}
	return cn
}

// flush writes every dirty connection once. A connection a write closes is reported to the
// driver only after the walk, so what the driver queues then, and the PeerLost events it
// defers, wait for the next pass, which does not block.
func (l *Loop) flush() {
	for _, c := range l.dirty {
		cn := l.conn(c)
		if cn == nil {
			continue
		}
		cn.dirty = false
		if !cn.blocked && cn.ready() > 0 {
			l.write(c)
		}
	}
	l.dirty = l.dirty[:0]
	l.later = l.later || len(l.closing) > 0
	for _, c := range l.closing {
		l.conns[c.Slot()].held = false
		l.d.Closed(c)
	}
	l.closing = l.closing[:0]
}

// applyCap mutes every client once the bytes queued reach the cap, and unmutes them below it:
// epoll is level-triggered, so a client left readable but unread would end every Wait at once.
func (l *Loop) applyCap() {
	over := l.queued >= l.cfg.QueueCap
	if over == l.capped {
		return
	}
	l.capped = over
	for i := range l.conns {
		cn := &l.conns[i]
		if cn.open && !cn.peer {
			cn.muted = over
			l.interest(cn.id)
		}
	}
}

func (l *Loop) interest(c ConnID) {
	cn := &l.conns[c.Slot()]
	l.syscall(trace.SysEpollCtl, uint64(c), b2u(!cn.muted), b2u(cn.out))
	if err := l.k.Modify(cn.fd, uint64(c), !cn.muted, cn.out); err != nil {
		panic(fmt.Sprintf("loop: changing what connection %d is watched for: %v", c, err))
	}
}

func (l *Loop) write(c ConnID) {
	cn := &l.conns[c.Slot()]
	total, ready := 0, cn.ready()
	for i := range ready {
		f := &cn.frames[(cn.head+i)%maxIOV]
		b := cn.first
		if !f.first {
			b = l.ctx.Pool.Bytes(f.buf)
		}
		b = b[f.off:f.len]
		l.iov[i].Base = &b[0]
		l.iov[i].SetLen(len(b))
		total += len(b)
	}
	n, err := rawWritev(cn.fd, l.iov[:ready])
	l.syscall(trace.SysWritev, uint64(c), uint64(ready), uint64(max(n, 0)))
	for i := range ready {
		l.iov[i] = unix.Iovec{}
	}
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
		n = 0
	case err != 0:
		cn.err = err
		l.Close(c)
		cn.held = true
		l.closing = append(l.closing, c)
		return
	}
	l.queued -= n
	cn.queued -= n
	for n > 0 {
		f := &cn.frames[cn.head]
		left := int(f.len - f.off)
		if n < left {
			f.off += uint32(n)
			break
		}
		n -= left
		l.done(cn, f)
		cn.head = (cn.head + 1) % maxIOV
		cn.n--
		cn.before--
	}
	cn.blocked = cn.ready() > 0
	if cn.blocked != cn.out {
		cn.out = cn.blocked
		l.interest(c)
	}
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func (l *Loop) syscall(name trace.Name, a, b, c uint64) {
	l.record(trace.Record{Name: name, Fields: [trace.MaxFields]uint64{a, b, c}})
}

// Note records r, a record of the machine's output, as of the loop's current pass.
func (l *Loop) Note(r trace.Record) { l.record(r) }

func (l *Loop) record(r trace.Record) {
	if l.cfg.Trace == nil {
		return
	}
	r.Tick, r.Pass, r.Node, r.Loop = l.ctx.Now, l.pass, l.cfg.Node, l.cfg.ID
	l.cfg.Trace.Add(&r)
	if l.cfg.Kept != nil && r.Name.Persisted() && l.keepLost(&r) {
		l.cfg.Kept.Add(&r)
	}
}

// lostBudget is the most nodes a loop's kept ring takes a PeerLost of in a second.
const lostBudget = 64

// keepLost reports whether the kept ring takes r: any record but a PeerLost, and a PeerLost of a
// node it took none of in this second while it has taken fewer than lostBudget nodes'. The driver
// reports one at every pass that sends to a down peer, which under load would overrun the ring
// between a recorder's drains. The first record of a second follows a Gap line counting the
// PeerLosts turned away in the one before.
// ponytail: a stable send order turns away the same nodes past the first 64 every second.
func (l *Loop) keepLost(r *trace.Record) bool {
	if r.Tick-l.lostAt >= 1_000_000 {
		if l.lostDropped > 0 {
			gap := *r
			gap.Name, gap.Fields = trace.OutGap, [trace.MaxFields]uint64{l.lostDropped}
			l.cfg.Kept.Add(&gap)
		}
		l.lostAt, l.lostN, l.lostDropped = r.Tick, 0, 0
	}
	if r.Name != trace.EvPeerLost {
		return true
	}
	node := trace.PeerID(r.Fields[0]).Node
	switch {
	case slices.Contains(l.lostNodes[:l.lostN], node):
		return false
	case l.lostN == len(l.lostNodes):
		l.lostDropped++
		return false
	}
	l.lostNodes[l.lostN] = node
	l.lostN++
	return true
}
