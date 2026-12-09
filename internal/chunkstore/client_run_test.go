package chunkstore

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// invClientAnswers is the run's check of what a client tells its caller.
const invClientAnswers = "a client completes each part of a request once, as its primary answered it"

// clientIDSpan is how far apart the read run's chunk clients take their request IDs.
const clientIDSpan = core.RequestID(1) << 40

// clientNode is the read run's two writers as chunk clients on the client node: the session's first
// incarnation, which dies at its stop, and its successor, which starts with the first's writes left
// without a final answer. Each takes the newest table up to 200 ms after it appears.
type clientNode struct {
	r   *readRun
	ws  []*clientWriter
	out ClientOutput
	err error
	// held is when the first writer's sends began to be held, 0 before; on is the node whose event
	// route takes.
	held core.Tick
	on   uint32
}

// nodeClient is the run's client on a second client node, which routes its events to that node's
// writers alone.
type nodeClient struct {
	*rclient
	n    *clientNode
	node uint32
}

func (k nodeClient) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	k.n.on = k.node
	defer func() { k.n.on = k.n.r.d.rcluster.client.Node }()
	return k.rclient.OnEvent(ctx, ev, out)
}

// clientPart is the range of a file one request ID of a client names.
type clientPart struct {
	off uint64
	n   uint32
}

// clientWriter writes, and in one request of four reads, blocks and parts of blocks of two chunks
// of every PG through its client, with up to 6 parts of requests without a final answer.
type clientWriter struct {
	n        *clientNode
	i        int
	node     core.NodeID
	cl       *Client
	rng      *core.Rand
	start    core.Tick
	stop     core.Tick
	hist     uint32
	token    uint64
	ops      map[uint64]faultOp
	left     map[uint64]uint32
	parts    map[core.RequestID]clientPart
	reissue  []faultOp
	reissued bool
	idle     core.Tick
	given    uint64
	want     uint64
	tableAt  core.Tick
	seen     uint64
	// sw, when set, makes the writer node disk's sweeper of the run's volume, and swept says it reported.
	sw    *Sweeper
	disk  int
	swept bool
}

func newClientNode(r *readRun, first, second *incWriter) *clientNode {
	c := r.d.rcluster
	n := &clientNode{r: r, on: c.client.Node}
	for i, iw := range []*incWriter{first, second} {
		w := &clientWriter{n: n, i: i, node: c.client, rng: iw.rng, start: iw.start, stop: iw.stop, ops: map[uint64]faultOp{}, left: map[uint64]uint32{}, parts: map[core.RequestID]clientPart{}, reissued: i == 0}
		w.cl = NewClient(ClientConfig{Session: iw.session, Incarnation: iw.inc, IDBase: core.RequestID(i+1) * clientIDSpan})
		w.cl.plant = r.clientPlant
		if x := c.hist; x != nil {
			w.hist = x.clients
			x.clients++
		}
		if i == 1 && r.oldTable {
			c.s.AddNode(sim.DefaultClock, nil, func(sn *sim.Node) { c.client2 = sn.Start(nodeClient{c.cl, n, sn.ID()}, nil) })
			w.node = c.client2
		}
		n.ws = append(n.ws, w)
		c.s.Node(w.node.Node).AddActor(w.node, w)
	}
	c.cl.route = n.route
	c.inv.Register(invClientAnswers, func() error { return n.err })
	return n
}

func (w *clientWriter) alive(now core.Tick) bool { return now >= w.start && now < w.stop }

// detachPool frees a buffer only after copying it into each send of it still in the network.
type detachPool struct {
	core.BufPool
	s    *sim.Scheduler
	node uint32
}

func (p detachPool) Free(b core.IOBuf) {
	p.s.Detach(p.node, b)
	p.BufPool.Free(b)
}

// call runs f on w's client, with rp the answer f hands it if any, and returns its actions, its
// timer numbered for w, each send recorded and each completion checked against rp.
func (w *clientWriter) call(ctx *core.Context, acts []core.Action, rp *Response, f func(ctx *core.Context, out *ClientOutput)) []core.Action {
	c := w.n.r.d.rcluster
	cctx := *ctx
	cctx.Pool = detachPool{BufPool: ctx.Pool, s: c.s, node: w.node.Node}
	out := &w.n.out
	out.Reset()
	f(&cctx, out)
	w.want = max(w.want, out.Fetch)
	for _, a := range out.Actions {
		switch a.Kind {
		case core.ActSetTimer:
			a.Timer += core.TimerID(w.i + 1)
		case core.ActNetSend:
			var u Update
			var rd Read
			switch Kind(a.Msg.Body[1]) {
			case KindWrite:
				if DecodeUpdate(a.Msg.Inline(), dataLen(ctx.Pool, a.Msg.Buf), &u) == nil {
					w.n.r.writes[u.ID] = incWrite{inc: uint64(w.i + 1), chunk: u.Chunk}
					w.parts[u.ID] = clientPart{off: uint64(u.Chunk.Index)*core.ChunkSize + uint64(u.Off), n: u.Len}
				}
			case KindPunch:
				if DecodeUpdate(a.Msg.Inline(), 0, &u) == nil {
					w.parts[u.ID] = clientPart{off: uint64(u.Chunk.Index)*core.ChunkSize + uint64(u.Off), n: u.Len}
					w.n.r.sweep.punched[u.ID] = u.Chunk
				}
			case KindRead:
				if DecodeRead(a.Msg.Inline(), 0, &rd) == nil {
					w.parts[rd.ID] = clientPart{off: uint64(rd.Chunk.Index)*core.ChunkSize + uint64(rd.Off), n: rd.Len}
					if w.i == 1 {
						w.n.r.nextReads[rd.ID] = rd.Chunk
					}
				}
			}
			c.hist.invoke(ctx, w.hist, &a)
			c.noteSends([]core.Action{a})
		}
		acts = append(acts, a)
	}
	for _, d := range out.Done {
		if err := w.answers(rp, d); err != nil {
			w.n.err = cmp.Or(w.n.err, err)
			continue
		}
		if w.left[d.Token] -= d.Len; w.left[d.Token] == 0 {
			if w.sw != nil {
				w.sw.Answered()
			}
			delete(w.left, d.Token)
			delete(w.ops, d.Token)
		}
		freeBuf(ctx, d.Buf)
	}
	return acts
}

// answers reports how completion d breaks the client's word to its caller: d is the part rp
// answers, rp is final, d has its status and version, and d's token has that part outstanding.
func (w *clientWriter) answers(rp *Response, d Completion) error {
	var p clientPart
	if rp != nil {
		p = w.parts[rp.ID]
	}
	switch {
	case rp == nil || p != (clientPart{off: d.Off, n: d.Len}):
		return fmt.Errorf("%s: client %d completed %d bytes at %d of request %d, an answer to none of them", invClientAnswers, w.i, d.Len, d.Off, d.Token)
	case rp.Status == StatusRefused || rp.Kind == KindReply && !final(rp.Status):
		return fmt.Errorf("%s: client %d completed request %d on an answer %v, which is sent again", invClientAnswers, w.i, d.Token, rp.Status)
	case d.Status != rp.Status || d.Version != rp.Version:
		return fmt.Errorf("%s: client %d completed request %d %v at version %#x, its primary answered %v at %#x", invClientAnswers, w.i, d.Token, d.Status, d.Version, rp.Status, rp.Version)
	case d.Len > w.left[d.Token]:
		return fmt.Errorf("%s: client %d completed %d bytes of request %d, of which %d were outstanding", invClientAnswers, w.i, d.Len, d.Token, w.left[d.Token])
	}
	return nil
}

// route hands a client its answers, its timer and lost connections while it lives.
func (n *clientNode) route(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
	now := n.r.d.s.Time()
	for _, w := range n.ws {
		if w.node.Node != n.on {
			continue
		}
		switch ev.Kind {
		case core.EvNetRecv:
			id := core.RequestID(le.Uint64(ev.Msg.Body[2:]))
			if (id&^readIDs)/clientIDSpan != core.RequestID(w.i+1) {
				continue
			}
			if !w.alive(now) {
				freeBuf(ctx, ev.Msg.Buf)
				return out, true
			}
			var rp Response
			frame, data := Frame(ctx.Pool, &ev.Msg)
			if DecodeResponse(frame, data, &rp) != nil {
				return w.call(ctx, out, nil, func(ctx *core.Context, o *ClientOutput) { w.cl.OnEvent(ctx, ev, o) }), true
			}
			return w.call(ctx, out, &rp, func(ctx *core.Context, o *ClientOutput) { w.cl.OnEvent(ctx, ev, o) }), true
		case core.EvTimer:
			if ev.Timer == ClientTimer+core.TimerID(w.i+1) && w.alive(now) {
				t := core.Event{Kind: core.EvTimer, Timer: ClientTimer}
				out = w.call(ctx, out, nil, func(ctx *core.Context, o *ClientOutput) { w.cl.OnEvent(ctx, &t, o) })
			}
		case core.EvPeerLost:
			if w.alive(now) {
				out = w.call(ctx, out, nil, func(ctx *core.Context, o *ClientOutput) { w.cl.OnEvent(ctx, ev, o) })
			}
		}
	}
	return out, ev.Kind != core.EvNetRecv
}

// tend hands each live client the newest table once its delay has passed, and the second the
// first's writes left without a final answer once it starts.
func (n *clientNode) tend() {
	c := n.r.d.rcluster
	now := c.s.Time()
	for _, w := range n.ws {
		if !w.alive(now) {
			continue
		}
		if e := c.table.Epoch; e > w.seen {
			w.seen, w.tableAt = e, now+core.Tick(w.rng.Below(200_000))
		}
		next := &c.table
		if w.i == 1 && n.r.oldTable && (w.given == 0 || w.want <= w.given) {
			k := slices.IndexFunc(n.r.tables, func(t Table) bool { return t.Epoch == n.ws[0].given })
			if w.given != 0 || k < 0 {
				continue
			}
			next = &n.r.tables[k]
		}
		if w.given < next.Epoch && now >= w.tableAt {
			t := cloneTable(*next)
			w.given = t.Epoch
			c.s.Node(w.node.Node).Call(w.node, func(ctx *core.Context, acts []core.Action) []core.Action {
				for k, id := range c.ids {
					w.cl.SetAddr(id, c.at(k))
				}
				return w.call(ctx, acts, nil, func(ctx *core.Context, o *ClientOutput) { w.cl.SetTable(ctx, t, o) })
			})
		}
	}
	if first := n.ws[0]; n.r.oldTable && n.held == 0 && now >= first.stop-300_000 {
		n.held = now
		d := 300_000 + core.Tick(n.r.rng.Below(2_700_000))
		for k := range c.reps {
			c.s.Queue(first.node.Node, uint32(k), d)
		}
	}
	if second := n.ws[1]; !second.reissued && now >= second.start {
		// The run commits each session table as acknowledged by every store at once, so its
		// version is the acknowledged one production's floor names.
		second.cl.SetFloor(c.sessions.Version)
		second.reissued = true
		first := n.ws[0]
		for _, tok := range slices.Sorted(maps.Keys(first.ops)) {
			second.reissue = append(second.reissue, first.ops[tok])
		}
		if n.r.oldTable {
			reads := make([]faultOp, 0, 2*len(second.reissue))
			for _, op := range second.reissue {
				reads = append(reads, faultOp{c: op.c, off: op.off, n: op.n})
			}
			second.reissue = append(reads, second.reissue...)
		}
	}
}

func (w *clientWriter) Ready() bool {
	now := w.n.r.d.s.Time()
	if w.sw != nil {
		return w.alive(now) && now >= w.idle && !w.swept
	}
	return w.alive(now) && now >= w.idle && w.reissued && w.cl.Pending() < 6
}

func (w *clientWriter) Next(ctx *core.Context, acts []core.Action) []core.Action {
	if w.sw != nil {
		return w.sweep(ctx, acts)
	}
	var op faultOp
	read := false
	if len(w.reissue) > 0 {
		op, w.reissue = w.reissue[0], w.reissue[1:]
		read = op.data == nil
	} else {
		pg := core.PGID{Pool: testPool, Index: uint32(w.rng.Below(4))}
		op = faultOp{c: chunkIn(pg, 4, uint32(w.rng.Below(2))), off: uint32(w.rng.Below(4)) * core.BlockSize, n: core.BlockSize}
		if w.rng.Chance(1, 4) {
			op.off, op.n = uint32(w.rng.Below(4*core.BlockSize-300)), 1+uint32(w.rng.Below(300))
		}
		read = w.rng.Chance(1, 4)
		if !read {
			op.data = make([]byte, op.n)
			for i := range op.data {
				op.data[i] = byte(w.rng.Below(255) + 1)
			}
		}
	}
	w.token++
	tok := w.token
	f := File{Pool: testPool, Volume: op.c.Volume, Inode: op.c.Inode}
	off := uint64(op.c.Index)*core.ChunkSize + uint64(op.off)
	var err error
	acts = w.call(ctx, acts, nil, func(ctx *core.Context, o *ClientOutput) {
		if read {
			err = w.cl.Read(ctx, tok, f, off, op.n, o)
		} else {
			err = w.cl.Write(ctx, tok, f, off, op.data, false, o)
		}
	})
	if err != nil {
		w.idle = w.n.r.d.s.Time() + 1_000
		return acts
	}
	w.left[tok] = op.n
	if !read {
		w.ops[tok] = op
	}
	return acts
}

// The read run with its writers as chunk clients, the second a new session that starts once every
// node with a disk up holds the fence of the first: across primary changes, table changes and the
// fence, no acknowledged write is lost, no fenced session's write is applied, and every chunk's
// history is linearizable.
func TestChunkClientsWriteAcrossPrimaryChangesAndAFence(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runReadRun(t, seed, true, true, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The fence run with the second writer, the lock's next holder, on a client node of its own and on
// the first's last table until a refusal asks for a newer one, reading first what the first left
// unanswered, and the first's sends of its last 300 ms held in its node's queues for 3 to 6 s, as a
// paused VM's socket holds them: a primary cut off from the control plane, its disks marked down,
// so the fence acknowledged without it, serves the next holder's read or orders its write, then
// the fenced holder's late write, unless it first fetches the table the next holder's read or
// write names (the sessions model's FloorBeforeRead and FloorBeforeOrder).

func TestChunkClientsNextHolderOnAnOldTable(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 100, func(seed uint64) {
		if err := runReadRun(t, seed, true, true, &readPlant{set: func(r *readRun) { r.oldTable = true }}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Seed 1733 of TestChunkClientsWriteAcrossPrimaryChangesAndAFence (issue #11): a first-session
// write ordered as 2.46 is held unanswered at disk 2 when disk 1, its primary, is cut off. Disk 3,
// fenced, drops the session's resend table; disk 2, not yet fenced, peers interval 5, keeps 2.46,
// recovers it from disk 3 with no entry for the write, and orders the held copy again as 5.1,
// which disk 3 refuses as fenced, so interval 6 drops it. A read then returns 2.46: the write took
// effect at its first version, not its last.
func TestChunkClientsRunSeed1733AWriteOrderedTwiceKeepsItsFirstVersion(t *testing.T) {
	t.Parallel()
	if err := runReadRun(t, 1733, true, true, nil); err != nil {
		t.Fatal(err)
	}
}

// Planted, a primary that orders a write whose floor is above its store's session table (the
// sessions model's neg-floor-skipped) breaks the lock order of the old-table run at seed 59.
func TestPlantedBelowFloorBreaksTheLockOrder(t *testing.T) {
	t.Parallel()
	err := runReadRun(t, 59, true, true, &readPlant{inv: invLockOrder, set: func(r *readRun) { r.oldTable, r.d.replicaPlants.belowFloor = true, true }})
	if err == nil || !strings.Contains(err.Error(), invLockOrder) {
		t.Fatalf("seed 59: %v", err)
	}
}

// Planted, a primary that serves a read whose floor is above its store's session table (the
// sessions model's neg-read-floor-skipped) breaks the lock read of the old-table run at seed 88.
func TestPlantedReadBelowFloorBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	err := runReadRun(t, 88, true, true, &readPlant{inv: invLockRead, set: func(r *readRun) { r.oldTable, r.d.replicaPlants.readBelowFloor = true, true }})
	if err == nil || !strings.Contains(err.Error(), invLockRead) {
		t.Fatalf("seed 88: %v", err)
	}
}

// Planted, a primary that serves a read while a version of its chunk ordered below the read's floor
// waits to commit (the sessions model's neg-read-settle-skipped) breaks the lock read of the fence run
// at seed 209.
func TestPlantedReadUnsettledBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	err := runReadRun(t, 209, true, true, &readPlant{inv: invLockRead, set: func(r *readRun) { r.d.replicaPlants.readUnsettled = true }})
	if err == nil || !strings.Contains(err.Error(), invLockRead) {
		t.Fatalf("seed 209: %v", err)
	}
}

// Seed 464 of the old-table run and seed 209 of the fence run (review readfloor, blocker B1): node
// 0, its store holding the fence and a session 1 write ordered before it still waiting for its
// members, answers the next holder's read with the version below, then acknowledges the write.
func TestChunkClientsRunSeedsAReadMissesAFencedWriteThatThenCommits(t *testing.T) {
	t.Parallel()
	if err := runReadRun(t, 464, true, true, &readPlant{set: func(r *readRun) { r.oldTable = true }}); err != nil {
		t.Errorf("old-table run, seed 464: %v", err)
	}
	if err := runReadRun(t, 209, true, true, nil); err != nil {
		t.Errorf("fence run, seed 209: %v", err)
	}
}

// Planted in the clients of the run, a write sent again under a new request ID (1 of the first 30
// seeds) and a write naming its own ID as the oldest outstanding (26 of 30) each have a primary
// answer a write stale before its client heard a final answer to it: the client has named as final
// an ID it never heard answered. A refusal taken as final, and a refused write completed OK and
// sent again (each 27 of 30), tell the caller what no final answer said, and a write sent again
// after its final answer completes twice (30 of 30).
func TestPlantedClientBugsBreakTheClientRun(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name  string
		seed  uint64
		plant clientPlants
		inv   string
	}{
		{"a write sent again under a new ID", 23, clientPlants{resendNewID: true}, invStaleOnlyHeard},
		{"a refusal taken as final", 0, clientPlants{refusedFinal: true}, invClientAnswers},
		{"a write naming its own ID as the oldest", 0, clientPlants{oldestOwn: true}, invStaleOnlyHeard},
		{"a refused write completed OK", 0, clientPlants{refusedOK: true}, invClientAnswers},
		{"a write sent again after its final answer", 0, clientPlants{keepAnswered: true}, invClientAnswers},
	} {
		err := runReadRun(t, p.seed, true, true, &readPlant{inv: p.inv, set: func(r *readRun) { r.clientPlant = p.plant }})
		if err == nil || !strings.Contains(err.Error(), p.inv) {
			t.Errorf("%s at seed %d: %v", p.name, p.seed, err)
		}
	}
}
