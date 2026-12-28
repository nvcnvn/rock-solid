package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// #503: with two copies, a storage node that dies stops the PGs with a disk of its. A program's write and another's read of
// such a PG wait. The mount's other files go on as before, past the 4,096 request IDs that the write held back once: a
// write, its fsync, a read, a close and an open of each take their usual time. Once the node is back, what waited ends.
func TestAStoppedPGHoldsUpNoOtherFile(t *testing.T) {
	defer func(was runDisk) { wbDisk = was }(wbDisk)
	wbDisk.replicas = 2
	w := newWbRun(t, 1)
	const sick, sickRead, busy, well = 0, 1, 2, 3
	w.openFiles(t, 4)
	begin := func(i int, f func(p *sim.Process)) *sim.Process {
		f(w.procs[i].p)
		w.drain()
		return w.procs[i].p
	}
	run := func(i int, what string, f func(p *sim.Process)) core.Tick {
		t.Helper()
		from := w.s.Time()
		p := begin(i, f)
		if !w.until(5*Interval, func() bool { return !p.Busy() }) || p.Errno != 0 {
			t.Fatalf("at %d the %s of file %d: busy %v, errno %d, after %d ms", w.s.Time(), what, i, p.Busy(), p.Errno, (w.s.Time()-from)/1000)
		}
		return w.s.Time() - from
	}
	const down = firstStore + 2
	var stopped []bool
	w.onCtl(func(_ *core.Context, c *meta.Control) {
		var its []uint32
		for _, d := range c.Disks() {
			if d.Node == down {
				its = append(its, d.ID)
			}
		}
		for _, e := range c.Table().Pools[0].PGs {
			stopped = append(stopped, slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return slices.Contains(its, m.Disk) }))
		}
	})
	// at is the offset of the first of file i's chunks from from on whose PG stops, or does not, and the next one's with it.
	at := func(i int, stops bool) int64 {
		in := func(idx uint32) bool {
			return stopped[core.PGIndexOf(core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: idx}.Hash(), uint32(len(stopped)))] == stops
		}
		for idx := range uint32(1000) {
			if in(idx) && in(idx+1) {
				return int64(idx) * core.ChunkSize
			}
		}
		t.Fatalf("file %d has no two chunks beside each other with PGs that stop: %v", i, stops)
		return 0
	}
	// A write across two chunks is never buffered.
	const across = core.ChunkSize - core.BlockSize
	bad, badRead, good, fine := at(sick, true), at(sickRead, true), at(busy, false), at(well, false)
	run(sickRead, "write", func(p *sim.Process) { p.Write(badRead, wbWords(1, badRead, core.BlockSize)) })
	run(sickRead, "fsync", (*sim.Process).Fsync)
	calls := func() (took core.Tick) {
		for i := range int64(10) {
			took = max(took,
				run(well, "write", func(p *sim.Process) { p.Write(fine+i*core.BlockSize, wbWords(1, fine, core.BlockSize)) }),
				run(well, "fsync", (*sim.Process).Fsync),
				run(well, "read", func(p *sim.Process) { p.Read(fine, core.BlockSize) }),
				run(well, "write before its close", func(p *sim.Process) { p.Write(fine+i*core.BlockSize, wbWords(2, fine, core.BlockSize)) }),
				run(well, "close", (*sim.Process).Close),
				run(well, "open", func(p *sim.Process) { p.Open(string(fileName(well)), 2) }))
		}
		return took
	}
	overwrite := func() {
		run(busy, "overwrite", func(p *sim.Process) { p.Write(good+across, wbWords(1, good+across, 2*core.BlockSize)) })
	}
	overwrite()
	usual := calls()
	w.s.CrashFor(down, 40*Interval)
	marked := func() (ok bool) {
		w.onCtl(func(_ *core.Context, c *meta.Control) {
			ok = true
			for i, e := range c.Table().Pools[0].PGs {
				ok = ok && (!stopped[i] || slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Mark != chunkstore.MarkUp }))
			}
		})
		return ok
	}
	if !w.until(20*Interval, marked) {
		t.Fatal("the PGs of the dead node's disks are not marked")
	}
	stuck := []*sim.Process{
		begin(sick, func(p *sim.Process) { p.Write(bad+across, wbWords(3, bad+across, 2*core.BlockSize)) }),
		begin(sickRead, func(p *sim.Process) { p.Read(badRead, core.BlockSize) }),
	}
	for range chunkstore.RequestWindow/2 + 50 {
		overwrite()
	}
	took := calls()
	t.Logf("a call took %d ms at most before a PG stopped and %d beside", usual/1000, took/1000)
	for _, p := range stuck {
		if !p.Busy() {
			t.Error("a call on the stopped PG ended: the run shows nothing")
		}
	}
	if took > usual+Interval/10 {
		t.Errorf("a call on a healthy file took %d ms beside a stopped PG, %d at most before", took/1000, usual/1000)
	}
	if !w.until(80*Interval, func() bool { return !stuck[0].Busy() && !stuck[1].Busy() }) || stuck[0].Errno != 0 || stuck[1].Errno != 0 {
		t.Errorf("with the node back the write: busy %v, errno %d; the read: busy %v, errno %d", stuck[0].Busy(), stuck[0].Errno, stuck[1].Busy(), stuck[1].Errno)
	}
}
