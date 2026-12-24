package fsclient

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A mount's state, which explain mount prints, names the link its writes wait for room on, how many bytes wait and since when.
func TestAMountsStateNamesTheLinkItsWritesWaitFor(t *testing.T) {
	g := &Mount{cl: chunkstore.NewClient(chunkstore.ClientConfig{Session: 1, Incarnation: 1})}
	ctx := &core.Context{Now: 7, Raw: 7, Pool: sim.NewPool(64<<20, 0)}
	var out chunkstore.ClientOutput
	g.cl.SetAddr(1, core.NodeID{Node: 3, Loop: 2})
	g.cl.SetTable(ctx, chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Interval: 1, Members: []chunkstore.Member{{Disk: 1}}}}}}}, &out)
	for i := range uint64(chunkstore.LinkRoom>>20 + 2) {
		if err := g.cl.Write(ctx, i+1, chunkstore.File{Pool: 1, Volume: 1, Inode: 1}, i<<20, make([]byte, 1<<20), false, &out); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := string(g.Dump(nil)), "  link to node 3 loop 2 has no room: 2097152 bytes wait, since 7\n"; !strings.Contains(got, want) {
		t.Errorf("the mount's state is\n%swant a line %q", got, want)
	}
}

// A read's line names the slot of the request it answers, or the group a reclaim re-registers in:
// it said "group 0" for every request's read, which read as metadata group 0 (#106).
func TestADumpedReadNamesItsSlotOrItsReclaimGroup(t *testing.T) {
	g := &Mount{m: &Machine{waits: map[uint64]wait{5: {slot: 2}}}}
	if got, want := string(g.appendRead(nil, &sentRead{token: 5, rd: meta.Read{Start: []byte("k")}})), "token 5 slot 2 start \"k\"\n"; got != want {
		t.Fatalf("a request's read dumps as %q, want %q", got, want)
	}
	if got, want := string(g.appendRead(nil, &sentRead{group: 3, rd: meta.Read{Reg: meta.RegReopen, Session: 4, Term: 1}})), "token 0 reclaim group 3 reg reopen session 4 term 1 start \"\"\n"; got != want {
		t.Fatalf("a reclaim's read dumps as %q, want %q", got, want)
	}
}

// The mount's facts list each request in hand with its step and its handle's marks, and the
// handles a successor adopted, telling a handle that lost writes (lost) from one whose file holds
// writes a crash would lose (unsynced), which the dump's Lost mixed (bug124).
func TestAMountsFactsListRequestsInHandAndMarkedHandles(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 30})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if h.m.lat.N < 2 {
		t.Errorf("the machine counted %d latencies of its CREATE and FLUSH", h.m.lat.N)
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Lost: true}, {Fh: fh + 1, Ino: ino}}, &h.out)
	h.held = true
	h.ctx.Now = 5
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	var f ops.Mount
	h.m.fact(105, &f)
	want := []ops.MountHandle{{Fh: fh, Inode: ino, Marks: "adopted, lost"}, {Fh: fh + 1, Inode: ino, Marks: "adopted"}}
	if !slices.Equal(f.Handles, want) {
		t.Errorf("handles %+v, want %+v", f.Handles, want)
	}
	if len(f.Ops) == 0 || f.Ops[0].Op != "STATFS" || f.Ops[0].AgeUs != 100 || f.Ops[0].Step == "" {
		t.Errorf("requests in hand %+v, want the STATFS, 100 µs in hand", f.Ops)
	}
	if f.OpenHandles != 2 || f.PendingErrors != 1 {
		t.Errorf("%d handles open, %d whose next request fails; want 2 and the lost one", f.OpenHandles, f.PendingErrors)
	}
	h.m.handles[fh].unheld = true
	h.m.handles[fh+1].unheld = true
	h.m.unheard(ino, EIO)
	h.m.fact(105, &f)
	if f.LostFiles != 1 {
		t.Errorf("%d files lost writes nobody was told of, want 1", f.LostFiles)
	}
	h.m.handles[fh].unheld, h.m.handles[fh+1].unheld = false, false
	h.m.handles[fh].lost = 0
	h.m.nodes[ino].wb.buf = core.IOBuf{Slot: 1, Gen: 1}
	if got := h.m.marks(fh); got != "adopted, unsynced" {
		t.Errorf("a handle whose file holds buffered writes is marked %q, want adopted, unsynced", got)
	}
	h.m.nodes[ino].wb.buf = core.NoBuf
}

// A mount's facts give the requests it answered a second, between the two reads at least
// rateWindow apart that last rolled it, so a slow mount tells from a stuck one in one read.
func TestAMountsFactsGiveItsAnswerRate(t *testing.T) {
	g := &Mount{}
	var f ops.Mount
	for _, x := range []struct {
		now           core.Tick
		answered, per uint64
		known         bool
	}{{10_000_000, 100, 0, false}, {15_000_000, 400, 0, false}, {20_000_000, 600, 50, true}, {35_000_000, 900, 30, true}, {60_000_000, 900, 0, true}} {
		g.answered = x.answered
		g.Fact(x.now, &f)
		if f.Answered != x.answered || f.AnsweredPerSec != x.per || f.RateKnown != x.known {
			t.Fatalf("at %d with %d answered the facts give %d, %d a second (known %v), want %d (known %v)", x.now, x.answered, f.Answered, f.AnsweredPerSec, f.RateKnown, x.per, x.known)
		}
	}
}

// A mount's facts give the latencies of the requests it finished in the window its rate covers,
// none once a window passed with no read to close it.
func TestAMountsFactsGiveTheLatenciesOfItsRateWindow(t *testing.T) {
	g := &Mount{m: &Machine{}}
	var f ops.Mount
	g.Fact(10_000_000, &f)
	for range 99 {
		g.m.lat.Add(100)
	}
	g.m.lat.Add(50_000)
	for _, x := range []struct {
		now  core.Tick
		want []ops.LatencyCount
	}{{15_000_000, nil}, {20_000_000, []ops.LatencyCount{{FloorUs: core.LatFloor(core.LatBucket(100)), Count: 99}, {FloorUs: core.LatFloor(core.LatBucket(50_000)), Count: 1}}},
		{45_000_000, nil}} {
		f = ops.Mount{}
		g.Fact(x.now, &f)
		if !slices.Equal(f.Latency, x.want) {
			t.Fatalf("at %d the facts give latencies %v, want %v", x.now, f.Latency, x.want)
		}
	}
}

// A mount's first facts read after it answered requests must not give a measured 0 a second: a
// busy mount would read as stuck, the very thing the rate is there to rule out. Its rate is unknown
// until a whole window has passed.
func TestAMountsFirstFactsReadGivesNoFalseZeroRate(t *testing.T) {
	g := &Mount{}
	var f ops.Mount
	g.answered = 100
	g.Fact(10_000_000, &f)
	if f.Answered != 100 || f.RateKnown {
		t.Fatalf("a mount that answered %d requests reads %d a second, known %v, at its first facts read", f.Answered, f.AnsweredPerSec, f.RateKnown)
	}
}

// A request's line names each answer it waits for, the lapse line counts the flushes the chunk client refused (bug232),
// and a handle opened for direct I/O says so (lock270): each took a temporary print to learn.
func TestADumpNamesWhatEachRequestWaitsFor(t *testing.T) {
	o := &op{req: fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: 5}}
	m := &Machine{ops: []*op{o}, waits: map[uint64]wait{1: {o: o, kind: waitTxn}, 2: {o: o, kind: waitChunk}, 3: {o: o, kind: waitChunk}, 4: {o: o}, 5: {o: o, kind: waitOpener}}}
	g := &Mount{m: m, refused: []ChunkCall{{Token: 3}}, held: []TxnSend{{Token: 1}}}
	d := string(g.Dump(nil))
	for _, want := range []string{" frames 0 refused 1\n", " pending 0 waits held txn, chunk, refused flush, read, opener session "} {
		if !strings.Contains(d, want) {
			t.Errorf("the dump lacks %q:\n%s", want, d)
		}
	}
	if got := string(appendHandle(nil, &Handle{Fh: 1, Ino: 5, Direct: true})); !strings.HasSuffix(got, " Direct") {
		t.Errorf("a direct handle dumps as %q", got)
	}
}
