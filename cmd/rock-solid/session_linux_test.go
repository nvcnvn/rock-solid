package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"golang.org/x/sys/unix"
)

const clientTimer core.TimerID = 2

// client is a client's loop as far as the review needs: it starts sessions at the control plane
// through the session-start kind and writes one block to a chunk's primary, keeping the answers.
type client struct {
	t       *testing.T
	l       *loop.Loop
	ctl     core.NodeID
	pending []func(ctx *core.Context) core.Action
	started map[uint64]uint64
	acks    map[core.RequestID]chunkstore.Response
	data    map[core.RequestID]byte
	seq     uint64
}

func (c *client) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	switch ev.Kind {
	case core.EvTimer:
		for _, f := range c.pending {
			out = append(out, f(ctx))
		}
		c.pending = c.pending[:0]
		out = append(out, core.Action{Kind: core.ActSetTimer, Timer: clientTimer, At: ctx.Now + 100_000})
	case core.EvNetRecv:
		defer func() {
			if ev.Msg.Buf != core.NoBuf {
				ctx.Pool.Free(ev.Msg.Buf)
			}
		}()
		if ev.Msg.Group() {
			group, kind, token, ok := meta.Peek(&ev.Msg)
			if ok && group == ctlGroup && kind == meta.KindStarted {
				if id, err := meta.DecodeStarted(ctx.Pool, &ev.Msg); err == nil {
					c.started[token] = id
				}
			}
			return out
		}
		frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
		var rp chunkstore.Response
		if chunkstore.DecodeResponse(frame, data, &rp) == nil {
			c.acks[rp.ID] = rp
			if data != 0 {
				c.data[rp.ID] = ctx.Pool.Bytes(ev.Msg.Buf)[0]
			}
		}
	}
	return out
}

func newClient(t *testing.T, ctlPort, nodeBase int) *client {
	k, err := loop.NewEpoll("/nonexistent/vmclock0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Close)
	pool, err := loop.NewPool(16<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	c := &client{t: t, ctl: ctlNode, started: map[uint64]uint64{}, acks: map[core.RequestID]chunkstore.Response{}, data: map[core.RequestID]byte{}}
	lo := netip.MustParseAddr("127.0.0.1")
	td := tcp.New(tcp.Config{Self: core.NodeID{Node: 3}, Seed: 3, Dial: func(p core.NodeID) (int, error) {
		if p == ctlNode {
			return tcp.DialTCP(netip.AddrPortFrom(lo, uint16(ctlPort)))
		}
		return tcp.DialTCP(netip.AddrPortFrom(lo, uint16(nodeBase+int(p.Loop))))
	}})
	c.l = loop.New(loop.Config{Node: 3, Pool: pool}, k, c, td)
	td.L = c.l
	return c
}

// send queues f's message for the loop's next pass.
func (c *client) send(f func(ctx *core.Context) core.Action) {
	c.pending = append(c.pending, f)
	c.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: clientTimer})
}

// start starts a session through the session-start kind, asking again every second, and returns
// its ID.
func (c *client) start() (uint64, bool) {
	c.seq++
	req := c.seq
	next := time.Now()
	for end := time.Now().Add(quiet); time.Now().Before(end); c.l.Pass() {
		if id, ok := c.started[req]; ok {
			return id, true
		}
		if time.Now().After(next) {
			next = time.Now().Add(time.Second)
			c.send(func(ctx *core.Context) core.Action {
				a := core.Action{Kind: core.ActNetSend, Peer: c.ctl}
				if err := meta.EncodeSessionStart(ctx.Pool, ctlGroup, req, &a.Msg); err != nil {
					c.t.Error(err)
				}
				return a
			})
		}
	}
	return 0, false
}

// write sends one block of chunk ch, in u's PG, as session to the loop at, and waits for its
// answer.
func (c *client) write(u chunkstore.Update, at core.NodeID, within time.Duration) (chunkstore.Response, bool) {
	c.seq++
	u.Kind, u.ID, u.Incarnation, u.Off, u.Len = chunkstore.KindWrite, core.RequestID(c.seq), 1, 0, core.BlockSize
	c.send(func(ctx *core.Context) core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: at}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendUpdate(nil, &u)))
		buf, err := ctx.Pool.AllocZeroed(core.BlockSize)
		if err != nil {
			c.t.Error(err)
		}
		ctx.Pool.Bytes(buf)[0] = byte(u.ID)
		a.Msg.Buf = buf
		return a
	})
	for end := time.Now().Add(within); time.Now().Before(end); c.l.Pass() {
		if rp, ok := c.acks[u.ID]; ok {
			return rp, true
		}
	}
	return chunkstore.Response{}, false
}

// read reads the first block of u's chunk from the loop at, and waits for its answer and the
// block's first byte.
func (c *client) read(u chunkstore.Update, at core.NodeID, within time.Duration) (chunkstore.Response, byte, bool) {
	c.seq++
	rd := chunkstore.Read{ID: core.RequestID(c.seq), PG: u.PG, Chunk: u.Chunk, Len: core.BlockSize}
	c.send(func(ctx *core.Context) core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: at}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendRead(nil, &rd)))
		return a
	})
	for end := time.Now().Add(within); time.Now().Before(end); c.l.Pass() {
		if rp, ok := c.acks[rd.ID]; ok {
			return rp, c.data[rd.ID], true
		}
	}
	return chunkstore.Response{}, 0, false
}

// pgPrimary is PG 0 of pool 1 as the committed table has it, once its interval is activated with
// a member up: the write's PG fields and the loop of the member's disk, devices[i] at loop i+1.
func pgPrimary(c *meta.Control, devices []string) (chunkstore.Update, core.NodeID, bool) {
	t := c.Table()
	if len(t.Pools) == 0 || len(t.Pools[0].PGs) == 0 {
		return chunkstore.Update{}, core.NodeID{}, false
	}
	e := t.Pools[0].PGs[0]
	if e.Activated != e.Interval || len(e.Members) == 0 || e.Members[0].Mark != chunkstore.MarkUp {
		return chunkstore.Update{}, core.NodeID{}, false
	}
	pg := core.PGID{Pool: 1}
	u := chunkstore.Update{PG: chunkstore.PGFields{Epoch: t.Epoch, PG: pg, Interval: e.Interval}}
	for i := uint32(0); ; i++ {
		ch := core.ChunkID{Volume: 1, Inode: 7, Index: i}
		if core.PGIndexOf(ch.Hash(), uint32(len(t.Pools[0].PGs))) == 0 {
			u.Chunk = ch
			break
		}
	}
	for _, d := range c.Disks() {
		for k, path := range devices {
			if d.ID == e.Members[0].Disk && d.Device == deviceID(path) {
				return u, core.NodeID{Node: 2, Loop: uint32(k + 1)}, true
			}
		}
	}
	return chunkstore.Update{}, core.NodeID{}, false
}

// fenced reports whether the committed session table fences session id.
func fenced(c *meta.Control, id uint64) bool {
	st := c.SessionTable().Storage()
	return st.Fenced(id)
}

// writeOK writes as session to PG 0 of pool 1 until a write is acknowledged.
func writeOK(t *testing.T, p *ctl, cl *client, devices []string, session uint64) (chunkstore.Response, bool) {
	return untilOK(t, p, devices, func(u chunkstore.Update, to core.NodeID) (chunkstore.Response, bool) {
		u.Session = session
		return cl.write(u, to, 5*time.Second)
	})
}

// untilOK runs op on PG 0 of pool 1 until it is answered OK, each time at the primary the
// committed table names.
func untilOK(t *testing.T, p *ctl, devices []string, op func(u chunkstore.Update, to core.NodeID) (chunkstore.Response, bool)) (chunkstore.Response, bool) {
	var rp chunkstore.Response
	type at struct {
		u  chunkstore.Update
		to core.NodeID
		ok bool
	}
	_, done := moving(func() (string, bool) {
		w := onCtl(t, p, func(_ *core.Context, c *meta.Control) at {
			if c == nil {
				return at{}
			}
			u, to, ok := pgPrimary(c, devices)
			return at{u, to, ok}
		})
		ok := false
		if w.ok {
			rp, ok = op(w.u, w.to)
		}
		return fmt.Sprint(voterState(p), w.ok, rp.Status, rp.Epoch, rp.Interval), ok && rp.Status == chunkstore.StatusOK
	})
	return rp, done
}

// Over TCP, with the control plane in the test process and the storage node a child: a client
// starts a session through the session-start kind, and its write, from a session newer than the
// node's table, waits for the node's fetch and succeeds. The node is killed and started again at
// once over its opened stores, within node_down_after, so the control plane never marks its PG's
// member down: the block written before the kill reads back, and a new session's write to the same
// PG succeeds, once the PG moves to the one new interval the restarted replica asks for and the
// replica activates it. Once the first session's
// lease runs out unrenewed and the leader fences it, its write is refused. It stays sequential: beside
// parallel tests the restart can take past node_down_after.
func TestASessionWritesOverTCPAndARestartedNodeWritesToTheSamePGAgain(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	devices := []string{filepath.Join(dir, "sess-dev-a"), filepath.Join(dir, "sess-dev-b")}
	for _, d := range devices {
		device(t, d, false)
	}
	base := freeBase(t, 3)
	flags := fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, base, devices[0], devices[1])
	var out output
	cmd := startNode(t, flags, &out)
	disksUp(t, []*ctl{p}, map[uint32]int{2: 2}, out.String)
	setPool(t, []*ctl{p}, 1, 4)
	if !settles(p, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool {
			if c == nil {
				return false
			}
			_, _, ok := pgPrimary(c, devices)
			return ok
		})
	}) {
		t.Fatal("PG 0 never activated")
	}
	cl := newClient(t, p.Port, base)
	s1, ok := cl.start()
	if !ok {
		t.Fatal("no session started through the session-start kind")
	}
	written, ok := writeOK(t, p, cl, devices, s1)
	if !ok {
		t.Fatalf("session %d's write was never acknowledged, the last answer %+v; the node said:\n%s", s1, written, out.String())
	}
	type pg struct {
		chunkstore.PGEntry
		leader *meta.Control
		marks  uint64
	}
	read := func() pg {
		return onLeader(t, p, func(_ *core.Context, c *meta.Control) pg {
			return pg{c.Table().Pools[0].PGs[0], c, c.Detector().Changes()}
		})
	}
	before := read()

	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	var again output
	startNode(t, flags, &again)
	var got byte
	if rp, ok := untilOK(t, p, devices, func(u chunkstore.Update, to core.NodeID) (chunkstore.Response, bool) {
		rp, b, ok := cl.read(u, to, 5*time.Second)
		got = b
		return rp, ok
	}); !ok || got != byte(written.ID) {
		t.Fatalf("the block written before the kill read back %#x, want %#x, the last answer %+v; the node said:\n%s", got, byte(written.ID), rp, again.String())
	}
	s2, ok := cl.start()
	if !ok {
		t.Fatal("no session started after the restart")
	}
	if rp, ok := writeOK(t, p, cl, devices, s2); !ok {
		t.Fatalf("session %d's write after the restart was never acknowledged, the last answer %+v; the node said:\n%s", s2, rp, again.String())
	}
	// The restart alone makes one interval; a disk marked down or a new leader in between may make more.
	e := read()
	quietly := e.leader == before.leader && e.marks == before.marks
	if e.Interval <= before.Interval || quietly && e.Interval != before.Interval+1 || e.Activated != e.Interval || e.Members[0].Mark != chunkstore.MarkUp {
		t.Fatalf("after interval %d and a restart, PG 0 is at interval %d, activated %d, its member %v, no disk marked in between: %v", before.Interval, e.Interval, e.Activated, e.Members[0].Mark, quietly)
	}
	t.Logf("restarted with no disk marked in between: %v", quietly)

	// A node refuses the session from when it holds the fence, which the leader knows once it is acknowledged.
	if st, ok := moving(func() (string, bool) {
		var held bool
		st := onLeader(t, p, func(_ *core.Context, c *meta.Control) string {
			st := c.SessionTable()
			held = fenced(c, s1) && st.Acked == st.Version
			return fmt.Sprintf("version %d, acknowledged %d", st.Version, st.Acked)
		})
		return st, held
	}); !ok {
		t.Fatalf("session %d, never renewed, was never fenced on the node: session table %s", s1, st)
	}
	type at struct {
		u  chunkstore.Update
		to core.NodeID
	}
	w := onLeader(t, p, func(_ *core.Context, c *meta.Control) at {
		u, to, _ := pgPrimary(c, devices)
		return at{u, to}
	})
	w.u.Session = s1
	if rp, ok := cl.write(w.u, w.to, 5*time.Second); !ok || rp.Status == chunkstore.StatusOK {
		t.Fatalf("the fenced session's write was answered %v: %+v", ok, rp)
	}
}

// A client-only node, `rock-solid node -role client` with no device and no mount, starts no
// session at the control plane: nothing would re-register under it when a new inode owner asks,
// so every grace period would wait a lease for its eviction.
func TestAClientOnlyNodeWithNoMountStartsNoSessionOverTCP(t *testing.T) {
	t.Parallel()
	p := runCtl(t, testDir(t))
	var out output
	cmd := startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -role client", p.Port, ctlGroup, freeBase(t, 1)), &out)
	if !settles(p, func() bool { return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil }) }) {
		t.Fatal("the control plane elected no leader")
	}
	time.Sleep(3 * time.Second)
	if cmd.ProcessState != nil {
		t.Fatalf("the node exited; it said:\n%s", out.String())
	}
	ids := onCtl(t, p, func(_ *core.Context, c *meta.Control) []uint64 {
		if c == nil {
			t.Error("the control plane has no leader")
			return nil
		}
		var ids []uint64
		for _, e := range c.SessionTable().Sessions {
			if e.Node == 2 {
				ids = append(ids, e.ID)
			}
		}
		return ids
	})
	if len(ids) != 0 {
		t.Fatalf("the node started sessions %v; it said:\n%s", ids, out.String())
	}
}

// A node holding a session, here one given a session with no mount, starts it at the control
// plane over TCP and renews it: the one session it started is still live past dead_wait from its
// start, the longest the leader waits for a session that never renews.
func TestAClientNodeRenewsItsSessionOverTCP(t *testing.T) {
	t.Parallel()
	p := runCtl(t, testDir(t))
	runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(p.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 1)), Client: true, Session: true})
	live := func() []uint64 {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) []uint64 {
			if c == nil {
				return nil
			}
			var ids []uint64
			for _, e := range c.SessionTable().Sessions {
				if e.Node == 2 && e.Fenced == 0 {
					ids = append(ids, e.ID)
				}
			}
			return ids
		})
	}
	var first []uint64
	if !settles(p, func() bool { first = live(); return len(first) != 0 }) {
		t.Fatal("the node started no session")
	}
	time.Sleep(time.Duration(meta.DeadWait)*time.Microsecond + 2*time.Second)
	if now := live(); len(first) != 1 || len(now) != 1 || now[0] != first[0] {
		t.Fatalf("live sessions %v at the start, %v past dead_wait", first, now)
	}
}

// startVoters starts a control-plane group of n voters, nodes 1 to n, each a `rock-solid ctl`
// process formatting a disk file of its own, the voter at index i dialing the one at j, listening
// at at, through via(i, j, at) unless via is nil, and returns the processes, their admin addresses
// and their addresses.
func startVoters(t *testing.T, n int, via func(i, j int, at netip.AddrPort) netip.AddrPort) ([]*exec.Cmd, []string, []voter) {
	dir := testDir(t)
	base := freeBase(t, 2*n)
	var vs []voter
	for i := range n {
		vs = append(vs, voter{uint32(i + 1), local(base + i)})
	}
	var cmds []*exec.Cmd
	var admins, disks []string
	for i, v := range vs {
		var list []string
		for j, w := range vs {
			at := w.Addr
			if via != nil && j != i {
				at = via(i, j, at)
			}
			list = append(list, fmt.Sprintf("%d=%s", w.Node, at))
		}
		disk := filepath.Join(dir, fmt.Sprintf("ctl-voter-%d", v.Node))
		t.Cleanup(func() { _ = os.Remove(disk) })
		disks = append(disks, disk)
		admin := local(base + n + i).String()
		rec, _ := keepRecorder(t, dir, v.Node)
		out := &output{}
		t.Cleanup(func() {
			if t.Failed() {
				s := out.String()
				t.Logf("voter %d said:\n%s", v.Node, s[max(0, len(s)-4096):])
			}
		})
		cmds = append(cmds, startCtl(t, fmt.Sprintf("-node %d -voters %s -group %d -disk %s -disk-bytes %d -max-replay-bytes %d -admin %s -format %s",
			v.Node, strings.Join(list, ","), ctlGroup, disk, 512<<20, 64<<20, admin, rec), out))
		admins = append(admins, admin)
	}
	// Formatting writes each voter's whole disk file, side by side on one disk.
	if size, ok := moving(func() (string, bool) {
		var sizes []int64
		for _, d := range disks {
			if fi, err := os.Stat(d); err == nil {
				sizes = append(sizes, fi.Size())
			}
		}
		return fmt.Sprint(sizes), len(sizes) == n && slices.Min(sizes) >= 512<<20
	}); !ok {
		t.Fatalf("the voters' disk files stopped growing at %s bytes", size)
	}
	return cmds, admins, vs
}

// leaderFacts is the facts the voter at admin address addr answers while it leads under its lease.
func leaderFacts(addr string) (ops.Facts, bool) {
	f, err := voterFacts(addr)
	if err != nil || !leads(f) {
		return ops.Facts{}, false
	}
	return f, true
}

// leads reports whether f is the answer of a voter leading under its lease.
func leads(f ops.Facts) bool {
	return len(f.Replicas) == 1 && f.Replicas[0].Leader == f.Replicas[0].ID && f.Replicas[0].Lease && f.Ctl != nil
}

// bootNow is the time on CLOCK_BOOTTIME, the clock a voter's answer is dated on.
func bootNow(t *testing.T) core.Tick {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		t.Fatal(err)
	}
	return core.Tick(ts.Nano() / 1000)
}

// voterFacts is the facts the voter at admin address addr answers; one still starting accepts
// connections before it serves them.
func voterFacts(addr string) (ops.Facts, error) {
	rp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + addr + "/facts")
	if err != nil {
		return ops.Facts{}, err
	}
	defer func() { _ = rp.Body.Close() }()
	b, err := io.ReadAll(rp.Body)
	if err != nil {
		return ops.Facts{}, err
	}
	if rp.StatusCode != http.StatusOK {
		return ops.Facts{}, fmt.Errorf("%s: %s", rp.Status, b)
	}
	return ops.DecodeFacts(b)
}

// leadingAt is the index of the admin address in admins whose voter leads under its lease and whose
// facts satisfy ok, waiting while the voters' terms move, or -1.
func leadingAt(admins []string, ok func(i int, f *ops.Facts) bool) int {
	at := -1
	moving(func() (string, bool) {
		var state strings.Builder
		for i, a := range admins {
			f, err := voterFacts(a)
			if err != nil {
				continue
			}
			if leads(f) && ok(i, &f) {
				at = i
				return "", true
			}
			for _, r := range f.Replicas {
				fmt.Fprintf(&state, "voter %d: term %d, led by %d; ", i+1, r.Term, r.Leader)
			}
		}
		return state.String(), false
	})
	return at
}

func anyFacts(int, *ops.Facts) bool { return true }

// liveSessions is the unfenced sessions of node in the committed session table of the voter at
// admin address addr, none while it does not lead under its lease.
func liveSessions(addr string, node uint32) []uint64 {
	f, ok := leaderFacts(addr)
	if !ok {
		return nil
	}
	var ids []uint64
	for _, e := range f.Ctl.Sessions.Sessions {
		if e.Node == node && e.Fenced == 0 {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

// threeVotersAndASession starts a control plane of three `rock-solid ctl` processes, dialing each
// other through via as startVoters does, and runs a node holding a session, and returns them once
// the leader's committed table holds the session: the processes, their admin addresses, the one
// leading and the session.
func threeVotersAndASession(t *testing.T, via func(i, j int, at netip.AddrPort) netip.AddrPort) ([]*exec.Cmd, []string, int, uint64) {
	cmds, admins, vs := startVoters(t, 3, via)
	if leadingAt(admins, anyFacts) < 0 {
		logVoters(t, admins)
		t.Fatal("three voters elected no leader under its lease")
	}
	runNode(t, nodeConfig{Node: 4, Ctls: vs, Group: ctlGroup, Listen: local(freeBase(t, 1)), Client: true, Session: true})
	var ids []uint64
	lead := leadingAt(admins, func(i int, _ *ops.Facts) bool {
		ids = liveSessions(admins[i], 4)
		return len(ids) != 0 && bothFortify(admins[i])
	})
	if lead < 0 || len(ids) != 1 {
		logVoters(t, admins)
		t.Fatalf("no leader holds one session of the node with both followers fortifying its term: sessions %v", ids)
	}
	return cmds, admins, lead, ids[0]
}

// logVoters logs the replicas each voter at admins reports.
func logVoters(t *testing.T, admins []string) {
	for i, a := range admins {
		f, err := voterFacts(a)
		t.Logf("voter %d: %+v %v", i+1, f.Replicas, err)
	}
}

// bothFortify reports whether the voter at admin address addr leads under its lease with both other
// voters fortifying its term: a failover's budget holds only from there, since a voter still
// starting would leave the group no majority once the leader is lost.
func bothFortify(addr string) bool {
	f, ok := leaderFacts(addr)
	if !ok {
		return false
	}
	fs := f.Replicas[0].Followers
	return len(fs) == 2 && fs[0].Live && fs[1].Live
}

// Three voters elect a leader that holds its lease, so its Control serves the tables and a node's
// session.
func TestThreeVotersServeASession(t *testing.T) {
	t.Parallel()
	threeVotersAndASession(t, nil)
}

// Once the leading voter's process is killed, another leads under its lease within a failover's
// budget, and the node's session, renewed with it, is still live past dead_wait.
func TestThreeVotersSurviveALeaderKill(t *testing.T) {
	t.Parallel()
	cmds, admins, lead, id := threeVotersAndASession(t, nil)
	if err := cmds[lead].Process.Kill(); err != nil {
		t.Fatal(err)
	}
	killed := bootNow(t)
	_ = cmds[lead].Wait()
	outlives(t, admins, lead, id, killed)
}

// A leader's ctl stopped with SIGSTOP keeps the node's connection open, its kernel acknowledging,
// and answers nothing; the node leaves it and its session is renewed by the next leader.
func TestASessionOutlivesAStoppedCtl(t *testing.T) {
	t.Parallel()
	cmds, admins, lead, id := threeVotersAndASession(t, nil)
	if err := cmds[lead].Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	outlives(t, admins, lead, id, bootNow(t))
}

// A leader cut off from the other voters but not from the node keeps leading, as it hears of no
// later term, and answers the node's reports past its lease, though with no membership or
// renewal; the node leaves it and its session is renewed by the next leader.
func TestASessionOutlivesALeaderCutOffFromTheVoters(t *testing.T) {
	t.Parallel()
	var cuts [3][3]cutter
	_, admins, lead, id := threeVotersAndASession(t, func(i, j int, at netip.AddrPort) netip.AddrPort { return cuts[i][j].forward(t, at) })
	for k := range 3 {
		cuts[lead][k].cutOff()
		cuts[k][lead].cutOff()
	}
	outlives(t, admins, lead, id, bootNow(t))
}

// outlives checks that a voter other than lead's leads under its lease within a failover's budget
// of fault, a CLOCK_BOOTTIME reading, and that the node's session id is still live there past
// dead_wait. An answer is dated when the voter built it, so the takeover came after the new
// leader's last answer that it did not lead and by its first that it led, however long the test
// took to read them; only the former past the budget is an overrun. The budget counts no time for
// the rounds a takeover waits for in turn, three a campaign and one campaign collided, so each adds
// the slowest the voters left report, up to node_down_after, past which a disk is hung.
func outlives(t *testing.T, admins []string, lead int, id uint64, fault core.Tick) {
	t.Helper()
	next, led, notYet, slowest := -1, core.Tick(0), make([]core.Tick, len(admins)), core.Tick(0)
	budget := func() time.Duration { return ops.Failover + 2*3*time.Duration(slowest)*time.Microsecond }
	for start := time.Now(); next < 0 && time.Since(start) < ops.Failover+budget(); time.Sleep(100 * time.Millisecond) {
		for i, a := range admins {
			if i == lead {
				continue
			}
			f, err := voterFacts(a)
			if err != nil {
				continue
			}
			for _, r := range f.Replicas {
				slowest = max(slowest, min(r.SlowestRoundUs, chunkstore.NodeDownAfter))
			}
			if leads(f) {
				next, led = i, f.Node.BootUs
				break
			}
			notYet[i] = f.Node.BootUs
		}
	}
	if next < 0 {
		logVoters(t, admins)
		t.Fatalf("no voter led within %v of the leader's fault, the slowest round of a voter left %d µs", ops.Failover+budget(), slowest)
	}
	since := func(at core.Tick) time.Duration { return time.Duration(int64(at)-int64(fault)) * time.Microsecond }
	if since(notYet[next]) > budget() {
		t.Fatalf("voter %d did not lead yet %v after the leader's fault and led by %v, past a failover's %v", next+1, since(notYet[next]), since(led), budget())
	}
	time.Sleep(time.Duration(meta.DeadWait)*time.Microsecond + 2*time.Second)
	if ids := liveSessions(admins[next], 4); len(ids) != 1 || ids[0] != id {
		f, _ := leaderFacts(admins[next])
		t.Fatalf("live sessions %v past dead_wait after the failover, the node's was %d; the leader answers %+v", ids, id, f.Ctl)
	}
}

// cutter forwards connections to one voter until cutOff, and from then refuses them and has
// closed those it forwarded.
type cutter struct {
	mu    sync.Mutex
	cut   bool
	conns []net.Conn
}

// forward is the address of a listener forwarding each connection to at while c is not cut.
func (c *cutter) forward(t *testing.T, at netip.AddrPort) netip.AddrPort {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close(); c.cutOff() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", at.String())
			if err != nil {
				_ = in.Close()
				continue
			}
			if c.keep(in, out) {
				go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
				go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
			}
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

// keep records cs to close at the cut, or closes them now if c is cut, and reports whether it kept them.
func (c *cutter) keep(cs ...net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cut {
		c.conns = append(c.conns, cs...)
		return true
	}
	for _, x := range cs {
		_ = x.Close()
	}
	return false
}

func (c *cutter) cutOff() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cut = true
	for _, x := range c.conns {
		_ = x.Close()
	}
	c.conns = nil
}
