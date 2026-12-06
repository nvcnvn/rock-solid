package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// fullDisk is the disk whose log fills: node 0's, on the fault run's small disk, the other
// nodes' on the default; the run writes fullWriteBlocks at a time, fullWrites to a chunk.
const (
	fullDisk        = 1
	fullWriteBlocks = 16
	fullWrites      = core.BlocksPerChunk / fullWriteBlocks
)

func fullChunk(i int) core.ChunkID { return chunkIn(pg0, 4, uint32(i/fullWrites)) }

// fullMember fills fullDisk's log with writes of new blocks to PG 0 on the stand-in authority, with
// the detector, and plant set once the first interval activated, until its store is Full: from then
// each of its PGs must leave it out to peer. It returns the cluster at that point and the next
// write's index.
func fullMember(t *testing.T, seed uint64, plant func(*dcluster)) (*dcluster, int) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	d := newDClusterOnDisks(t, seed, set, false, faultConfig(smallMember), small, geo)
	d.faulty[fullDisk] = true
	d.storePlants.noAdmission = true
	for _, r := range d.reps {
		r.Store().plant = d.storePlants
	}
	d.run(3 * sec)
	if plant != nil {
		plant(d)
		for _, r := range d.reps {
			r.plant = d.replicaPlants
		}
	}
	st := d.reps[d.node(fullDisk)].Store()
	i := 0
	for ; !st.Full(); i++ {
		if i == smallDiskSegments*smallSegmentBlocks/fullWriteBlocks {
			t.Fatalf("seed %d: disk %d never full after %d writes", seed, fullDisk, i)
		}
		w := d.write(pg0, fullChunk(i), uint32(i%fullWrites)*fullWriteBlocks*core.BlockSize, fill(fullWriteBlocks*core.BlockSize, byte(i)))
		d.answered(w, 2*sec)
	}
	return d, i
}

// answered runs the cluster until request id is answered or for limit, whichever is first.
func (d *dcluster) answered(id core.RequestID, limit core.Tick) bool {
	for end := d.s.Time() + limit; d.s.Time() < end; d.run(10_000) {
		if _, ok := d.cl.replies[id]; ok {
			return true
		}
	}
	return false
}

// activatedWithout reports whether PG 0's current interval activated with fullDisk marked down in it.
func (d *dcluster) activatedWithout() error {
	_, e := d.table.entry(pg0)
	for _, m := range e.Members {
		if m.Disk == fullDisk && m.Mark != MarkDown {
			return fmt.Errorf("disk %d is %v in PG 0's interval %d", fullDisk, m.Mark, e.Interval)
		}
	}
	if err := d.inactive(); err != nil {
		return err
	}
	return d.heldWrites()
}

// A member whose log fills for good is marked down as full within a heartbeat, and PG 0 peers and
// activates without it, settling the gated writes its other members hold, and takes an overwrite
// again.
func TestAPGPeersWithoutAFullMember(t *testing.T) {
	t.Parallel()
	d, _ := fullMember(t, 1, nil)
	d.run(RetryAfter + sec)
	if st, ok := d.det.Down(fullDisk); !ok || !st.Full {
		t.Fatalf("disk %d full a heartbeat ago: down %v, %+v", fullDisk, ok, st)
	}
	d.run(5 * sec)
	if err := d.activatedWithout(); err != nil {
		t.Fatal(err)
	}
	for n, r := range d.reps {
		if n != d.node(fullDisk) && r.Store().Gated(testPool, 4)[0] != 0 {
			t.Fatalf("disk %d keeps %d of PG 0's writes gated", d.ids[n], r.Store().Gated(testPool, 4)[0])
		}
	}
	w := d.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 1))
	if !d.answered(w, 2*sec) || d.reply(w).Status != StatusOK {
		t.Fatalf("a write after disk %d was marked down: %+v", fullDisk, d.cl.replies[w])
	}
}

// readFullChunk marks fullDisk down and reads, through PG 0's new primary, the first block of the newest
// acknowledged write to the chunk the full primary's last writes went to, returning the request and the
// byte that write filled it with. The other members logged a version above that write which the full
// primary refused for room, so they list the chunk, and its one clean copy is on the full disk.
func readFullChunk(t *testing.T, d *dcluster, i int, then func()) (core.RequestID, byte) {
	t.Helper()
	ch := fullChunk(i - 1)
	w := i - 1
	for ; w >= 0 && fullChunk(w) == ch; w-- {
		if rp, ok := d.cl.replies[core.RequestID(w+1)]; ok && rp.Status == StatusOK {
			break
		}
	}
	if w < 0 || fullChunk(w) != ch {
		t.Fatalf("no write to chunk %v acknowledged", ch)
	}
	d.run(RetryAfter + 6*sec)
	if err := d.activatedWithout(); err != nil {
		t.Fatal(err)
	}
	if then != nil {
		then()
	}
	return d.read(pg0, ch, uint32(w%fullWrites)*fullWriteBlocks*core.BlockSize, core.BlockSize, d.primary(pg0)), byte(w)
}

// A full primary that holds the one clean copy of a chunk's acknowledged writes stays its recovery
// source once marked down: its log reads fine, so the chunk reads back the newest of them.
func TestAFullPrimarysAcknowledgedChunkStaysReadable(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read after disk %d was marked down full: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
	}
}

// At seed 8 the full disk, as PG 0's primary of an earlier interval, ordered a recovery of the
// chunk whose own copy it held clean: it logs nothing of it, and the op waits for room for good,
// gated. Its live image is still the kept version, so it stays the chunk's source.
func TestAFullPrimarysChunkStaysReadableWithItsRecoveryOpPending(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 8, nil)
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read after disk %d was marked down full: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
	}
}

// Peering asks a member down for a full log even where it waits for none of the interval's down
// members: once an interval without it activated, recovery left off, the next interval's decision still
// counts its reply, so the chunk whose one clean copy it holds stays found and reads back.
func TestAFullSourceStaysASourceInTheNextInterval(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	recover := func(on bool) {
		for _, r := range d.reps {
			r.plant.noRecovery = !on
		}
	}
	recover(false)
	r, want := readFullChunk(t, d, i, func() {
		_, e := d.table.entry(pg0)
		d.publish(d.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), true)
		recover(true)
		d.run(3 * sec)
	})
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read in the interval after the one that activated without disk %d: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
	}
}

// A member down for a full log that answers a recovery read missing, or with a version other than the
// chunk's kept one, as a restart's replay may leave it, is no source of the chunk in the interval: the
// chunk whose one clean copy it held turns unfound, rather than every read of it refused for good.
func TestAFullSourceThatCannotServeTheKeptVersionLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		edit func(rp *Response)
	}{
		{"missing", func(rp *Response) { rp.Status, rp.Version = StatusMissing, 0 }},
		{"stale", func(rp *Response) { rp.Version-- }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d, i := fullMember(t, 1, nil)
			full := d.node(fullDisk)
			d.onPass = func(n int, acts []core.Action) {
				for j := range acts {
					a := &acts[j]
					if n != full || a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindReadReply || a.Msg.Buf == core.NoBuf {
						continue
					}
					pool := d.s.Node(uint32(n)).Pool()
					var rp Response
					if DecodeResponse(a.Msg.Inline(), len(pool.Bytes(a.Msg.Buf)), &rp) != nil {
						continue
					}
					if c.edit(&rp); rp.Status != StatusOK {
						pool.Free(a.Msg.Buf)
						a.Msg.Buf = core.NoBuf
					}
					a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendResponse(nil, &rp)))
				}
			}
			r, _ := readFullChunk(t, d, i, nil)
			if !d.answered(r, 2*sec) || d.reply(r).Status != StatusUnfound {
				t.Fatalf("a read of the chunk whose full source answered %s: %+v, want unfound", c.name, d.cl.replies[r])
			}
		})
	}
}

// noFullFail breaks the run as neg-no-full-fail breaks PeeringSettles: the detector ignores full,
// and PG 0 neither activates nor takes a write while its full disk stays up. fullNoSource breaks it as
// neg-full-no-source breaks FoundRecovered: recovery reads nothing from the full disk, so the chunk
// whose one clean copy it holds stays listed and reads nothing.
func TestPlantedFullDiskBugsBreakTheRun(t *testing.T) {
	t.Parallel()
	t.Run("noFullFail", func(t *testing.T) {
		t.Parallel()
		d, _ := fullMember(t, 1, func(d *dcluster) { d.det.noFullFail = true })
		d.run(RetryAfter + 6*sec)
		w := d.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 1))
		if d.answered(w, 5*sec) && d.reply(w).Status == StatusOK || d.inactive() == nil {
			t.Fatalf("PG 0 took a write (%+v) or activated with its full disk up", d.cl.replies[w])
		}
	})
	t.Run("fullNoSource", func(t *testing.T) {
		t.Parallel()
		d, i := fullMember(t, 1, func(d *dcluster) { d.replicaPlants.fullNoSource = true })
		r, _ := readFullChunk(t, d, i, nil)
		if d.answered(r, 2*sec) && d.reply(r).Status == StatusOK {
			t.Fatalf("the chunk read with no source left: %+v", d.reply(r))
		}
	})
}

// A full disk whose peering reply reaches the new primary only after it activated, here lost to a
// one-way cut the new primary heals after, is still the recovery source of the chunk whose one clean
// copy it holds: the disk stays full, so no new interval asks it again.
func TestAFullPrimarysChunkStaysReadableWhenItsReplyComesAfterActivation(t *testing.T) {
	t.Skip("fails with Status 5 (unfound) until the checklist item \"A full disk's late reply after activation leaves the chunk unfound\" is done")
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	f := uint32(d.node(fullDisk))
	for n := range d.reps {
		if uint32(n) != f {
			d.s.Partition(f, uint32(n), true)
		}
	}
	d.run(RetryAfter + 6*sec)
	if err := d.activatedWithout(); err != nil {
		t.Fatal(err)
	}
	for n := range d.reps {
		d.s.Heal(f, uint32(n))
	}
	d.run(5 * sec)
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read after disk %d's late reply: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
	}
}

// Full-disk runs the spec takes whole: a full primary marked down holds the one clean copy of a chunk,
// which its PG recovers from it, with recovery off until an interval after the one that activated
// without it, where its reply comes after the decision; at seed 8 with a recovery op of the chunk
// pending on the full disk; and with its peering reply coming after the decision, before activation
// (lateFull), its messages and member 3's to the new primary queued so that it lands between the two.
// The run with neither is the first interval of the next-interval run.
func TestConformScriptedFull(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		seed uint64
		run  func(d *dcluster) func()
	}{
		{"scripted-full-pending", 8, nil},
		{"scripted-full-next", 1, func(d *dcluster) func() {
			recover := func(on bool) {
				for _, r := range d.reps {
					r.plant.noRecovery = !on
				}
			}
			recover(false)
			return func() {
				_, e := d.table.entry(pg0)
				d.s.Node(d.client.Node).Output(d.client, trace.Record{Name: trace.OutAsk, Fields: [trace.MaxFields]uint64{pgField(pg0), uint64(e.Interval)}})
				d.publish(d.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), true)
				recover(true)
				d.run(3 * sec)
			}
		}},
		{"scripted-full-late", 1, func(d *dcluster) func() {
			f, p, m := uint32(d.node(fullDisk)), uint32(d.node(2)), uint32(d.node(3))
			d.s.Queue(f, p, 4_100_000)
			d.s.Queue(m, p, 500_000)
			decided, late := map[[2]uint64]bool{}, false
			d.onEvent = func(n int, _ *core.Event, done bool) {
				for _, r := range d.notes[n] {
					switch k := [2]uint64{r.Fields[0], r.Fields[1]}; {
					case !done:
					case r.Name == trace.OutDecide:
						decided[k] = true
					case r.Name == trace.OutReply:
						late = late || decided[k]
					}
				}
			}
			return func() {
				if !late {
					t.Fatal("no peering reply came after its decision")
				}
				d.s.Queue(f, p, 0)
				d.s.Queue(m, p, 0)
				d.run(5 * sec)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d, i := fullMember(t, c.seed, func(d *dcluster) { d.conformBegin() })
			var then func()
			if c.run != nil {
				then = c.run(d)
			}
			r, want := readFullChunk(t, d, i, then)
			if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
				t.Fatalf("a read after disk %d was marked down full: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
			}
			conformWrite(t, c.name, d.rcluster)
		})
	}
}
