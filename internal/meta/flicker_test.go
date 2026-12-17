package meta

import (
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Ages count on from when the leader's host saw the record: a disk 9 minutes down under a leader that changes every 50 s is 9
// minutes down, so its refill starts on time.
func TestADownDisksAgeCountsAcrossLeaders(t *testing.T) {
	r, in := poolRun(t)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settle(in)
	down := r.now
	for range 10 {
		for range 50 {
			r.run(sec, 0)
			r.settle(in)
		}
		at := r.ctl.recordAt
		r.failover()
		r.ctl.recordAt = at
		r.hearAll(0)
		r.settle(in)
	}
	if _, since := r.ctl.det.Mark(1); since > down+10*sec {
		t.Fatalf("the disk counts as down for %d s, it has been for %d s", (r.now-since)/sec, (r.now-down)/sec)
	}
}

// A detector restarted while a disk's down record is held for its last PG starts the disk down,
// so no later table marks the dead disk up again in a PG an earlier table marked it down in.
func TestADetectorRestartMidSequenceKeepsAHeldDiskDown(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	live := func() (n int) {
		for _, pt := range r.ctl.Table().Pools {
			for _, e := range pt.PGs {
				if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == 1 && m.Mark != chunkstore.MarkDown }) {
					n++
				}
			}
		}
		return n
	}
	r.fail(1)
	if !r.settle(in) {
		t.Fatal("no table after disk 1 failed")
	}
	if !r.disk(1).Up || live() == 0 {
		t.Fatalf("the first table was not cut: disk 1 up %v, live in %d PGs", r.disk(1).Up, live())
	}
	r.ctl.det = nil
	for prev := live(); prev > 0; {
		if !r.settle(in) {
			t.Fatalf("stopped with disk 1 live in %d PGs", prev)
		}
		if n := live(); n > prev {
			t.Fatalf("after the restart disk 1 went from live in %d PGs to %d", prev, n)
		} else {
			prev = n
		}
	}
	if r.disk(1).Up {
		t.Fatal("disk 1 still up in the record once no PG names it live")
	}
	r.beat(0, 0, false)
	if r.settle(in); r.disk(1).Up || len(r.disk(1).Flickers) != 0 {
		t.Fatalf("at its first normal heartbeat the disk is %+v, want it held and no flicker counted", r.disk(1))
	}
}

// Each disk of a healthy cluster stalls once, and the leader changes at that stall and every 30 s besides, and the record for
// other reasons between: every disk is out for slow_disk_window from its mark, and the heartbeat after it.
func TestADiskStalledOnceIsOutAMinuteAcrossLeaders(t *testing.T) {
	r, in := poolRun(t)
	change := func() {
		at := r.ctl.recordAt
		r.failover()
		r.ctl.recordAt = at
		r.hearAll()
		r.settle(in)
	}
	for k := range uint32(5) {
		r.run(sec)
		r.beat(k, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		mark := r.now
		change()
		for i := 1; !r.disk(k + 1).Up; i++ {
			if r.now-mark > chunkstore.SlowDiskWindow+sec {
				t.Fatalf("disk %d is out %d s after its mark", k+1, (r.now-mark)/sec)
			}
			r.run(sec)
			r.settle(in)
			if i%20 == 10 {
				if err := r.ctl.Drain((k+1)%5+1, i%40 == 10); err != nil {
					t.Fatal(err)
				}
				r.settle(in)
			}
			if i%30 == 0 {
				change()
			}
		}
		if out := r.now - mark; out < chunkstore.SlowDiskWindow {
			t.Fatalf("disk %d is back %d s after its mark", k+1, out/sec)
		}
	}
}

// A build from before the disk record kept health wrote a down disk with no cause: a leader of this one takes it as silent, up at
// its first normal heartbeat. A build refuses a flag it does not know, as that one does the health flag: every voter applies the
// record unread, and none of that build leads the control plane over it.
func TestADiskRecordOfAnotherBuild(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.beat(0, 0, true)
	r.settle(in)
	put := func(b []byte) {
		r.token++
		r.c.txn(r.l, Txn{Ops: []Op{Put(diskKey(1), b)}}, r.token)
		r.c.heartbeat()
		if a := r.c.answer(r.l, r.token); a.Err != nil {
			t.Fatal(a.Err)
		}
		r.c.agree()
	}
	// Log 0x10, device 0xd0, node 0, no flag, down for 7 s, no class.
	old := append(bigEndian.AppendUint64(bigEndian.AppendUint64(nil, 0x10), 0xd0), 0, 0)
	put(append(binary.AppendUvarint(old, uint64(7*sec)), 0))
	r.failover()
	if d := r.disk(1); d.Up || d.Age != 7*sec || d.Cause != 0 {
		t.Fatalf("the older build's entry reads %+v", d)
	}
	r.hearAll()
	if r.settle(in); !r.disk(1).Up {
		t.Fatal("a disk an older build recorded down is not up at its first normal heartbeat")
	}
	e := appendDisk(nil, new(r.disk(1)))
	e[17] |= diskHealth << 1
	put(e)
	for i, n := range r.c.n {
		if _, err := NewControl(n.s.State(), n.s.Raft().Term()); !errors.Is(err, ErrMalformed) {
			t.Errorf("voter %d reads a flag it does not know: %v", i+1, err)
		}
	}
}

// decodeDisk refuses an entry no leader writes: health on a disk that is gone, a cause it does not know, more flickers than are kept.
func TestADiskEntryNoLeaderWritesIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		e    DiskEntry
		ok   bool
	}{
		{"the most health", DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1, Health: mostHealth}}, true},
		{"gone with health", DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1, Gone: true, Health: mostHealth}}, false},
		{"an unknown cause", DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1, Health: chunkstore.Health{Cause: chunkstore.DownSlow + 1}}}, false},
		{"too many flickers", DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1, Health: chunkstore.Health{Flickers: make([]core.Tick, chunkstore.MaxFlickers+1)}}}, false},
	} {
		if _, err := decodeDisk(1, appendDisk(nil, &c.e)); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
