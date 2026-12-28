package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// unheardFull has every disk's primary count the pool full but for mounts not heard from, or, not on, with room.
func (c *rcluster) unheardFull(on bool) {
	for d := range c.reps {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			r.SetPool(testPool, Pool{WriteLimit: 90})
			for k := range uint32(3) {
				r.SetDisk(k+1, 1<<20, 0)
			}
			blocks := uint64(0)
			if on {
				blocks = 4 << 20
			}
			r.SetGrants(testPool, blocks, blocks)
		})
	}
}

// refusedTaken has a mount write X to a chunk. The primary orders it, and the mount hears a refusal of it all the same: with
// resent, of a second copy, sent as the first's answer took too long, at a pool now full but for mounts not heard from; else
// of the version itself, which a member refused and the next interval keeps. Another client then writes Y over X, and the pool has room again.
// It reports whether the chunk holds Y once the mount's write ended.
func refusedTaken(t *testing.T, plant clientPlants, resent bool) error {
	c := newRCluster(t, rtable(4, 2))
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{1, 2}}, 0, 1, 2)
	m := newMountClient(c, 1, plant)
	ch := chunkIn(pg0, 4, 0)
	sends := 0
	m.sent = func(*core.Context, *core.Action) { sends++ }
	c.unheardFull(false)
	if resent {
		c.s.Partition(0, 2, false)
		m.write(ch)
		c.runFor(ClientResendAfter / 2)
		c.unheardFull(true)
		for end := c.s.Time() + 10*sec; sends < 2 && c.s.Time() < end; {
			c.runFor(1000)
		}
		c.runFor(ClientRetryAfter / 2)
		c.s.Heal(0, 2)
	} else {
		restore := c.refuse()
		m.write(ch)
		c.runFor(ClientRetryAfter / 2)
		restore()
		next := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
		c.publish(next, true)
	}
	y := c.update(c.pgFields(pg0), ch, 0, []byte{'y'}, 0, func(u *Update) { u.Session, u.Granted = 2, true })
	for end := c.s.Time() + 20*sec; c.s.Time() < end; c.runFor(1000) {
		if _, ok := c.cl.replies[y]; ok {
			break
		}
	}
	if rp := c.reply(y); rp.Status != StatusOK {
		return fmt.Errorf("Y answered %+v", rp)
	}
	c.unheardFull(false)
	m.table(c.table)
	m.finish(ch)
	if m.err != nil {
		return m.err
	}
	if got := c.readNow(pg0, ch, 0, 1); !bytes.Equal(got, []byte{'y'}) {
		return fmt.Errorf("the chunk reads %d after Y was acknowledged: X landed again over it", got[0])
	}
	return nil
}

// A mount's write that was refused though a primary took it lands once: it goes on under its request ID, which the primary
// knows. Under a new one, it is ordered again and lands over a write that another client made since
// (the epoch model's RenewResent and RenewTaken).
func TestARefusedWriteThatWasTakenNeverLandsOverANewerOne(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		name   string
		resent bool
		plant  clientPlants
	}{
		{"a second copy refused", true, clientPlants{renewResent: true, renewAtOnce: true}},
		{"its version refused by a member", false, clientPlants{renewRefused: true, renewAtOnce: true}},
	} {
		if err := refusedTaken(t, clientPlants{renewAtOnce: true}, x.resent); err != nil {
			t.Errorf("%s: %v", x.name, err)
		}
		if err := refusedTaken(t, x.plant, x.resent); err == nil {
			t.Errorf("%s, and the write given a new ID: Y stands", x.name)
		} else {
			t.Logf("%s, and the write given a new ID: %v", x.name, err)
		}
	}
}

// besideWaiting has a write to a PG with room but for mounts not heard from, then others small writes to another PG, each once the last
// ended, then a flush under a space grant to the first PG. It gives how long the flush took, at most 5 s, and how the first
// write, which waited all the while, ended once the pool had room.
func besideWaiting(t *testing.T, plant clientPlants, others int) (took core.Tick, first Status) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = storageLoopPool
	c := newRClusterOn(t, tbl, sim.New(1, set))
	m := newMountClient(c, 1, plant)
	limit := func(unheard uint64) {
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			r.SetPool(testPool, Pool{WriteLimit: 90})
			for d, size := range []uint64{1 << 20, 50_000, 1 << 20} {
				r.SetDisk(uint32(d+1), size, 0)
			}
			r.SetGrants(testPool, unheard, unheard)
		})
	}
	limit(131_072)
	put := func(tok uint64, ch core.ChunkID, off uint64, granted bool) {
		m.busy[tok] = ch
		m.call(func(ctx *core.Context) {
			if err := m.cl.Write(ctx, tok, File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}, uint64(ch.Index)*core.ChunkSize+off, make([]byte, core.BlockSize), granted, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	wait := func(tok uint64, within core.Tick) bool {
		for end := c.s.Time() + within; c.s.Time() < end; c.runFor(200) {
			if _, busy := m.busy[tok]; !busy {
				return true
			}
		}
		return false
	}
	const waits, small, flush = 1 << 32, 2 << 32, 3 << 32
	full, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	put(waits, full, 0, false)
	c.runFor(100_000)
	for i := range uint64(others) {
		put(small+i, well, i%64*core.BlockSize, false)
		if !wait(small+i, 5*sec) {
			t.Fatalf("small write %d hangs", i)
		}
	}
	from := c.s.Time()
	put(flush, full, core.BlockSize*512, true)
	wait(flush, 5*sec)
	took = c.s.Time() - from
	if _, busy := m.busy[waits]; !busy {
		t.Fatal("the first write did not wait: the run shows nothing")
	}
	limit(0)
	if !wait(waits, ClientRetryMax+sec) {
		t.Fatalf("the first write still waits %d ms after the pool has room", (ClientRetryMax+sec)/1000)
	}
	return took, m.ends[waits]
}

// #547: a flush of data the program was told is written ends in its usual time beside a write of its PG that waits for
// room, however many other writes the mount made since: past RequestWindow of them, a waiting write that keeps its ID holds it up.
func TestAWaitingWriteHoldsUpNoFlushOfItsPG(t *testing.T) {
	t.Parallel()
	for _, others := range []int{100, RequestWindow + 10} {
		if took, first := besideWaiting(t, clientPlants{}, others); took > sec/10 || first != StatusOK {
			t.Errorf("after %d other writes the flush took %d ms; the write that waited ended %v", others, took/1000, first)
		}
	}
	if took, _ := besideWaiting(t, clientPlants{keepUntaken: true}, RequestWindow+10); took < 5*sec {
		t.Errorf("planted, the flush took %d ms", took/1000)
	}
}

// besideResent has a write sent twice hold its PG's window while waits others, each refused as untaken at every try, wait for
// room, and gives how many writes made one by one meanwhile went out, of 200 over some 10 minutes.
func besideResent(t *testing.T, plant clientPlants, waits int) (went int) {
	h := newPlantedTClient(t, rtable(2, 2), plant)
	h.write(1, offIn(0), []byte("resent"))
	h.updates()
	h.at(h.ctx.Now + ClientResendAfter)
	if _, as := h.updates(); len(as) != 1 {
		t.Fatalf("%d sends of the write with no answer", len(as))
	}
	for i := range waits {
		h.write(uint64(10+i), offIn(0)+uint64(i+1)*core.BlockSize, []byte("w"))
	}
	refuse := func(us []Update, as []core.Action) (other bool) {
		for i, a := range as {
			switch us[i].Off {
			case 0:
			case uint32(waits+1) * core.BlockSize:
				other = true
				h.answer(a, Response{Kind: KindReply, Version: MakeVersion(1, 1)})
			default:
				h.answer(a, Response{Kind: KindReply, Status: StatusUntaken, Epoch: h.c.Epoch(), Interval: 1})
			}
		}
		return other
	}
	for i := range uint64(200) {
		refuse(h.updates())
		h.write(1_000_000+i, offIn(0)+uint64(waits+1)*core.BlockSize, []byte("f"))
		if refuse(h.updates()) {
			went++
		}
		h.at(h.ctx.Now + ClientRetryMax)
	}
	return went
}

// #557: a write sent more than once holds its PG's window, and writes that wait for room beside it use none of it up, however
// often they go again: the PG's other writes, a flush among them, go on.
func TestTriesOfWaitingWritesUseUpNoWindow(t *testing.T) {
	const waits = 200
	if went := besideResent(t, clientPlants{}, waits); went != 200 {
		t.Errorf("%d of 200 writes went out beside %d that wait for room", went, waits)
	}
	if went := besideResent(t, clientPlants{renewAtOnce: true}, waits); went == 200 {
		t.Error("planted, every write went out: the run shows nothing")
	}
}
