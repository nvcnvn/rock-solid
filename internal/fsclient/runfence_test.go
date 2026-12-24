package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Node A writes a file and closes it; node B opens it; the file is unlinked; the run fences B's session
// while its lease runs, and the owner closes B's open; a settle of another file starts the purger;
// B reads. B still serves, so it reads what A's close covers, and once B has its next session the
// file's purge ends.
func TestAFileReadUnderASessionFencedInItsLeaseKeepsItsBytes(t *testing.T) {
	r := stuckRunOf(newFSRun(t, 920000, plants{}), false)
	f, b := r.files[0], r.ds[nodeB]
	want := words(1, 0, 8192)
	r.call(nodeA, 0, func(p *sim.Process) { p.Open(f.name, 2) })
	r.call(nodeA, 0, func(p *sim.Process) { p.Write(0, want) })
	r.call(nodeA, 0, func(p *sim.Process) { p.Close() })
	r.call(nodeB, 0, func(p *sim.Process) { p.Open(f.name, 0) })
	r.call(nodeA, 0, func(p *sim.Process) { p.Unlink(f.name) })

	r.version++
	b.live, b.ownersFirst, b.takeAt = 0, true, r.s.Time()+chunkstore.ClientRetryAfter+takeLag
	r.until("the owner's close of B's open", func() bool { return r.purging(f.ino) })
	r.fsRun.purging = true
	r.later(chunkstore.ClientRetryAfter)
	if b.takeAt == 0 || b.left() == 0 {
		t.Fatal("node B serves no more before its read")
	}
	p := r.call(nodeB, 0, func(p *sim.Process) { p.Read(0, len(want)) })
	if !bytes.Equal(p.Data, want) {
		t.Errorf("node B, serving under its lease, read %d bytes that are not the %d node A closed", len(p.Data), len(want))
	}
	r.until("the purge", func() bool { return !r.purging(f.ino) })
}

// Node B's daemon takes a new session, and no table shows the old one gone yet, so it holds four
// opens; its lease runs out with nothing to wake it; the table comes. The opens end within a
// heartbeat of the lease, as a node's timers renew it.
func TestAnIdleDaemonAnswersWhatItHeldOnceItsLeaseRanOut(t *testing.T) {
	r := stuckRunOf(newFSRun(t, 920000, plants{}), false)
	d := r.ds[nodeB]
	r.version++
	r.tableAt = r.s.Time() + 2*runLease
	r.take(d)
	var ps []*sim.Process
	for i := range 4 {
		ps = append(ps, r.start(nodeB, i, func(p *sim.Process) { p.Open(r.files[i%2].name, 0) }))
	}
	held := func() (n int) {
		for _, p := range ps {
			if p.Busy() {
				n++
			}
		}
		return n
	}
	r.later(2*runLease - core.Tick(1))
	if held() != len(ps) {
		t.Fatalf("%d opens wait for the table, want %d", held(), len(ps))
	}
	r.later(daemonLease.Heartbeat + liveWait)
	if n := held(); n != 0 {
		t.Errorf("%d opens still wait %d after the table came", n, daemonLease.Heartbeat+liveWait)
	}
	for _, p := range ps {
		if !p.Busy() && p.Errno != 0 {
			t.Errorf("an open failed with errno %d", p.Errno)
		}
	}
}
