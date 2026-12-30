package tcp

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Clients that each always have a write to send to a disk that frees one buffer every 200 ms: however long the line, each
// gets its turn, and none waits longer than a round of the line,
// and a connection that waits closes once a holdLimit at most.
func TestEachClientGetsATurnWhenBuffersFreeSlowly(t *testing.T) {
	for _, links := range []int{16, 48, 80} {
		t.Run(fmt.Sprint(links), func(t *testing.T) {
			t.Parallel()
			const size, data, tick, every = 1 << 20, 64 << 10, 2 * holdRetry, 10
			r := newRig(t, links+1, size)
			b := r.nodes[0]
			keepRoom(b, size)
			b.m.keep = true
			for _, a := range r.nodes[1:] {
				r.reach(a, b)
			}
			got, last, worst := map[core.NodeID]int{}, map[core.NodeID]core.Tick{}, core.Tick(0)
			for _, a := range r.nodes[1:] {
				last[a.id] = r.s.Time()
				for range 2 {
					a.send(b.id, "W", make([]byte, data), true)
				}
				a.fire()
			}
			idle := 0
			for i := range int(60_000_000 / tick) {
				r.s.Advance(r.s.Time() + tick)
				r.step(3)
				if buf, err := b.pool.AllocFor(data, core.UseWrite); err == nil {
					b.pool.Free(buf)
					idle++
				}
				if i%every == 0 {
					for k, ev := range b.m.recvs {
						if ev.Msg.Buf == core.NoBuf {
							continue
						}
						b.pool.Free(ev.Msg.Buf)
						b.m.recvs[k].Msg.Buf = core.NoBuf
						got[ev.Peer]++
						worst = max(worst, r.s.Time()-last[ev.Peer])
						last[ev.Peer] = r.s.Time()
						a := r.byID(ev.Peer)
						a.send(b.id, "W", make([]byte, data), true)
						a.fire()
						break
					}
				}
				for _, a := range r.nodes[1:] {
					if len(a.m.lost) > 0 {
						a.m.lost = nil
						for range 2 {
							a.send(b.id, "W", make([]byte, data), true)
						}
						a.fire()
					}
				}
			}
			none, total, lo, hi := 0, 0, 1<<30, 0
			for _, a := range r.nodes[1:] {
				n := got[a.id]
				lo, hi, total = min(lo, n), max(hi, n), total+n
				worst = max(worst, r.s.Time()-last[a.id])
				if n == 0 {
					none++
				}
			}
			n, _, _ := b.d.Starved()
			t.Logf("%d taken, %d to %d a client, longest wait %d ms, %d closes for no_buffer", total, lo, hi, worst/1000, n)
			if none > 0 || hi-lo > 3 || int(n) > links*60_000_000/int(holdLimit) {
				t.Errorf("%d of %d clients got nothing in a minute, the others %d to %d; %d closes for no_buffer", none, links, lo, hi, n)
			}
			// The disk never idles for want of a write: a client away between two connections holds no room.
			t.Logf("room for a write was free after %d of %d ticks, %d buffers freed", idle, 60_000_000/tick, total)
			if idle > total/10 {
				t.Errorf("room for a write was left free after %d ticks while clients waited, for %d buffers freed", idle, total)
			}
			if round := core.Tick(links+10) * every * tick; worst > round {
				t.Errorf("a client waited %d ms, a round of the line takes %d", worst/1000, round/1000)
			}
		})
	}
}

// crowd is a node whose writes' share of the pool is held, and clients on raw sockets that ask it for a block's room each.
type crowd struct {
	*rig
	b    *node
	held []core.IOBuf
}

func newCrowd(t *testing.T) *crowd {
	const size, reserve = 1 << 20, 1 << 20
	c := &crowd{rig: newRig(t, 2, size+reserve)}
	c.b = c.nodes[0]
	c.b.pool.Reserve(reserve)
	keepRoom(c.b, size)
	c.b.m.keep = true
	c.fill()
	return c
}

// fill holds what is left of the writes' share.
func (c *crowd) fill() {
	for {
		b, err := c.b.pool.AllocFor(core.BlockSize, core.UseWork)
		if err != nil {
			return
		}
		c.held = append(c.held, b)
	}
}

// free lets go of n blocks held.
func (c *crowd) free(n int) {
	for _, b := range c.held[:n] {
		c.b.pool.Free(b)
	}
	c.held = c.held[n:]
}

func clientID(node uint32) core.NodeID { return core.NodeID{Node: 100 + node} }

// dial opens a connection of client n's incarnation inc, which says hello.
func (c *crowd) dial(n uint32, inc uint64) int {
	c.t.Helper()
	fd, err := dialUnix(c.b.path)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = unix.Close(fd) })
	c.write(fd, encode(kindHello, putHello(make([]byte, helloLen), clientID(n), inc), nil))
	c.step(5)
	return fd
}

func (c *crowd) write(fd int, b []byte) {
	c.t.Helper()
	if n, err := unix.Write(fd, b); err != nil || n != len(b) {
		c.t.Fatalf("wrote %d of %d bytes: %v", n, len(b), err)
	}
	c.step(5)
}

// ask sends a write of a block on fd.
func (c *crowd) ask(fd int) {
	c.t.Helper()
	c.write(fd, encode(kindMsg, []byte("W"), make([]byte, core.BlockSize)))
}

// hangUp closes the node's end of client n's connection as one held too long.
func (c *crowd) hangUp(n uint32) {
	c.b.d.fail(c.b.d.peers[c.b.d.index[clientID(n)]].conn, trace.CloseNoBuffer)
}

// after moves the clock by d in steps of holdRetry.
func (c *crowd) after(d core.Tick) {
	for end := c.s.Time() + d; c.s.Time() < end; {
		c.s.Advance(c.s.Time() + holdRetry)
		c.step(3)
	}
}

// writers are the clients whose writes were taken, in order.
func (c *crowd) writers() []uint32 {
	var w []uint32
	for _, ev := range c.b.m.recvs {
		if string(ev.Msg.Inline()) == "W" {
			w = append(w, ev.Peer.Node-100)
		}
	}
	return w
}

// serve makes room for one write at a time, n times, and checks who got it.
func (c *crowd) serve(want ...uint32) {
	c.t.Helper()
	at := len(c.writers())
	for range want {
		c.free(2)
		c.after(2 * holdRetry)
		c.fill()
	}
	if got := c.writers()[at:]; !slices.Equal(got, want) {
		c.t.Fatalf("room for %d writes went to clients %v, want %v", len(want), got, want)
	}
}

// A client whose connection closed keeps no one waiting, and takes its old place when it dials again, before those who came
// after it. One that says it is that client, but not its incarnation, goes to the end, and so does one that stayed away.
func TestAClientThatDialsAgainTakesItsOldPlace(t *testing.T) {
	c := newCrowd(t)
	for n := range uint32(5) {
		c.ask(c.dial(n, 1))
	}
	c.hangUp(0)
	c.ask(c.dial(0, 99))
	c.serve(1)
	c.ask(c.dial(0, 1))
	c.serve(0, 2)
	c.hangUp(3)
	c.after(goneFor / 2)
	c.ask(c.dial(3, 1))
	c.ask(c.dial(6, 1))
	c.serve(3)
	c.hangUp(4)
	c.after(goneFor / 2)
	c.ask(c.dial(7, 1))
	c.hangUp(6)
	c.ask(c.dial(6, 1))
	c.after(goneFor / 2)
	c.ask(c.dial(4, 1))
	c.serve(6, 7, 4)
}

// A client whose write turns out damaged had its turn: it goes behind the others when it comes back.
func TestADamagedWriteTakesItsClientsTurn(t *testing.T) {
	c := newCrowd(t)
	bad := encode(kindMsg, []byte("W"), make([]byte, 100))
	bad[len(bad)-1] ^= 1
	c.write(c.dial(0, 1), bad)
	c.ask(c.dial(1, 1))
	c.ask(c.dial(2, 1))
	c.serve(1)
	if !slices.Equal(c.b.m.lost, []core.NodeID{clientID(0)}) {
		t.Fatalf("lost %v", c.b.m.lost)
	}
	c.ask(c.dial(0, 1))
	c.serve(2, 0)
}

// A disk that frees nothing for longer than a connection waits, many times over: each client dials again at once, whatever its
// backoff, and stays in line, so the one that came first is served first, and one that came last does not pass it.
func TestALongStallKeepsTheOrder(t *testing.T) {
	if maxBackoff*2 >= goneFor {
		t.Fatalf("a place is kept %d us, and a dial may back off %d", goneFor, maxBackoff)
	}
	const size, clients, waits = 1 << 20, 4, 12
	r := newRig(t, clients+1, size)
	b := r.nodes[0]
	keepRoom(b, size)
	b.m.keep = true
	var held []core.IOBuf
	for {
		buf, err := b.pool.AllocFor(core.BlockSize, core.UseWork)
		if err != nil {
			break
		}
		held = append(held, buf)
	}
	ask := func(a *node) {
		a.send(b.id, "W", make([]byte, core.BlockSize), true)
		a.fire()
		r.step(5)
	}
	run := func(d core.Tick) {
		for end := r.s.Time() + d; r.s.Time() < end; {
			r.s.Advance(r.s.Time() + holdRetry)
			r.step(3)
			// The first client is the slowest to send again.
			for i := len(r.nodes) - 1; i > 0; i-- {
				if a := r.nodes[i]; len(a.m.lost) > 0 {
					a.m.lost = nil
					ask(a)
				}
			}
		}
	}
	for _, a := range r.nodes[1:clients] {
		ask(a)
	}
	run(waits * holdLimit)
	ask(r.nodes[clients])
	for _, buf := range held[:2*clients] {
		b.pool.Free(buf)
		run(holdRetry)
	}
	var got []uint32
	for _, ev := range b.m.recvs {
		got = append(got, ev.Peer.Node)
	}
	if !slices.Equal(got, []uint32{2, 3, 4, 5}) || r.nodes[1].dials < waits-1 {
		t.Fatalf("after %d dials nodes %v were served, want 2 to 5 in order", r.nodes[1].dials, got)
	}
}

// A client that starts again and again leaves a place behind each time: none keeps anyone waiting, and all are gone after goneFor.
func TestAClientThatRestartsManyTimesLeavesNothingBehind(t *testing.T) {
	c := newCrowd(t)
	for inc := range uint64(40) {
		c.ask(c.dial(0, inc))
	}
	c.ask(c.dial(1, 1))
	c.hangUp(0)
	c.serve(1)
	c.after(goneFor)
	c.ask(c.dial(2, 1))
	if n := len(c.b.d.line.places); n != 1 {
		t.Fatalf("%d places are kept for 1 client", n)
	}
	c.serve(2)
}

// Places left behind are gone after goneFor though no other client comes to wait: each read of any connection looks through them.
func TestPlacesLeftBehindGoWithNobodyWaiting(t *testing.T) {
	c := newCrowd(t)
	for n := range uint32(4) {
		c.ask(c.dial(n, 1))
	}
	// They leave in an order other than their places'.
	for _, n := range []uint32{3, 1, 0, 2} {
		c.hangUp(n)
		c.after(goneFor / 5)
	}
	for want := 4; want >= 0; want-- {
		if n := len(c.b.d.line.places); n != want {
			t.Fatalf("%d places are kept, want %d", n, want)
		}
		c.after(goneFor / 5)
	}
}

// A recovery's image that finds the reserve full waits for the reserve, in no line of writes.
func TestAnImageThatWaitsIsInNoLineOfWrites(t *testing.T) {
	c := newCrowd(t)
	fd := c.dial(0, 1)
	c.ask(fd)
	c.serve(0)
	held := fill(c.b.pool)
	for {
		b, err := c.b.pool.AllocReserved(core.BlockSize)
		if err != nil {
			break
		}
		held = append(held, b)
	}
	c.write(fd, encode(kindReserve, []byte("I"), make([]byte, core.BlockSize)))
	if !c.b.d.Unread(clientID(0)) || len(c.b.d.line.places) != 0 {
		t.Fatalf("the image waits: %v; places %+v", c.b.d.Unread(clientID(0)), c.b.d.line.places)
	}
	release(c.b.pool, held)
}

// While clients' writes wait, a member's copy and a message of another kind find the room kept for them at once.
func TestCopiesAndReadsPassTheLineOfWrites(t *testing.T) {
	c := newCrowd(t)
	for n := range uint32(3) {
		c.ask(c.dial(n, 1))
	}
	other := c.dial(9, 1)
	for _, kind := range []string{"R", "T"} {
		c.write(other, encode(kindMsg, []byte(kind), make([]byte, core.BlockSize)))
	}
	if got := c.b.names(); !slices.Equal(got, []string{"R", "T"}) {
		t.Fatalf("beside a line of writes the node got %q", got)
	}
}

// A write first in the line that finds no run long enough gives way after holdLimit, its link closed for no_buffer, and
// those behind it, which fit, are served with their links up.
func TestAWriteThatNeverFitsGivesWay(t *testing.T) {
	c := newCrowd(t)
	big := c.dial(0, 1)
	c.write(big, encode(kindMsg, []byte("W"), make([]byte, 64<<10))[:4<<10])
	c.after(holdLimit / 4)
	for n := uint32(1); n < 4; n++ {
		c.ask(c.dial(n, 1))
	}
	c.free(8)
	c.after(holdLimit / 2)
	if w := c.writers(); len(w) != 0 {
		t.Fatalf("clients %v were served before the first in line had its time", w)
	}
	c.after(holdLimit / 2)
	if w := c.writers(); !slices.Equal(w, []uint32{1, 2, 3}) {
		t.Fatalf("clients %v were served behind a write that never fits, want 1, 2 and 3", w)
	}
	if n, _, _ := c.b.d.Starved(); n != 1 || !slices.Equal(c.b.m.lost, []core.NodeID{clientID(0)}) {
		t.Fatalf("%d closes for no_buffer, lost %v", n, c.b.m.lost)
	}
	again := c.dial(0, 1)
	c.fill()
	c.ask(c.dial(5, 1))
	c.ask(again)
	c.serve(5, 0)
}

// Room for many is used at once: each write taken has the next in line ask in the next pass, not at its next retry.
func TestRoomForManyServesTheLineAtOnce(t *testing.T) {
	const clients = 30
	c := newCrowd(t)
	want := []uint32{}
	for n := range uint32(clients) {
		c.ask(c.dial(n, 1))
		want = append(want, n)
	}
	// The first ones ask last from now on.
	for n := range uint32(clients / 2) {
		c.hangUp(n)
		c.ask(c.dial(n, 1))
	}
	c.free(2 * clients)
	c.s.Advance(c.s.Time() + holdRetry)
	c.step(2 * clients)
	if w := c.writers(); !slices.Equal(w, want) {
		t.Fatalf("one retry served clients %v of %d", w, clients)
	}
}

// clog has the node owe client n, which reads nothing, more answers than its connection queues, and unclog reads them on fd.
func (c *crowd) clog(n uint32) {
	for range 60 {
		c.b.sendReserved(clientID(n), "answer", make([]byte, 4*core.BlockSize))
		c.b.m.sends[len(c.b.m.sends)-1].Reply = true
	}
	c.b.fire()
	c.after(2 * holdRetry)
	if c.toClient(n).waiting() == 0 {
		c.t.Fatal("every answer found room")
	}
}

func (c *crowd) unclog(n uint32, fd int) {
	for buf := make([]byte, 64<<10); c.toClient(n).waiting() > 0 || c.b.l.Queued() > 0; c.after(holdRetry) {
		for {
			if k, _ := unix.Read(fd, buf); k <= 0 {
				break
			}
		}
	}
	c.after(2 * holdRetry)
}

func (c *crowd) toClient(n uint32) *conn {
	return c.b.d.conn(c.b.d.peers[c.b.d.index[clientID(n)]].conn)
}

// A client whose connection has answers it cannot queue, as it reads none, takes no write: the line goes on without it, and its
// place is kept.
func TestAClientThatReadsNoAnswerHoldsUpNoLine(t *testing.T) {
	c := newCrowd(t)
	c.ask(c.dial(1, 1))
	fd := c.dial(0, 1)
	c.ask(fd)
	c.ask(c.dial(2, 1))
	c.after(holdLimit / 8)
	c.clog(0)
	c.serve(1, 2)
	c.ask(c.dial(3, 1))
	c.unclog(0, fd)
	c.serve(0, 3)
}

// A client's wait for its next write begins when it gets one: it is not closed for a hold that began with an earlier.
func TestAWriteTakenBeginsANewWait(t *testing.T) {
	c := newCrowd(t)
	fd := c.dial(0, 1)
	c.ask(fd)
	c.write(fd, encode(kindMsg, []byte("W"), make([]byte, core.BlockSize))[:1<<10])
	c.s.Advance(c.s.Time() + holdLimit - 10*holdRetry)
	c.serve(0)
	c.s.Advance(c.s.Time() + holdLimit - 10*holdRetry)
	c.step(5)
	if l := link(c.b.d, clientID(0).Node); len(c.b.m.lost) != 0 || l.Held == 0 || l.Held >= holdLimit {
		t.Fatalf("lost %v; held %d us for a write that waits %d", c.b.m.lost, l.Held, holdLimit-10*holdRetry)
	}
}

// A dial whose peer sends data before its hello closes, though the data finds no buffer.
func TestADialAnsweredByAWriteBeforeAHelloCloses(t *testing.T) {
	c := newCrowd(t)
	x := c.nodes[1]
	x.path += "x"
	lfd, err := listenUnix(x.path)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(lfd)
	c.b.send(x.id, "T", nil, true)
	c.b.fire()
	c.step(5)
	fd, _, err := unix.Accept(lfd)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	c.ask(fd)
	if c.b.links() != 0 || len(c.b.d.line.places) != 0 {
		t.Fatalf("the node holds %d links and %d places", c.b.links(), len(c.b.d.line.places))
	}
}

// Data before a hello gets no place and no wait: the connection closes.
func TestAWriteBeforeAHelloIsRefusedWithThePoolFull(t *testing.T) {
	c := newCrowd(t)
	fd, err := dialUnix(c.b.path)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	c.ask(fd)
	if c.b.links() != 0 || len(c.b.d.line.places) != 0 {
		t.Fatalf("the node holds %d links and %d places", c.b.links(), len(c.b.d.line.places))
	}
}

// While writes wait, a connection that comes to wait keeps no more of what it read ahead than copyMax: 80 clients with
// aheadBytes each passed maxHeld, and closed and dialed again without end.
func TestAClientThatJoinsTheLineKeepsLittleOnTheHeap(t *testing.T) {
	c := newCrowd(t)
	c.ask(c.dial(0, 1))
	was := c.b.d.heldBytes()
	c.write(c.dial(1, 1), encode(kindMsg, []byte("W"), make([]byte, 64<<10))[:7<<10])
	if n := c.b.d.heldBytes() - was; n == 0 || n > copyMax {
		t.Fatalf("it keeps %d bytes", n)
	}
}

// A host has one turn a round however many clients it says it is; a client's place is its own address's alone; and places left
// behind are bounded, each address giving up its own.
func TestALineIsSharedByAddress(t *testing.T) {
	addr := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}) }
	who := func(id uint32, a int) client { return client{core.NodeID{Node: id}, 1, addr(a)} }
	var l line
	for i := range 6 {
		l.join(who(uint32(i), 1), loop.ConnID(i), 1)
	}
	l.join(who(20, 2), 20, 1)
	l.join(who(30, 3), 30, 1)
	var order []loop.ConnID
	for range 8 {
		c := l.places[l.next()].conn
		if !l.turn(c) || l.turn(99) {
			t.Fatalf("connection %d is first and has no turn, or 99 has", c)
		}
		l.served(c)
		order = append(order, c)
	}
	if want := []loop.ConnID{0, 20, 30, 1, 2, 3, 4, 5}; !slices.Equal(order, want) {
		t.Fatalf("served %v, want %v", order, want)
	}
	l.join(who(1, 1), 1, 1)
	l.join(who(1, 2), 2, 1)
	if len(l.places) != 2 || l.next() != 0 || l.places[0].conn != 1 {
		t.Fatalf("a client of another address took a place: %+v", l.places)
	}
	l = line{}
	l.join(who(7, 7), 7, 1)
	l.leave(7, 1)
	for i := range maxGone + 100 {
		l.join(who(uint32(i), 1), loop.ConnID(100+i), 1)
		l.leave(loop.ConnID(100+i), 1)
	}
	if l.join(who(7, 7), 7, 1); len(l.places) != maxGone || l.places[0].conn != 7 {
		t.Fatalf("%d places are kept, the first for %v", len(l.places), l.places[0].client)
	}
	// The flood's host also has a client that asks, and a busier host more of them than all places left behind.
	l.join(who(5000, 1), 5000, 1)
	for i := range maxGone + 200 {
		l.join(who(uint32(6000+i), 3), loop.ConnID(6000+i), 1)
	}
	for _, c := range []loop.ConnID{7, 6000} {
		l.leave(c, 1)
	}
	kept := func(c client) bool { return slices.ContainsFunc(l.places, func(p place) bool { return p.client == c }) }
	if !kept(who(7, 7)) || !kept(who(5000, 1)) || !kept(who(6000, 3)) || kept(who(maxGone+98, 1)) {
		t.Fatal("a host that left many places behind had another client's place dropped, or one that asks")
	}
}

// The first in line gives way after holdLimit there, only while a smaller write waits behind it, and its time begins anew with its next turn.
func TestTheFrontGivesWayOnlyToASmallerWrite(t *testing.T) {
	var l line
	a, b, small := client{id: clientID(1)}, client{id: clientID(2)}, client{id: clientID(3)}
	l.join(a, 1, 8)
	l.join(b, 2, 8)
	if l.stuck(1, 1) || l.stuck(1, 1+2*holdLimit) || l.stuck(2, 1+2*holdLimit) {
		t.Fatal("a write gives way to one as large")
	}
	l.join(small, 3, 4)
	if !l.stuck(1, 1+2*holdLimit) {
		t.Fatal("a write no run fits keeps a smaller one waiting")
	}
	l.served(1)
	l.served(2)
	l.served(3)
	l.join(a, 1, 8)
	l.join(small, 3, 4)
	if l.stuck(1, 3*holdLimit) || l.stuck(1, 4*holdLimit-1) || !l.stuck(1, 4*holdLimit) {
		t.Fatal("a turn is not holdLimit long from its own start")
	}
}

// A client's place is named by the address its connection came from.
func TestAPlaceNamesItsConnectionsAddress(t *testing.T) {
	r := newRigOn(t, 1, 1<<20, true)
	b := r.nodes[0]
	keepRoom(b, 1<<20)
	held := fill(b.pool)
	fd := rawPeer(t, b.port, core.NodeID{Node: 9}, 0)
	defer unix.Close(fd)
	if _, err := unix.Write(fd, encode(kindMsg, []byte("W"), make([]byte, core.BlockSize))); err != nil {
		t.Fatal(err)
	}
	r.step(10)
	if p := b.d.line.places; len(p) != 1 || p[0].client != (client{core.NodeID{Node: 9}, 1, netip.MustParseAddr("127.0.0.1")}) {
		t.Fatalf("places %+v", p)
	}
	release(b.pool, held)
}
