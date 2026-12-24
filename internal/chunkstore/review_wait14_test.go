package chunkstore

import (
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// reviewRun has mounts write through a pool of 1 to 8 PGs that splits up to 3 times, against the resend tables of 3
// disks. Each disk logs any send, in any order, at any PG count between the send's table's and the pool's, some logging
// nothing for long, some refilled from another disk. No disk may take a write whose client has no answer for one the
// client heard, whatever table each holds. Mounts start at any point, and may hold their first table for the whole run.
func reviewRun(t *testing.T, seed uint64, plant clientPlants) (err error, splitsSeen, stales int) {
	rng := core.NewRand(seed ^ 0x3e71e4)
	tbl := rtable(1<<rng.Below(4), 2)
	tables := []Table{tbl}
	type disk struct {
		x    *Index
		ver  uint64
		away bool
	}
	disks := make([]*disk, 3)
	for i := range disks {
		disks[i] = &disk{x: newIndex(t)}
	}
	type mount struct {
		c     *Client
		inc   uint64
		ctx   core.Context
		out   ClientOutput
		at    int
		stuck bool
		open  map[core.RequestID]Update
		peer  map[core.RequestID]core.NodeID
		heard []core.RequestID
		sends []Update
	}
	var mounts []*mount
	take := func(m *mount) {
		for _, a := range m.out.Actions {
			if a.Kind != core.ActNetSend || Kind(a.Msg.Body[1]) != KindPunch {
				continue
			}
			var u Update
			if e := DecodeUpdate(a.Msg.Inline(), 0, &u); e != nil {
				err = e
				return
			}
			m.open[u.ID], m.peer[u.ID] = u, a.Peer
			m.sends = append(m.sends, u)
		}
		m.out.Reset()
	}
	start := func() {
		m := &mount{inc: uint64(len(mounts) + 1), at: int(rng.Below(uint64(len(tables)))), stuck: rng.Chance(1, 3), open: map[core.RequestID]Update{}, peer: map[core.RequestID]core.NodeID{}}
		m.c = NewClient(ClientConfig{Session: 5, Incarnation: m.inc, IDBase: core.RequestID(rng.Below(1 << 40))})
		m.c.plant = plant
		m.ctx = core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(4<<20, 0)}
		for d := uint32(1); d <= 3; d++ {
			m.c.SetAddr(d, core.NodeID{Node: d - 1})
		}
		if rng.Chance(3, 4) {
			m.c.SetTable(&m.ctx, tables[m.at], &m.out)
		} else {
			m.at = -1
		}
		take(m)
		mounts = append(mounts, m)
	}
	start()
	file := testFile
	for step := 0; step < 600 && err == nil; step++ {
		m := mounts[rng.Below(uint64(len(mounts)))]
		switch k := rng.Below(100); {
		case k < 35:
			file.Inode = core.InodeID(rng.Below(24) + 1)
			if e := m.c.Punch(&m.ctx, uint64(step), file, 0, core.BlockSize, &m.out); e != nil {
				return e, 0, 0
			}
			take(m)
		case k < 75 && len(m.sends) > 0:
			// A disk logs a copy of any send yet made, at its own primary's table: at or past the send's.
			u := m.sends[rng.Below(uint64(len(m.sends)))]
			d := disks[rng.Below(3)]
			if d.away {
				continue
			}
			from := 0
			for from < len(tables)-1 && tables[from].Epoch < u.PG.Epoch {
				from++
			}
			p := tables[from+int(rng.Below(uint64(len(tables)-from)))].Pools[0]
			pgs := uint32(len(p.PGs))
			if v, stale := d.x.Resent(testPool, u.Chunk, pgs, 5, m.inc, uint64(u.ID)); stale || v != 0 {
				if _, open := m.open[u.ID]; stale && open {
					return fmt.Errorf("step %d: write %d of mount %d, with no answer, is stale at a disk with %d PGs", step, u.ID, m.inc, pgs), 0, 0
				}
				if stale {
					stales++
				}
				continue
			}
			d.ver++
			e := disklog.WriterEntry(testPool, u.Chunk, d.ver, pgs, 5, m.inc, uint64(u.ID), u.Oldest)
			e.Last = true
			d.x.writer(&e)
		case k < 85 && len(m.open) > 0:
			// The oldest of one group may go unanswered for the whole run.
			ids := make([]core.RequestID, 0, len(m.open))
			for id := range m.open {
				if !m.stuck || m.open[id].Chunk.Inode != 1 {
					ids = append(ids, id)
				}
			}
			if len(ids) == 0 {
				continue
			}
			slices.Sort(ids)
			id := ids[0]
			for _, i := range ids {
				if rng.Chance(1, 2) {
					id = i
				}
			}
			rp := Response{Kind: KindReply, ID: id, Version: MakeVersion(1, 1)}
			ev := core.Event{Kind: core.EvNetRecv, Peer: m.peer[id]}
			ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &rp)))
			delete(m.open, id)
			m.c.OnEvent(&m.ctx, &ev, &m.out)
			if len(m.out.Done) != 1 {
				return fmt.Errorf("step %d: the answer to %d completed %d", step, id, len(m.out.Done)), 0, 0
			}
			take(m)
		case k < 88 && len(tables) < 4 && rng.Chance(1, 3):
			tbl = cloneTable(split(tbl))
			tables = append(tables, tbl)
		case k < 92 && m.at < len(tables)-1:
			m.at += 1 + int(rng.Below(uint64(len(tables)-1-m.at)))
			m.c.SetTable(&m.ctx, tables[m.at], &m.out)
			take(m)
		case k < 94:
			d := disks[rng.Below(3)]
			d.away = !d.away
		case k < 96 && len(mounts) < 5:
			start()
		case k < 97:
			m.ctx.Now += ClientResendAfter
			m.c.OnEvent(&m.ctx, &core.Event{Kind: core.EvTimer, Timer: ClientTimer}, &m.out)
			take(m)
		case k == 98:
			// A refill: a chunk's records copied to a disk that may hold no trim, under any table.
			src, dst := disks[rng.Below(3)], disks[rng.Below(3)]
			if src == dst {
				continue
			}
			if rng.Chance(1, 2) {
				dst.x = newIndex(t)
			}
			pgs := uint32(len(tables[rng.Below(uint64(len(tables)))].Pools[0].PGs))
			for i := core.InodeID(1); i <= 24; i++ {
				c := core.ChunkID{Volume: testFile.Volume, Inode: i}
				b := src.x.appendResendRecords(nil, testPool, c, nil)
				dst.ver++
				for ; len(b) > 0; b = b[resendRecordSize:] {
					f := func(n int) uint64 { return binary.LittleEndian.Uint64(b[8*n:]) }
					dst.x.copies = append(dst.x.copies, disklog.ResendEntry(testPool, c, dst.ver, pgs, f(0), f(1), f(2), f(3)))
				}
				dst.x.copied(&disklog.Entry{Pool: testPool, Chunk: c, Version: dst.ver, Interval: 1 << 30})
			}
		}
	}
	return err, len(tables) - 1, stales
}

func TestReviewNoDiskTakesAnUnheardWriteForAHeardOneAtAnyTables(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 400, func(seed uint64) {
		err, _, stales := reviewRun(t, seed, clientPlants{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		reviewStales.Add(int64(stales))
	})
	if reviewStales.Load() == 0 {
		t.Error("no late copy was answered stale")
	}
	t.Logf("%d late copies answered stale", reviewStales.Load())
}

var reviewStales atomic.Int64

func TestReviewPlantsAreCaught(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]clientPlants{"half": {oldestInHalf: true}, "first": {madeAsFound: true}} {
		bad := 0
		for seed := range uint64(50) {
			if err, _, _ := reviewRun(t, seed, p); err != nil {
				bad++
			}
		}
		t.Logf("%s: %d of 50 seeds", name, bad)
		if bad == 0 {
			t.Errorf("%s: never caught", name)
		}
	}
}

// reviewStopped is a client with n writes that wait, each in a stopped PG of its own, and, with behind, one more queued
// behind each, past the window. PG 0 is healthy.
func reviewStopped(t testing.TB, n int, behind bool) (*tclient, File, []byte) {
	const pgs = 1 << 14
	tbl := rtable(pgs, 2)
	for i := 1; i < pgs; i++ {
		for j := range tbl.Pools[0].PGs[i].Members {
			tbl.Pools[0].PGs[i].Members[j].Mark = MarkDown
		}
	}
	h := newTClient(t, tbl)
	h.ctx.Pool = sim.NewPool(1<<30, 0)
	data := make([]byte, 100)
	healthy, seen := File{}, map[uint32]File{}
	for i := core.InodeID(1); len(seen) < n || healthy.Inode == 0; i++ {
		f := File{Pool: testPool, Volume: 1, Inode: i}
		pg := core.PGIndexOf(core.ChunkID{Volume: 1, Inode: i}.Hash(), pgs)
		if pg == 0 {
			healthy = f
		} else if len(seen) < n {
			seen[pg] = f
		}
	}
	put := func(f File) {
		op := part(1, f, 0, 100)
		op.kind, op.buf = KindWrite, core.NoBuf
		h.c.queued = append(h.c.queued, op)
	}
	for _, f := range seen {
		put(f)
	}
	h.c.pump(&h.ctx, &h.out)
	h.out.Reset()
	if behind {
		h.c.next += RequestWindow
		for _, f := range seen {
			put(f)
		}
	}
	return h, healthy, data
}

func reviewOp(h *tclient, f File, data []byte) {
	h.ctx.Now++
	h.out.Reset()
	if err := h.c.Write(&h.ctx, 9, f, 0, data, false, &h.out); err != nil {
		h.t.Fatal(err)
	}
	for _, a := range h.out.Actions {
		if a.Kind == core.ActNetSend && Kind(a.Msg.Body[1]) == KindWrite {
			rp := Response{Kind: KindReply, ID: core.RequestID(le.Uint64(a.Msg.Body[2:])), Version: MakeVersion(1, 1)}
			ev := core.Event{Kind: core.EvNetRecv, Peer: a.Peer}
			ev.Msg.Len = uint16(len(AppendResponse(ev.Msg.Body[:0], &rp)))
			h.out.Reset()
			h.c.OnEvent(&h.ctx, &ev, &h.out)
			if len(h.out.Done) != 1 {
				h.t.Fatal("the healthy write did not complete")
			}
			return
		}
	}
	h.t.Fatal("the healthy write was not sent")
}

func BenchmarkReviewWriteBesideWaiting(b *testing.B) {
	for _, n := range []int{0, 64, 1000, 4000, 10000} {
		for _, behind := range []bool{false, true} {
			b.Run(fmt.Sprintf("waiting=%d/behind=%v", n, behind), func(b *testing.B) {
				h, f, data := reviewStopped(b, n, behind)
				b.ReportAllocs()
				for b.Loop() {
					reviewOp(h, f, data)
				}
			})
		}
	}
}

// One stopped PG has a write that waits and n queued behind it, past its window.
func BenchmarkReviewWriteBesideOneFullPG(b *testing.B) {
	for _, n := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("queued=%d", n), func(b *testing.B) {
			h, f, data := reviewStopped(b, 1, true)
			for range n {
				h.c.queued = append(h.c.queued, h.c.queued[0])
			}
			b.ReportAllocs()
			for b.Loop() {
				reviewOp(h, f, data)
			}
		})
	}
}

// All the waiting writes go out in one call, as when their PGs serve again.
func TestReviewTimeOfOneCallThatSendsEveryWaitingWrite(t *testing.T) {
	for _, n := range []int{64, 1000, 4000, 10000} {
		h, _, _ := reviewStopped(t, n, false)
		tbl := rtable(1<<14, 2)
		tbl.Epoch = 2
		at := time.Now()
		h.c.SetTable(&h.ctx, tbl, &h.out)
		t.Logf("%d waiting: %d actions in %v", n, len(h.out.Actions), time.Since(at))
	}
}

// One punch of a hole of n chunks in a file, on a pool with every PG healthy, each answered in the order it was sent: the
// client's own time for it. The largest takes 2.5 s on the change's base and fails here past 15 s.
func TestReviewTimeOfAPunchOfAWholeFile(t *testing.T) {
	for _, pgs := range []uint32{128, 1024, 4096} {
		for _, n := range []uint64{4096, 8192, 25600} {
			t.Run(fmt.Sprintf("pgs=%d/chunks=%d", pgs, n), func(t *testing.T) {
				h := newTClient(t, rtable(pgs, 2))
				at := time.Now()
				if err := h.c.Punch(&h.ctx, 1, testFile, 0, n*core.ChunkSize, &h.out); err != nil {
					t.Fatal(err)
				}
				first := time.Since(at)
				var sent []core.Action
				done := 0
				for {
					for _, a := range h.out.Actions {
						if a.Kind == core.ActNetSend && Kind(a.Msg.Body[1]) == KindPunch {
							sent = append(sent, a)
						}
					}
					done += len(h.out.Done)
					h.out.Reset()
					if len(sent) == 0 {
						break
					}
					if time.Since(at) > 15*time.Second {
						t.Errorf("first call %v; %d of %d chunks answered in %v, stopped", first, done, n, time.Since(at))
						return
					}
					rp := Response{Kind: KindReply, ID: core.RequestID(le.Uint64(sent[0].Msg.Body[2:])), Version: MakeVersion(1, 1)}
					ev := core.Event{Kind: core.EvNetRecv, Peer: sent[0].Peer}
					ev.Msg.Len = uint16(len(AppendResponse(ev.Msg.Body[:0], &rp)))
					sent = sent[1:]
					h.c.OnEvent(&h.ctx, &ev, &h.out)
				}
				if done != int(n) {
					t.Fatalf("%d of %d done", done, n)
				}
				t.Logf("first call %v, all in %v", first, time.Since(at))
			})
		}
	}
}

// reviewBeside is how many of a window and 100 writes to a healthy PG complete beside one that waits, for client c.
func reviewBeside(h *tclient) int {
	h.write(1, offIn(0), []byte("stuck"))
	done := len(h.done)
	for i := range RequestWindow + 100 {
		h.write(uint64(i+2), offIn(1), []byte("x"))
		h.ok()
	}
	return len(h.done) - done
}

// The limit the change leaves: a mount whose first table names a split pool still stalls the whole pool.
func TestReviewAMountStartedAfterASplitStillStalls(t *testing.T) {
	tbl := stopped()
	tbl.Pools[0].Split = tbl.Epoch
	if n := reviewBeside(newTClient(t, tbl)); n >= RequestWindow+100 {
		t.Fatalf("%d writes completed: the limit is gone", n)
	}
}

// A mount that ran since before the split, and so knows the count the pool was made with, takes a new session, as after a
// fence: its new client, given the table as Mount.take gives it, no longer knows, and one write that waits stalls the pool.
func TestReviewAFencedMountKeepsWhatItKnewOfTheMadeCount(t *testing.T) {
	tbl := stopped()
	h := newTClient(t, tbl)
	next := cloneTable(split(tbl))
	h.c.SetTable(&h.ctx, next, &h.out)
	h.take()
	old := h.c
	h.c = NewClient(ClientConfig{Session: 4, Incarnation: 1, IDBase: old.LastID()})
	for d := uint32(1); d <= 3; d++ {
		h.c.SetAddr(d, core.NodeID{Node: d - 1})
	}
	h.c.SetTable(&h.ctx, next, &h.out)
	old.Abandon(&h.ctx, &h.out)
	h.take()
	if n := reviewBeside(h); n != RequestWindow+100 {
		t.Fatalf("%d of %d writes to a healthy PG completed beside one that waits, after a session change", n, RequestWindow+100)
	}
}

// Two pools that split before the client's first table: a write that waits in one holds up no write of the other. With
// sameMade no longer comparing pools it fails, and no test of the change does.
func TestReviewAWriteThatWaitsHoldsUpNoOtherPool(t *testing.T) {
	tbl := stopped()
	other := cloneTable(rtable(2, 2)).Pools[0]
	other.ID = testPool + 1
	tbl.Pools = append(tbl.Pools, other)
	tbl.Pools[0].Split, tbl.Pools[1].Split = tbl.Epoch, tbl.Epoch
	h := newTClient(t, tbl)
	h.write(1, offIn(0), []byte("stuck"))
	f := testFile
	f.Pool = other.ID
	for i := range RequestWindow + 100 {
		if err := h.c.Write(&h.ctx, uint64(i+2), f, 0, []byte("x"), false, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		h.ok()
	}
	if n := len(h.done); n != RequestWindow+100 {
		t.Fatalf("%d of %d writes to another pool completed", n, RequestWindow+100)
	}
}

// The window's edge: with ID 1 waiting, a write of its PG takes ID RequestWindow+1, the last a primary takes with oldest 1,
// and the next one waits. All land once the PG serves.
func TestReviewTheWindowsEdge(t *testing.T) {
	h := newTClient(t, stopped())
	h.ids = newIDRules(h.ctx.Pool, 2)
	h.write(1, offIn(0), []byte("stuck"))
	for i := range RequestWindow - 1 {
		h.write(uint64(i+2), offIn(1), []byte("x"))
		h.ok()
	}
	h.write(RequestWindow+1, offIn(0), []byte("last in"))
	h.write(RequestWindow+2, offIn(0), []byte("first out"))
	if len(h.c.writes) != 2 || len(h.c.queued) != 1 {
		t.Fatalf("%d writes with an ID and %d without, want 2 and 1", len(h.c.writes), len(h.c.queued))
	}
	tbl := rtable(2, 2)
	tbl.Epoch++
	h.c.SetTable(&h.ctx, tbl, &h.out)
	h.take()
	for h.c.Pending() > 0 && h.ids.err == nil && h.ok() > 0 {
	}
	if h.ids.err != nil || h.c.Pending() > 0 {
		t.Fatalf("%v, %d pending", h.ids.err, h.c.Pending())
	}
}

// Writes made before the client has a table are counted over their whole pool, so none is past the window of the PG the
// table then puts it in.
func TestReviewWritesBeforeTheFirstTableKeepTheWindow(t *testing.T) {
	h := newTClient(t, Table{})
	if err := h.c.Punch(&h.ctx, 1, testFile, 0, (RequestWindow+50)*core.ChunkSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	if len(h.c.writes) != RequestWindow+1 && len(h.c.writes) != RequestWindow {
		t.Fatalf("%d IDs taken before a table", len(h.c.writes))
	}
	h.c.SetTable(&h.ctx, rtable(1, 2), &h.out)
	h.take()
	for h.c.Pending() > 0 && h.ok() > 0 {
	}
	if h.c.Pending() > 0 {
		t.Fatalf("%d pending", h.c.Pending())
	}
}
