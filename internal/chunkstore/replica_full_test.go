package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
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
		for end := d.s.Time() + 2*sec; !st.Full() && d.cl.replies[w].Kind == 0 && d.s.Time() < end; {
			d.run(10_000)
		}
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
	return d.heldWrites(nil)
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

// Seed 872 of TestTheProtocolFuzzerKeepsTheChunkServersInvariants: PG 0's primary is on a small
// disk under admission, its cleaner copying the live blocks of victims that hot overwrites left
// beside cold ones, until its bucket holds a write back or it fills; then another member's node
// restarts. The new interval activates and takes a write: the cleaner's jobs come back from their
// worker, so admission ends its hold and peering finds no write left unresolved.
func TestAPGPeersAgainBesideASmallMemberUnderAdmission(t *testing.T) {
	t.Parallel()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	d := newDClusterOnDisks(t, 1, set, false, faultConfig(smallMember), small, geo)
	d.faulty[fullDisk] = true
	d.run(3 * sec)
	st := d.reps[d.node(fullDisk)].Store()
	for i := 0; st.Admitting() && !st.Full(); i++ {
		if i == 8*smallDiskSegments*smallSegmentBlocks/fullWriteBlocks {
			t.Fatalf("disk %d neither held a write back nor filled after %d writes", fullDisk, i)
		}
		w := i % (2 * fullWrites)
		if i%20 == 0 {
			w = 2*fullWrites + i/20
		}
		d.write(pg0, fullChunk(w), uint32(w%fullWrites)*fullWriteBlocks*core.BlockSize, fill(fullWriteBlocks*core.BlockSize, byte(i)))
		d.run(20_000)
	}
	other := (d.node(fullDisk) + 1) % len(d.reps)
	d.faulty[d.ids[other]] = true
	d.s.Reboot(uint32(other))
	d.run(10 * sec)
	if err := d.inactive(); err != nil {
		t.Fatal(err)
	}
	w := d.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 1))
	if !d.answered(w, 2*sec) || d.reply(w).Status != StatusOK {
		t.Fatalf("a write after node %d restarted: %+v", other, d.cl.replies[w])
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

// nextInterval starts PG 0's interval iv and runs the cluster until it is active, its leader recording it.
func (d *dcluster) nextInterval(iv uint32) {
	d.publish(d.next(func(t *Table) { setInterval(t, pg0, iv) }), false)
	for !d.pgActive(&d.table.Pools[0], 0) {
		d.run(100_000)
	}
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
		d.nextInterval(e.Interval + 1)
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
			editFullReads(d, c.edit)
			r, _ := readFullChunk(t, d, i, nil)
			if !d.answered(r, 2*sec) || d.reply(r).Status != StatusUnfound {
				t.Fatalf("a read of the chunk whose full source answered %s: %+v, want unfound", c.name, d.cl.replies[r])
			}
		})
	}
}

// editFullReads has edit change each read reply fullDisk's node sends with data, dropping the data of one it turns
// into a failure.
func editFullReads(d *dcluster, edit func(rp *Response)) {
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
			if edit(&rp); rp.Status != StatusOK {
				pool.Free(a.Msg.Buf)
				a.Msg.Buf = core.NoBuf
			}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendResponse(nil, &rp)))
		}
	}
}

// A member down for a full log that refuses a recovery read from a table older than the primary's, in the same
// interval, lags rather than lost its log: the primary reads it again at the next retry, and the chunk whose one clean
// copy it holds reads back rather than turning unfound.
func TestAFullSourceLaggingATableIsReadAgain(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	lagged := false
	editFullReads(d, func(rp *Response) {
		if !lagged {
			_, e := d.table.entry(pg0)
			rp.Status, rp.Version, rp.Epoch, rp.Interval, lagged = StatusRefused, 0, d.table.Epoch-1, e.Interval, true
		}
	})
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 3*sec) || !lagged || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read of the chunk whose full source refused once from an older table: %+v, refused %v, want bytes %d", d.cl.replies[r], lagged, want)
	}
}

// #220: a member down for a full log that the decision counted as the one source of the kept version stays its source
// while it restarts, though no acknowledgment of that version is known: the decision took its reply, saying full and
// holding the version clean, and the restart ends the interval only once the member asks for a new one. The source check
// starts once the writes are answered, so it knows of no acknowledgment, as for a version no client heard. The crash
// lands none of its unflushed writes and the member still serves the version once replayed (#229): its reply waited for
// every write of the PG to resolve, and its index holds only durable versions.
func TestAFullSourceRestartingStaysTheSourceOfAVersionNoClientHeard(t *testing.T) {
	t.Parallel()
	d := decidedWithFullSource(t)
	full := uint32(d.node(fullDisk))
	d.s.Crash(full, func(int, int, core.LBA) bool { return false })
	d.run(3 * sec)
	if d.found != nil || !d.reps[full].Store().Serving() {
		t.Fatalf("the full source restarting: %v, serving %v", d.found, d.reps[full].Store().Serving())
	}
}

// #229: a member down for a full log that the decision counted as a source, formatted again under a new disk ID, has
// lost every version it held: its refusal of the primary's next recovery read takes it out, and each chunk it was the
// one source of turns unfound within the source check's bound.
func TestAFullSourceFormattedAgainLeavesItsChunksUnfound(t *testing.T) {
	t.Parallel()
	d := decidedWithFullSource(t)
	n := d.node(fullDisk)
	d.logs[n], d.reformat[n] = 0xf0f0, true
	d.onFormat = func(int) uint32 { return 9 }
	d.s.CrashRandom(uint32(n))
	for _, r := range d.reps {
		r.plant.noRecovery = false
	}
	d.run(fullGoneBound + sec)
	if got, _ := d.reps[d.primary(pg0)].Unfound(pg0); d.found != nil || got == 0 {
		t.Fatalf("the full source formatted again: %v, %d chunks unfound", d.found, got)
	}
}

// bug229 review: a full source formatted again while cut off from its primary cannot refuse the primary's reads until the
// cut heals, so its chunks turn unfound only then; the source check must not call the primary wrong meanwhile.
func TestAFullSourceFormattedAgainBehindACutLeavesItsChunksUnfoundOnceHealed(t *testing.T) {
	t.Parallel()
	d := decidedWithFullSource(t)
	p, n := uint32(d.primary(pg0)), d.node(fullDisk)
	d.s.Partition(p, uint32(n), false)
	d.logs[n], d.reformat[n] = 0xf0f0, true
	d.onFormat = func(int) uint32 { return 9 }
	d.s.CrashRandom(uint32(n))
	for _, r := range d.reps {
		r.plant.noRecovery = false
	}
	d.run(2 * fullGoneBound)
	d.s.Heal(p, uint32(n))
	d.run(fullGoneBound + sec)
	if got, _ := d.reps[d.primary(pg0)].Unfound(pg0); d.found != nil || got == 0 {
		t.Fatalf("the full source formatted again behind a cut: %v, %d chunks unfound", d.found, got)
	}
}

// Peering decides without a down member, so the full disk's answer may come after the decision, which then calls the
// chunk whose one clean copy it holds unfound. The primary's next retry reads it there: the chunk is found again within a
// second, with nothing asked of an operator, and reads the newest acknowledged write.
func TestAFullSourceHeardAfterTheDecisionIsFoundAtTheNextRetry(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	_, e := d.table.entry(pg0)
	next, ch := d.node(e.Members[1].Disk), fullChunk(i-1)
	d.s.Queue(uint32(d.node(fullDisk)), uint32(next), 200_000)
	unfound := func() bool {
		j := d.reps[next].lead(pg0)
		return j >= 0 && d.reps[next].leads[j].active && d.reps[next].leads[j].isUnfound(ch)
	}
	for end := d.s.Time() + 6*sec; !unfound(); d.run(1_000) {
		if d.s.Time() > end {
			t.Fatal("the decision never called the full disk's chunk unfound")
		}
	}
	d.s.Queue(uint32(d.node(fullDisk)), uint32(next), 0)
	from := d.s.Time()
	for unfound() && d.s.Time() < from+6*sec {
		d.run(1_000)
	}
	took := d.s.Time() - from
	t.Logf("unfound for %d µs", took)
	if took > RetryAfter+100_000 {
		t.Errorf("the chunk stayed unfound for %d µs", took)
	}
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read of the chunk found again: %+v, want bytes %d", d.cl.replies[r], want)
	}
}

// decidedWithFullSource runs fullMember until PG 0 activated without fullDisk, recovery off, its decision counting
// fullDisk the source of some chunk, and the source check on: at the first seed whose last writes left it a chunk's one clean copy.
func decidedWithFullSource(t *testing.T) (d *dcluster) {
	t.Helper()
	seeds.Find(t, 1, 20, "a chunk whose one source is the full disk", func(seed uint64) (ok bool) {
		d, ok = decideWithFullSource(t, seed)
		return ok
	})
	return d
}

func decideWithFullSource(t *testing.T, seed uint64) (*dcluster, bool) {
	t.Helper()
	d, _ := fullMember(t, seed, nil)
	watchEpochs(d.rcluster, nil)
	d.planted = true
	d.inv.Only(invHasSource)
	for _, r := range d.reps {
		r.plant.noRecovery = true
	}
	// Peering waits for no answer of a down member, so the other member's comes late enough to let the full disk's in.
	_, e := d.table.entry(pg0)
	last, next := uint32(d.node(e.Members[2].Disk)), uint32(d.node(e.Members[1].Disk))
	d.s.Queue(last, next, 200_000)
	for end := d.s.Time() + RetryAfter + 6*sec; d.activatedWithout() != nil; d.run(100_000) {
		if d.s.Time() > end {
			t.Fatalf("PG 0 never activated without disk %d", fullDisk)
		}
	}
	d.s.Queue(last, next, 0)
	_, e = d.table.entry(pg0)
	l := d.reps[d.primary(pg0)].leadIn(pg0, e.Interval)
	s := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == fullDisk })
	return d, slices.ContainsFunc(l.todo, func(c recoverChunk) bool { return c.full&(1<<s) != 0 })
}

// noFullFail breaks the run as neg-no-full-fail breaks PeeringSettles: the detector ignores full,
// and PG 0 neither activates nor takes a write while its full disk stays up. fullNoSource breaks it as
// neg-full-no-source breaks FoundRecovered: recovery reads nothing from the full disk, so the chunk
// whose one clean copy it holds stays listed and reads nothing. fullOnlyAtDecision breaks it as
// neg-full-only-at-decision does: a full member the decision did not reach is never read.
// activateWithoutFull breaks it as neg-activate-without-full breaks ReadsAcked: a dropped write is read.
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
	t.Run("fullOnlyAtDecision", func(t *testing.T) {
		t.Parallel()
		d, i := fullMember(t, 1, func(d *dcluster) { d.replicaPlants.fullOnlyAtDecision = true })
		cutFullMember(t, d)
		d.run(5 * sec)
		r, _ := readFullChunk(t, d, i, nil)
		if d.answered(r, 2*sec) && d.reply(r).Status == StatusOK {
			t.Fatalf("the chunk read with its full member never read: %+v", d.reply(r))
		}
	})
	t.Run("activateWithoutFull", func(t *testing.T) {
		t.Parallel()
		if dropped, later := droppedOnAFullDisk(t, true); dropped != 1 || later != 2 {
			t.Fatalf("the block reads %d once Y is dropped, then %d from the full disk; the bug reads 1, then Y's 2", dropped, later)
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

// cutFullMember cuts fullDisk's messages to the other nodes one way until PG 0 activated without
// it, then heals: its peering reply never reaches the new primary.
func cutFullMember(t *testing.T, d *dcluster) {
	t.Helper()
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
}

// A full disk whose peering reply never reaches the new primary, lost to a one-way cut it heals after
// activation, is still the recovery source of the chunk whose one clean copy it holds: the chunk the
// decision left unfound is read from it at the next retry, as the disk stays full and no new interval
// asks it again.
func TestAFullPrimarysChunkStaysReadableWhenItsReplyComesAfterActivation(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	cutFullMember(t, d)
	d.run(5 * sec)
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read after disk %d's late reply: %+v, want bytes %d", fullDisk, d.cl.replies[r], want)
	}
}

// A full member the decision did not reach whose recovery read answers missing, as one whose kept
// version a restart's replay gated does, leaves the chunk unfound and is read no more in the interval,
// rather than the chunk turning found and unfound at every retry.
func TestAFullMemberWhoseReadFailsIsNotReadAgain(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, nil)
	full, reads := d.node(fullDisk), 0
	d.onPass = func(n int, acts []core.Action) {
		for j := range acts {
			a := &acts[j]
			if n != full || a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindReadReply {
				continue
			}
			pool := d.s.Node(uint32(n)).Pool()
			var rp Response
			if a.Msg.Buf == core.NoBuf || DecodeResponse(a.Msg.Inline(), len(pool.Bytes(a.Msg.Buf)), &rp) != nil {
				continue
			}
			reads++
			rp.Status, rp.Version = StatusMissing, 0
			pool.Free(a.Msg.Buf)
			a.Msg.Buf = core.NoBuf
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendResponse(nil, &rp)))
		}
	}
	cutFullMember(t, d)
	d.run(2 * RetryAfter)
	first := reads
	d.run(5 * RetryAfter)
	r, _ := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusUnfound || first == 0 || reads != first {
		t.Fatalf("a read of the chunk whose full member answered missing: %+v, %d reads there and %d later, want unfound and none later", d.cl.replies[r], first, reads-first)
	}
}

// Full-disk runs the spec takes whole: a full primary marked down holds the one clean copy of a chunk,
// which its PG recovers from it, with recovery off until an interval after the one that activated
// without it, where its reply comes after the decision; at seed 8 with a recovery op of the chunk
// pending on the full disk; and with its messages cut until the PG activated without it, so that a
// recovery read finds the chunk the decision left unfound. The run with neither is the first
// interval of the next-interval run.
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
				d.nextInterval(e.Interval + 1)
				recover(true)
				d.run(3 * sec)
			}
		}},
		{"scripted-full-late", 1, func(d *dcluster) func() {
			f := uint32(d.node(fullDisk))
			for n := range d.reps {
				if uint32(n) != f {
					d.s.Partition(f, uint32(n), true)
				}
			}
			found := false
			d.onEvent = func(n int, _ *core.Event, done bool) {
				for _, r := range d.notes[n] {
					found = found || done && r.Name == trace.OutFullRead
				}
			}
			return func() {
				for n := range d.reps {
					d.s.Heal(f, uint32(n))
				}
				d.run(5 * sec)
				if !found {
					t.Fatal("no recovery read found a chunk the decision left unfound")
				}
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

// Four chunks unfound, disk 2's copies rotten and disk 1 down and cut off from the new primary: a
// down member that has not answered a read gets one at a time, so each retry sends it one read, not
// one a chunk.
func TestAnUnfoundChunksSilentDownMemberIsReadOnceARetry(t *testing.T) {
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[2].Mark = MarkDown
	c := newRCluster(t, tbl)
	for k := range uint32(4) {
		ch := chunkIn(pg0, 4, k)
		c.until(c.write(pg0, ch, 0, []byte{1}))
		x, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		if !ok || x.LBA == 0 {
			t.Fatal("disk 2 maps no block 0")
		}
		c.s.Node(1).Disk(0).FlipBit(x.BlockLBA(0), 4000, 1)
	}
	c.s.Partition(2, 0, false)
	reads := 0
	c.onPass = func(d int, acts []core.Action) {
		for j := range acts {
			if a := &acts[j]; d == 2 && a.Kind == core.ActNetSend && a.Peer == c.loops[0] && a.Msg.Len > 1 && Kind(a.Msg.Body[1]) == KindRecoverRead {
				reads++
			}
		}
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1, Mark: MarkDown}, {Disk: 2}}
	}), true)
	c.runFor(5 * RetryAfter)
	first := reads
	c.runFor(20 * RetryAfter)
	if n, _ := c.reps[2].Unfound(pg0); n != 4 || reads-first > 20 {
		t.Fatalf("%d chunks unfound, %d recovery reads sent to the silent down member in 20 retries, want 4 and at most 20", n, reads-first)
	}
}

// A full member cut off from the primary and from the tables while PG 0 activated
// without it refuses the first recovery read, its table one interval behind; once it has the table it
// serves the chunk whose one clean copy it holds, at the next retry.
func TestAFullMemberWhoseTableLagsServesOnceItHasTheTable(t *testing.T) {
	t.Parallel()
	seeds.Find(t, 1, 20, "a recovery read of the full member while its table lags", func(seed uint64) bool { return laggingFullMember(t, seed) })
}

func laggingFullMember(t *testing.T, seed uint64) bool {
	d, i := fullMember(t, seed, nil)
	full, refused := d.node(fullDisk), 0
	d.onPass = func(n int, acts []core.Action) {
		for j := range acts {
			a := &acts[j]
			if n != full || a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindReadReply {
				continue
			}
			var rp Response
			if DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Status == StatusRefused {
				refused++
			}
		}
	}
	d.cut = map[int]bool{full: true}
	cutFullMember(t, d)
	d.run(2 * RetryAfter)
	if refused == 0 {
		return false
	}
	delete(d.cut, full)
	tbl := d.table
	d.call(full, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, tbl, out) })
	d.run(3 * RetryAfter)
	r, want := readFullChunk(t, d, i, nil)
	if !d.answered(r, 2*sec) || d.reply(r).Status != StatusOK || d.cl.data[r][0] != want {
		t.Fatalf("a read after the full member, refusing once, got the table: %+v, want bytes %d", d.cl.replies[r], want)
	}
	return true
}

// Four chunks unfound, disk 2's copies rotten and disk 1 down; disk 1's node is
// formatted again and comes back as disk 4, which refuses the recovery read for disk 1: the primary
// takes disk 1 out for the interval and reads it no more, the chunks left unfound.
func TestAReformattedDownMemberRefusesOnceAndIsReadNoMore(t *testing.T) {
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[2].Mark = MarkDown
	c := newRCluster(t, tbl)
	for k := range uint32(4) {
		ch := chunkIn(pg0, 4, k)
		c.until(c.write(pg0, ch, 0, []byte{1}))
		x, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		if !ok || x.LBA == 0 {
			t.Fatal("disk 2 maps no block 0")
		}
		c.s.Node(1).Disk(0).FlipBit(x.BlockLBA(0), 4000, 1)
	}
	c.logs[0], c.reformat[0] = 0xf0f0, true
	c.onFormat = func(int) uint32 { return 4 }
	c.s.CrashRandom(0)
	c.s.Restart(0)
	for !c.s.Node(0).Up() && c.step() {
	}
	reads, refused := 0, 0
	c.onPass = func(d int, acts []core.Action) {
		for j := range acts {
			a := &acts[j]
			if a.Kind != core.ActNetSend || a.Msg.Len <= 1 {
				continue
			}
			if d == 2 && a.Peer == c.loops[0] && Kind(a.Msg.Body[1]) == KindRecoverRead {
				reads++
			}
			var rp Response
			if d == 0 && Kind(a.Msg.Body[1]) == KindReadReply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Status == StatusRefused {
				refused++
			}
		}
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1, Mark: MarkDown}, {Disk: 2}}
	}), true)
	c.runFor(5 * RetryAfter)
	first := reads
	c.runFor(10 * RetryAfter)
	if n, _ := c.reps[2].Unfound(pg0); n != 4 || refused == 0 || reads != first {
		t.Fatalf("%d chunks unfound, %d refusals, %d reads then %d more, want 4, some, none more", n, refused, first, reads-first)
	}
}

// A down member that answered peering, then stops its process while its kernel still acknowledges the
// connection, answers no recovery read and is never lost as a peer. Its read fails once it outlives
// recoverReadTimeout; from then the member is read once a retry, and its reads no longer hold the target,
// so another PG's chunks copy onto it at once.
func TestASilentConnectedDownMemberHoldsNoTarget(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[2].Mark = MarkDown
	_, e = tbl.entry(pg1)
	e.Members[1].Mark = MarkDown
	c := newRCluster(t, tbl)
	for k := range uint32(4) {
		ch := chunkIn(pg0, 4, k)
		c.until(c.write(pg0, ch, 0, []byte{1}))
		x, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		if !ok || x.LBA == 0 {
			t.Fatal("disk 2 maps no block 0")
		}
		c.s.Node(1).Disk(0).FlipBit(x.BlockLBA(0), 4000, 1)
		c.until(c.write(pg1, chunkIn(pg1, 4, k), 0, []byte{2}))
	}
	reads := 0
	c.onPass = func(d int, acts []core.Action) {
		for j := range acts {
			if a := &acts[j]; d == 2 && a.Kind == core.ActNetSend && a.Peer == c.loops[0] && a.Msg.Len > 1 && Kind(a.Msg.Body[1]) == KindRecoverRead {
				reads++
			}
		}
	}
	c.drop = func(d int, a *core.Action) bool {
		if d != 0 || a.Kind != core.ActNetSend || a.Peer != c.loops[2] || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindReadReply {
			return false
		}
		if a.Msg.Buf != core.NoBuf {
			c.s.Node(0).Pool().Free(a.Msg.Buf)
		}
		return true
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1, Mark: MarkDown}, {Disk: 2}}
	}), true)
	c.runFor(5 * RetryAfter)
	if reads == 0 {
		t.Fatal("the primary never read the silent down member")
	}
	if out := c.reps[2].RecoveryReads(pg0, 2, nil); len(out) != 1 || out[0].Disk != 1 || out[0].Reads != 1 || out[0].Oldest.Boot == 0 || out[0].Oldest.Boot > c.s.Time()-RetryAfter {
		t.Fatalf("recovery reads out %+v at %d, want the silent disk 1's one, sent over a retry ago", out, c.s.Time())
	}
	c.runFor(15 * RetryAfter)
	if reads < 2 {
		t.Fatalf("%d recovery reads sent to the silent down member in 20 s, want a second once the first timed out", reads)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg1, 2)
		_, e := t.entry(pg1)
		e.Members = []Member{{Disk: 3}, {Disk: 2}, {Disk: 1}}
	}), true)
	c.runFor(2 * RetryAfter)
	for k := range uint32(4) {
		if x, ok := c.reps[2].Store().Index().Lookup(testPool, chunkIn(pg1, 4, k), 0); !ok || x.LBA == 0 {
			t.Fatalf("PG 1's chunk %d not copied onto disk 3 within 2 s while a read to the silent member was out", k)
		}
	}
	first := reads
	c.runFor(40 * RetryAfter)
	if n := reads - first; n < 2 || n > 40 {
		t.Fatalf("%d recovery reads sent to the silent down member in 40 retries, want at least 2 and at most 40", n)
	}
}

// With the PG's activation recorded, as a control plane records it within a round, nothing but the read to a silent
// down member keeps RetryTimer armed, and the read still times out and is sent again.
func TestASilentDownMembersReadTimesOutWithItsActivationRecorded(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	_, e := tbl.entry(pg0)
	e.Members[2].Mark = MarkDown
	c := newRCluster(t, tbl)
	for k := range uint32(4) {
		ch := chunkIn(pg0, 4, k)
		c.until(c.write(pg0, ch, 0, []byte{1}))
		x, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		if !ok || x.LBA == 0 {
			t.Fatal("disk 2 maps no block 0")
		}
		c.s.Node(1).Disk(0).FlipBit(x.BlockLBA(0), 4000, 1)
	}
	reads := 0
	c.onPass = func(d int, acts []core.Action) {
		for j := range acts {
			if a := &acts[j]; d == 2 && a.Kind == core.ActNetSend && a.Peer == c.loops[0] && a.Msg.Len > 1 && Kind(a.Msg.Body[1]) == KindRecoverRead {
				reads++
			}
		}
	}
	c.drop = func(d int, a *core.Action) bool {
		if d != 0 || a.Kind != core.ActNetSend || a.Peer != c.loops[2] || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindReadReply {
			return false
		}
		if a.Msg.Buf != core.NoBuf {
			c.s.Node(0).Pool().Free(a.Msg.Buf)
		}
		return true
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1, Mark: MarkDown}, {Disk: 2}}
	}), true)
	c.runFor(3 * RetryAfter)
	c.publish(c.next(func(*Table) {}), true)
	c.runFor(3 * RetryAfter)
	first := reads
	c.runFor(40 * RetryAfter)
	if first == 0 || reads-first < 2 {
		t.Fatalf("%d reads to the silent member before, %d in the 40 s after, want some and at least 2", first, reads-first)
	}
}

// droppedOnAFullDisk is PG 0 on disks 1, 2 and 3 at min_live 1, disk 2 on a small disk. X, a block of 1s, is acknowledged;
// other writes and the decisions of empty intervals fill disk 2's log but for two blocks. Y, the same block in 2s, takes them,
// and does not reach disk 3, cut off, so no client hears of it. The next interval drops Y, but disk 2 cannot log that. Unless
// the plant has it activate all the same, the one after does so without disk 2, marked down. Then disks 1 and 3 are down and
// disk 2 alone is up. It returns the block as read once Y is dropped, and at the end, 0 when no read is answered.
func droppedOnAFullDisk(t *testing.T, plant bool) (dropped, later byte) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	c := newRClusterOnDisks(t, tbl, sim.New(1, set), faultConfig(smallMember), geo, small, geo)
	c.storePlants.noAdmission = true
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
	plantAll(c, func(p *replicaPlants) { p.activateWithoutFull, p.gapVouches = plant, plant })
	x := c.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 1))
	c.until(x)
	c.settle()
	k := uint32(1)
	interval := func(marks ...Mark) {
		k++
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, k)
			_, e := t.entry(pg0)
			for i := range e.Members {
				e.Members[i].Mark = marks[i]
			}
		}), false)
		c.runFor(3 * RetryAfter)
	}
	for i, ok := fullWrites, true; ok; i++ {
		id := c.write(pg0, fullChunk(i), uint32(i%fullWrites)*fullWriteBlocks*core.BlockSize, fill(fullWriteBlocks*core.BlockSize, 3))
		c.runFor(20_000)
		rp, answered := c.cl.replies[id]
		ok = answered && rp.Status == StatusOK
	}
	full := c.reps[1].Store()
	room := func() uint32 { return full.Log().Lanes(nil)[0].RoomLeft }
	// Each interval's decision takes a block; Y takes two, its record's header and its block.
	for interval(MarkUp, MarkUp, MarkUp); room() > 2; interval(MarkUp, MarkUp, MarkUp) {
		if full.Full() {
			t.Fatalf("disk 2 is full with %d blocks left in its open segment", room())
		}
	}
	c.s.Partition(0, 2, false)
	c.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 2))
	c.runFor(20_000)
	if y := c.listed(1, fullChunk(0)); y.Whole <= c.reply(x).Version {
		t.Fatalf("disk 2 holds %+v: the shape needs it holding Y whole", y)
	}
	c.s.Heal(0, 2)
	block := func() byte {
		id := c.read(pg0, fullChunk(0), 0, core.BlockSize, c.primary(pg0))
		c.runFor(3 * RetryAfter)
		if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
			return 0
		}
		return c.cl.data[id][0]
	}
	interval(MarkUp, MarkUp, MarkUp)
	if !full.Full() {
		t.Fatalf("disk 2 has %d blocks left for the decision that drops Y", room())
	}
	if c.active() != plant {
		t.Fatalf("activateWithoutFull %v: the interval activated %v though disk 2 logged none of its decision", plant, c.active())
	}
	if !plant {
		interval(MarkUp, MarkDown, MarkUp)
	}
	dropped = block()
	interval(MarkDown, MarkUp, MarkDown)
	return dropped, block()
}

// A disk whose full log refused the decision that dropped a write returns to serve no read of it.
func TestAFullDiskThatLoggedNoDecisionServesNoDroppedWrite(t *testing.T) {
	t.Parallel()
	if dropped, later := droppedOnAFullDisk(t, false); dropped != 1 || later != 0 && later != 1 {
		t.Fatalf("the block reads %d once Y is dropped, then %d from the disk that was full; want 1, then 1 or no answer", dropped, later)
	}
}
