package tcp

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/testenv"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// goTimer is the timer whose event makes a recorder emit the sends the test queued.
const goTimer core.TimerID = 1

// recorder is a test machine: it keeps every network event and, on goTimer, emits sends.
type recorder struct {
	sends []core.Action
	recvs []core.Event
	lost  []core.NodeID
	// keep, when set, keeps received data buffers instead of freeing them.
	keep bool
	// discard, when set, frees every message's data and only counts it.
	discard bool
	got     int
	data    [][]byte
	// hook, when set, sees every event first: when it returns true its actions stand in for the recorder's.
	hook func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool)
}

func (r *recorder) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	if r.hook != nil {
		if o, ok := r.hook(ctx, ev, out); ok {
			return o
		}
	}
	switch ev.Kind {
	case core.EvTimer:
		if ev.Timer == goTimer {
			out = append(out, r.sends...)
			r.sends = r.sends[:0]
		}
	case core.EvNetRecv:
		if r.discard {
			r.got++
			if ev.Msg.Buf != core.NoBuf {
				ctx.Pool.Free(ev.Msg.Buf)
			}
			break
		}
		r.recvs = append(r.recvs, *ev)
		if ev.Msg.Buf != core.NoBuf {
			r.data = append(r.data, bytes.Clone(ctx.Pool.Bytes(ev.Msg.Buf)))
			if !r.keep {
				ctx.Pool.Free(ev.Msg.Buf)
			}
		}
	case core.EvPeerLost:
		r.lost = append(r.lost, ev.Peer)
	}
	return out
}

// node is one stepped loop with its driver, machine and listener path.
type node struct {
	id    core.NodeID
	l     *loop.Loop
	d     *Driver
	m     *recorder
	pool  *loop.Pool
	path  string
	port  int
	dials int
}

// rig is a set of stepped loops on one simulated node clock, each listening on a unix socket or,
// for tcp, on loopback TCP.
type rig struct {
	t     testing.TB
	s     *sim.Scheduler
	nodes []*node
	tcp   bool
	// refuse makes every dial fail.
	refuse bool
}

func newRig(t *testing.T, n int, poolBytes int) *rig { return newRigOn(t, n, poolBytes, false) }

func newRigOn(t testing.TB, n int, poolBytes int, tcp bool) *rig {
	t.Helper()
	if _, err := net.InterfaceByName("loopback0"); tcp && err == nil {
		testenv.Skip(t, "WSL2's mirrored network sends 127.0.0.1 through Windows, so what a loop sends is not there at the next pass")
	}
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	r := &rig{t: t, s: s, tcp: tcp}
	// t.TempDir's path can pass the 104 bytes a unix socket's path holds on macOS.
	dir, err := os.MkdirTemp("", "tcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for i := range n {
		k := looptest.NewKernel(s, s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {}).ID())
		pool, err := loop.NewPool(poolBytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		nd := &node{id: core.NodeID{Node: uint32(i + 1), Loop: uint32(i % 2)}, m: &recorder{}, pool: pool}
		nd.path = filepath.Join(dir, fmt.Sprintf("l%d", i))
		nd.d = New(Config{Self: nd.id, Seed: uint64(i + 1), Dial: func(p core.NodeID) (int, error) {
			nd.dials++
			if r.refuse {
				return -1, unix.ECONNREFUSED
			}
			if r.tcp {
				port := r.byID(p).port
				if port == 0 {
					return -1, unix.ECONNREFUSED
				}
				return DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)))
			}
			return dialUnix(r.byID(p).path)
		}})
		nd.l = loop.New(loop.Config{Node: nd.id.Node, ID: uint16(nd.id.Loop), Pool: nd.pool}, k, nd.m, nd.d)
		nd.d.L = nd.l
		k.Attach(nd.l)
		var lfd int
		if tcp {
			lfd, nd.port, err = ListenTCP(netip.MustParseAddrPort("127.0.0.1:0"))
		} else {
			lfd, err = listenUnix(nd.path)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := nd.d.Listen(lfd); err != nil {
			t.Fatal(err)
		}
		r.nodes = append(r.nodes, nd)
	}
	t.Cleanup(func() {
		for _, nd := range r.nodes {
			for _, cs := range nd.d.conns {
				nd.l.Close(cs.id)
			}
		}
	})
	return r
}

func (r *rig) byID(id core.NodeID) *node {
	for _, nd := range r.nodes {
		if nd.id == id {
			return nd
		}
	}
	return &node{path: "/nonexistent/tcp-test"}
}

func dialUnix(path string) (int, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: path}); err != nil && err != unix.EINPROGRESS {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func listenUnix(path string) (int, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		return -1, err
	}
	if err := unix.Listen(fd, 64); err != nil {
		return -1, err
	}
	return fd, unix.SetNonblock(fd, true)
}

// send queues a NetSend from nd to peer carrying inline and, when data is set, a pool buffer of it.
func (nd *node) send(peer core.NodeID, inline string, data []byte, reply bool) {
	a := core.Action{Kind: core.ActNetSend, Peer: peer, Reply: reply}
	if err := a.Msg.SetInline([]byte(inline)); err != nil {
		panic(err)
	}
	if data != nil {
		b, err := nd.pool.Alloc(len(data))
		if err != nil {
			panic(err)
		}
		copy(nd.pool.Bytes(b), data)
		a.Msg.Buf = b
	}
	nd.m.sends = append(nd.m.sends, a)
}

// fire makes nd's machine emit its queued sends in its next pass.
func (nd *node) fire() {
	if !nd.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: goTimer}) {
		panic("inbox full")
	}
}

// step passes every loop n times, round robin.
func (r *rig) step(n int) {
	for range n {
		for _, nd := range r.nodes {
			nd.l.Pass()
		}
	}
}

// links is the number of open connections nd's driver holds, listeners aside.
func (nd *node) links() int {
	n := 0
	for _, c := range nd.d.conns {
		if c.open && !c.listen {
			n++
		}
	}
	return n
}

func TestMessagesCrossOneConnectionBothWays(t *testing.T) {
	r := newRig(t, 2, 4<<20)
	a, b := r.nodes[0], r.nodes[1]
	block := bytes.Repeat([]byte{7}, core.BlockSize)
	for i := range 100 {
		var data []byte
		if i%3 == 0 {
			data = block
		}
		a.send(b.id, fmt.Sprintf("req %d", i), data, true)
	}
	a.fire()
	r.step(100)
	if len(b.m.recvs) != 100 {
		t.Fatalf("b got %d messages, want 100", len(b.m.recvs))
	}
	for i, ev := range b.m.recvs {
		if ev.Peer != a.id || string(ev.Msg.Inline()) != fmt.Sprintf("req %d", i) || (i%3 == 0) != (ev.Msg.Buf != core.NoBuf) {
			t.Fatalf("message %d: %+v %q", i, ev.Peer, ev.Msg.Inline())
		}
	}
	for _, d := range b.m.data {
		if !bytes.Equal(d, block) {
			t.Fatal("data differs")
		}
	}
	b.send(a.id, "reply", nil, true)
	b.fire()
	r.step(20)
	if len(a.m.recvs) != 1 || a.m.recvs[0].Peer != b.id {
		t.Fatalf("a got %+v", a.m.recvs)
	}
	if a.links() != 1 || b.links() != 1 || a.dials != 1 || b.dials != 0 {
		t.Fatalf("links %d and %d, dials %d and %d; want one connection, dialed by a", a.links(), b.links(), a.dials, b.dials)
	}
	if a.pool.Live() != 0 || b.pool.Live() != 0 || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("live buffers %d and %d, lost %v %v", a.pool.Live(), b.pool.Live(), a.m.lost, b.m.lost)
	}
}

func TestLoopsDialingEachOtherAtOnceKeepOneConnection(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	a.send(b.id, "a1", nil, true)
	b.send(a.id, "b1", nil, true)
	a.fire()
	b.fire()
	r.step(20)
	if a.links() != 1 || b.links() != 1 {
		t.Fatalf("links %d and %d, want 1 each", a.links(), b.links())
	}
	// b, the higher address, gave up its own dial: one PeerLost there for what it sent on it.
	if len(a.m.lost) != 0 || len(b.m.lost) != 1 {
		t.Fatalf("lost at a %v, at b %v", a.m.lost, b.m.lost)
	}
	a.send(b.id, "a2", nil, true)
	b.send(a.id, "b2", nil, true)
	a.fire()
	b.fire()
	r.step(20)
	if got := string(b.m.recvs[len(b.m.recvs)-1].Msg.Inline()); got != "a2" {
		t.Fatalf("b's last message %q", got)
	}
	if got := string(a.m.recvs[len(a.m.recvs)-1].Msg.Inline()); got != "b2" {
		t.Fatalf("a's last message %q", got)
	}
	if a.links() != 1 || b.links() != 1 || len(b.m.lost) != 1 {
		t.Fatalf("links %d and %d, lost at b %v", a.links(), b.links(), b.m.lost)
	}
}

func TestEverySendToAnUnreachableLoopEndsInPeerLost(t *testing.T) {
	r := newRig(t, 1, 1<<20)
	a := r.nodes[0]
	gone := core.NodeID{Node: 9, Loop: 3}
	for round := range 3 {
		a.send(gone, "x", []byte{1}, true)
		a.fire()
		r.step(2)
		if len(a.m.lost) != round+1 || a.m.lost[round] != gone {
			t.Fatalf("round %d: lost %v", round, a.m.lost)
		}
	}
	// The first dial failed at once and the next two sends came within its backoff.
	if a.dials != 1 || a.pool.Live() != 0 {
		t.Fatalf("dials %d, live buffers %d", a.dials, a.pool.Live())
	}
	r.s.Advance(r.s.Time() + maxBackoff)
	a.send(gone, "x", nil, true)
	a.fire()
	r.step(2)
	if a.dials != 2 || len(a.m.lost) != 4 {
		t.Fatalf("after the backoff: dials %d, lost %v", a.dials, a.m.lost)
	}
	if got := breaks(a.d); len(got) != 0 {
		t.Fatalf("dials that reached no peer count breaks %v", got)
	}
	if l := link(a.d, gone.Node); l.SendsLost != 4 || l.SendLostAge != 0 || l.DialErr == nil {
		t.Fatalf("link to the unreachable node %+v, want 4 sends lost just now and the dial's error", l)
	}
}

// breaks is the breaks d.Links reports, by node.
func breaks(d *Driver) map[uint32]uint32 {
	m := map[uint32]uint32{}
	d.Links(func(l Link) {
		if l.Lost > 0 {
			m[l.Node] = l.Lost
		}
	})
	return m
}

// link is d's link to node as Links reports it, zero for none.
func link(d *Driver, node uint32) (got Link) {
	d.Links(func(l Link) {
		if l.Node == node {
			got = l
		}
	})
	return got
}

func TestADroppedConnectionIsOnePeerLostThenReconnects(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	a.send(b.id, "one", nil, true)
	a.fire()
	r.step(20)
	// b's end goes away under it, as a peer that closes does.
	b.dropAll()
	r.step(20)
	if len(a.m.lost) != 1 || a.m.lost[0] != b.id || len(b.m.lost) != 1 {
		t.Fatalf("lost at a %v, at b %v; want one each", a.m.lost, b.m.lost)
	}
	a.send(b.id, "two", nil, true)
	a.fire()
	r.step(20)
	if got := b.m.recvs[len(b.m.recvs)-1]; string(got.Msg.Inline()) != "two" || a.dials != 2 || len(a.m.lost) != 1 {
		t.Fatalf("after reconnecting: %q, dials %d, lost %v", got.Msg.Inline(), a.dials, a.m.lost)
	}
	if ab, ba := breaks(a.d), breaks(b.d); len(ab) != 1 || ab[b.id.Node] != 1 || len(ba) != 0 {
		t.Fatalf("breaks at a, which dialed, %v; at b %v", ab, ba)
	}
	if l := link(a.d, b.id.Node); l.Why != trace.ClosePeer || l.Reason() != "peer_closed" {
		t.Fatalf("a's link to b closed for %q", l.Reason())
	}
}

func TestAReplyBufferSentToThreePeersIsFreedOnceWhenOneIsLost(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a := r.nodes[0]
	gone := core.NodeID{Node: 9}
	a.send(r.nodes[1].id, "fan", []byte("data"), true)
	for _, p := range []core.NodeID{r.nodes[2].id, gone} {
		s := a.m.sends[0]
		s.Peer = p
		a.m.sends = append(a.m.sends, s)
	}
	a.fire()
	r.step(20)
	if a.pool.Live() != 0 || len(a.m.lost) != 1 || len(r.nodes[1].m.recvs) != 1 || len(r.nodes[2].m.recvs) != 1 {
		t.Fatalf("live %d, lost %v, received %d and %d", a.pool.Live(), a.m.lost, len(r.nodes[1].m.recvs), len(r.nodes[2].m.recvs))
	}
}

// A break counts once its peer loop names the same incarnation again, so a peer node's stop or
// restart counts none; a peer node's loops broken by one event count once, not once a loop.
func TestABreakCountsOncePerPeerNodeAndNeverForAStopOrRestart(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a, b0, b1 := r.nodes[0], r.nodes[1], r.nodes[2]
	b1.id, b1.d.cfg.Self = core.NodeID{Node: b0.id.Node, Loop: b0.id.Loop + 1}, core.NodeID{Node: b0.id.Node, Loop: b0.id.Loop + 1}
	reach := func() {
		t.Helper()
		for _, b := range []*node{b0, b1} {
			a.send(b.id, "hi", nil, true)
		}
		a.fire()
		r.step(20)
		if a.links() != 2 {
			t.Fatalf("a holds %d links, lost %v", a.links(), a.m.lost)
		}
	}
	drop := func() {
		b0.dropAll()
		b1.dropAll()
		r.step(20)
	}
	want := func(what string, n uint32) {
		t.Helper()
		got := breaks(a.d)
		if n == 0 && len(got) != 0 || n > 0 && (len(got) != 1 || got[b0.id.Node] != n) {
			t.Fatalf("%s: breaks %v, want %d to node %d", what, got, n, b0.id.Node)
		}
	}
	reach()
	drop()
	want("the peer node stopped", 0)
	b0.d.inc++
	b1.d.inc++
	reach()
	want("the peer node restarted", 0)
	drop()
	reach()
	want("one break of both loops' links", 1)
	drop()
	reach()
	want("a second break", 2)
}

// A connection this side closed for want of a buffer is no break of the link, though the peer
// names the same incarnation again.
func TestALocalCloseIsNoBreak(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(a.pool)
	a.send(b.id, "hi", nil, true)
	a.fire()
	for range holdLimit/holdRetry + 2 {
		r.retry()
	}
	if len(a.m.lost) == 0 {
		t.Fatalf("a send with no buffer for %d kept the connection", holdLimit)
	}
	release(a.pool, held)
	r.reach(a, b)
	if got := breaks(a.d); len(got) != 0 {
		t.Fatalf("breaks %v, want none", got)
	}
	// #22's member closed its link this way with no trace of why.
	if l := link(a.d, b.id.Node); l.Why != trace.CloseNoBuffer {
		t.Fatalf("a's link to b closed for %q", l.Reason())
	}
}

// Past maxBreaks the oldest break goes, whatever order the peers answered again in.
func TestBreaksKeepTheNewest(t *testing.T) {
	r := newRig(t, 1, 1<<20)
	r.step(1)
	d := r.nodes[0].d
	now := d.L.Context().Now
	for range maxBreaks {
		d.breaks = append(d.breaks, linkBreak{core.NodeID{Node: 8}, now})
	}
	d.rehello(&peer{id: core.NodeID{Node: 9}, broken: true, brokeAt: now - 1}, 0)
	if got := breaks(d); got[8] != maxBreaks || got[9] != 0 {
		t.Fatalf("breaks %v, want node 8's %d alone", got, maxBreaks)
	}
}

// A link's Broke is its newest break's age, over every loop of the peer node, for lossy_link to
// tell a link that broke lately from one that has held since.
func TestALinkGivesItsNewestBreaksAge(t *testing.T) {
	r := newRig(t, 1, 1<<20)
	r.step(1)
	d := r.nodes[0].d
	now := d.L.Context().Now
	d.breaks = []linkBreak{{core.NodeID{Node: 8, Loop: 1}, now - 5_000_000}, {core.NodeID{Node: 8}, now - 2_000_000}}
	if l := link(d, 8); l.Lost != 1 || l.Broke != 2_000_000 {
		t.Fatalf("link %+v, want 1 break 2 s ago", l)
	}
}

// An Established send to a peer whose connection is still connecting is dropped, not written once
// the connect completes, so it can never reach a start of the peer that began after it was sent;
// once the peer's hello is heard the next one goes. With sendUnestablished planted the first goes
// out with the connect.
func TestAnEstablishedSendIsNotWrittenByAConnectThatCompletesLater(t *testing.T) {
	for _, plant := range []bool{false, true} {
		r := newRig(t, 2, 1<<20)
		a, b := r.nodes[0], r.nodes[1]
		a.d.sendUnestablished = plant
		established := func(inline string) {
			a.send(b.id, inline, nil, true)
			a.m.sends[len(a.m.sends)-1].Established = true
		}
		a.send(b.id, "hello", nil, true)
		established("early")
		a.fire()
		r.step(20)
		established("late")
		a.fire()
		r.step(20)
		var got []string
		for _, ev := range b.m.recvs {
			got = append(got, string(ev.Msg.Inline()))
		}
		want := []string{"hello", "late"}
		if plant {
			want = []string{"hello", "early", "late"}
		}
		if !slices.Equal(got, want) || len(a.m.lost) != 0 {
			t.Fatalf("planted %v: b got %q, a lost %v", plant, got, a.m.lost)
		}
	}
}
