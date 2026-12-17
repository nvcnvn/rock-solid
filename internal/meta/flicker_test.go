package meta

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// flick has node 0's disk stall once, alone, and settles what that commits.
func (r *ctlRun) flick(in *ControlInputs) {
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	r.run(sec)
	r.settle(in)
}

// A disk stalls alone 11 minutes apart, and the leader changes after each stall: the tenth takes it out of use, under the last
// leader as under one that never changed, with no commit past those that mark it down and up. disk undrain takes it back.
func TestFlickersCountAcrossLeaders(t *testing.T) {
	const apart = 11 * 60 * sec
	versions := map[bool]uint64{}
	for _, changes := range []bool{false, true} {
		r, in := poolRun(t)
		r.run(sec)
		r.settle(in)
		from := r.ctl.diskV
		for k := range chunkstore.DefaultFlickerLimit {
			if d := r.disk(1); d.Out || !d.Up {
				t.Fatalf("changes %v: after %d flickers the disk is %+v", changes, k, d)
			}
			at := r.ctl.recordAt
			r.run(apart - 2*sec)
			r.settle(in)
			if changes {
				r.failover()
				r.ctl.recordAt = at
				r.hearAll()
				r.settle(in)
			}
			r.flick(in)
		}
		d := r.disk(1)
		if !d.Out || d.Up || len(d.Flickers) != chunkstore.DefaultFlickerLimit {
			t.Fatalf("changes %v: after its last flicker the disk is %+v, want it out", changes, d)
		}
		if got, want := d.Flickers[0], core.Tick(chunkstore.DefaultFlickerLimit-1)*apart; got+20*sec < want || got > want+20*sec {
			t.Errorf("changes %v: the first flicker counts as %d s old, want about %d s", changes, got/sec, want/sec)
		}
		versions[changes] = r.ctl.diskV - from
		if err := r.ctl.Drain(1, false); err != nil {
			t.Fatal(err)
		}
		r.run(sec)
		r.settle(in)
		if d := r.disk(1); d.Out || !d.Up || len(d.Flickers) != 0 {
			t.Fatalf("changes %v: taken back, the disk is %+v", changes, d)
		}
	}
	if want := uint64(2*chunkstore.DefaultFlickerLimit - 1); versions[false] > want+1 || versions[true] > want+1 {
		t.Errorf("the disk record changed %v times, want each flicker's down and up and no more", versions)
	}
}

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

// newFlickerHost is a voter past its first AgeStep, leading over a node of four disks under a pool of limit; its func has the node
// heartbeat n times, disk 1's oldest I/O that old.
func newFlickerHost(t *testing.T, limit uint8) (*hostRun, func(oldest core.Tick, n int)) {
	r := newHostRun(t)
	r.lead()
	r.run(AgeStep + sec)
	nr := NodeReport{Node: 2, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20}, {Device: 2, Log: 0x78, Blocks: 1 << 20}, {Device: 3, Log: 0x79, Blocks: 1 << 20}, {Device: 4, Log: 0x7a, Blocks: 1 << 20}}}
	r.report(&nr)
	r.run(StepInterval * 3)
	s := spec(3, 8)
	s.FailureDomain, s.FlickerLimit = "disk", new(limit)
	r.admin(1, Admin{Op: AdminPool, Pool: 1, Spec: s})
	r.run(StepInterval * 5)
	beat := func(oldest core.Tick, n int) {
		for range n {
			r.report(&nr)
			r.activate(chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: 0x77, Oldest: oldest}, {Log: 0x78}, {Log: 0x79}, {Log: 0x7a}}})
			r.run(StepInterval)
		}
	}
	beat(0, 5)
	return r, beat
}

// An undrain forgets a disk's flickers before it answers, so the next leader counts none: a disk out of use is back, one in use
// stays, one down for a long stall waits out its minute. It says so in its answer and its audit entry, also when another
// leader's commit overtook its own. A dry run says the same and changes nothing.
func TestAnUndrainForgetsFlickers(t *testing.T) {
	for _, c := range []struct {
		name                  string
		limit                 uint8
		stall                 core.Tick
		drain, overtaken, out bool
		reread                bool
		up                    bool
		did                   string
	}{
		{"out", 1, chunkstore.MemberTimeoutAfter, false, false, true, false, true, "disk 1: taken back into use, flicker count reset from 1 to 0"},
		{"out, overtaken", 1, chunkstore.MemberTimeoutAfter, false, true, true, false, true, "disk 1: taken back into use, flicker count reset from 1 to 0"},
		{"below the limit", 3, chunkstore.MemberTimeoutAfter, false, false, false, false, true, "disk 1: flicker count reset from 1 to 0"},
		{"below the limit, overtaken", 3, chunkstore.MemberTimeoutAfter, false, true, false, false, true, "disk 1: flicker count reset from 1 to 0"},
		{"below the limit, draining", 3, chunkstore.MemberTimeoutAfter, true, false, false, false, true, "disk 1: no longer draining; flicker count reset from 1 to 0"},
		{"down on a hold", 3, chunkstore.NodeDownAfter, false, false, false, false, false, "disk 1: flicker count reset from 1 to 0"},
		{"nothing to do", 3, 0, false, false, false, false, true, "disk 1: nothing left to do: it is not draining, not out of use, and its flicker count is 0"},
		{"as the leader rereads its state", 3, chunkstore.MemberTimeoutAfter, false, false, false, true, true, "disk 1: flicker count reset from 1 to 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, beat := newFlickerHost(t, c.limit)
			r.failing = c.overtaken
			disk := func() DiskEntry { return r.h.Control().Disks()[0] }
			if c.drain {
				r.admin(3, Admin{Op: AdminDrain, Disk: 1})
				beat(0, 2)
			}
			if c.stall != 0 {
				beat(c.stall, 1)
			}
			marked := r.now
			beat(0, 5)
			r.answers()
			if d, n := disk(), r.h.Control().Detector().Flicker(1, r.now).Count; d.Out != c.out || d.Up != (c.up && !c.out) || (n == 1) != (c.stall != 0) || d.Drain != c.drain {
				t.Fatalf("before the undrain the disk is %+v with %d flickers", d, n)
			}
			entries := r.h.Control().AuditNext()
			was := r.h.Control().Detector().Flicker(1, r.now)
			r.admin(4, Admin{Op: AdminUndrain, Disk: 1, DryRun: true})
			if got := r.answers()[4]; len(got) != 1 || got[0].Did != c.did || r.h.Control().Detector().Flicker(1, r.now) != was {
				t.Fatalf("a dry run answered %+v, and the count is %+v after %+v", got, r.h.Control().Detector().Flicker(1, r.now), was)
			}
			if c.reread {
				r.h.Control().det = nil
			}
			r.admin(2, Admin{Op: AdminUndrain, Disk: 1, Audit: AuditInfo{At: 7, Command: "disk undrain"}})
			if c.overtaken {
				r.write(Put(ctlKey(CtlMembership, nil), bigEndian.AppendUint64(nil, 1<<20)))
			}
			var got []AdminAnswer
			for range 40 {
				r.run(StepInterval / 4)
				if got = r.answers()[2]; len(got) != 0 {
					break
				}
			}
			if len(got) != 1 || got[0].Refused != "" || got[0].Did != c.did {
				t.Fatalf("answered %+v, want %q", got, c.did)
			}
			if c.stall != 0 {
				if n := r.h.Control().AuditNext() - entries; n != 1 {
					t.Fatalf("%d audit entries", n)
				}
				if e, ok := r.h.Shard().State().Tree().Get(auditKey(entries)); !ok || !strings.Contains(string(e), c.did) {
					t.Fatalf("the audit entry is %q", e)
				}
			}
			r.h.ctl, r.h.term = nil, 0
			beat(0, 3)
			if n := r.h.Control().Detector().Flicker(1, r.now).Count; n != 0 || disk().Out || disk().Drain || disk().Up != c.up {
				t.Fatalf("the next leader counts %d flickers of %+v", n, disk())
			}
			for !c.up && r.now < marked+chunkstore.SlowDiskWindow+5*sec {
				if disk().Up && r.now < marked+chunkstore.SlowDiskWindow-sec {
					t.Fatalf("the hold of its long stall ended %d s after it", (r.now-marked)/sec)
				}
				beat(0, 1)
			}
			if !disk().Up {
				t.Fatalf("the disk is down after its hold: %+v", disk())
			}
		})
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

// A disk of a pool whose limit is 0 is never out, and past MaxFlickers flickers the record keeps the newest, which the next leader reads.
func TestTheRecordKeepsTheNewestFlickers(t *testing.T) {
	r, in := poolRun(t)
	if err := r.ctl.SetPool(1, chunkstore.PoolSpec{FlickerLimit: new(uint8(0))}, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	for range chunkstore.MaxFlickers + 3 {
		r.run(11 * 60 * sec)
		r.flick(in)
	}
	r.failover()
	if d := r.disk(1); d.Out || !d.Up || len(d.Flickers) != chunkstore.MaxFlickers || d.Flickers[len(d.Flickers)-1] > sec {
		t.Fatalf("after %d flickers the next leader reads %+v", chunkstore.MaxFlickers+3, d)
	}
}

// A voter that becomes leader counts a disk's time down on from when it saw the record's last change, and takes an out disk back
// at an undrain that is the first thing it hears.
func TestAHostLeadingAnewCountsTheRecordsAge(t *testing.T) {
	r, beat := newFlickerHost(t, 1)
	beat(chunkstore.MemberTimeoutAfter, 1)
	down := r.now
	for r.now < down+40*sec {
		beat(0, 1)
	}
	anew := func() { r.h.ctl, r.h.term = nil, 0 }
	anew()
	beat(0, 2)
	if m, since := r.h.Control().Detector().Mark(1); m != chunkstore.MarkDown || since > down+2*sec {
		t.Fatalf("40 s after its mark a new leader has the disk %v since %d s ago", m, (r.now-since)/sec)
	}
	r.answers()
	anew()
	r.run(StepInterval)
	r.admin(2, Admin{Op: AdminUndrain, Disk: 1})
	beat(0, 5)
	if got := r.answers()[2]; len(got) != 1 || got[0].Refused != "" || !r.h.Control().Disks()[0].Up {
		t.Fatalf("an undrain to a new leader answered %+v, the disk %+v", got, r.h.Control().Disks()[0])
	}
}

// A disk taken out of use stays so past its window, under new leaders too, and undrain, whose words the audit entry keeps, does not
// then say that it reset its count from 0.
func TestAnUndrainPastTheWindowSaysWhatItDid(t *testing.T) {
	r, in := poolRun(t)
	for range chunkstore.DefaultFlickerLimit {
		r.run(11 * 60 * sec)
		r.settle(in)
		r.flick(in)
	}
	for range 3 {
		r.now += 12 * 3600 * sec
		at := r.ctl.recordAt
		r.failover()
		r.ctl.recordAt = at
		r.hearAll()
		r.settle(in)
		r.run(30 * sec)
		r.settle(in)
	}
	if d := r.disk(1); !d.Out || d.Up {
		t.Fatalf("36 hours after it was taken out the disk is %+v", d)
	}
	// Its entry is written each minute, so a voter that just restarted knows since when too.
	r.failover()
	r.hearAll()
	r.settle(in)
	if st := r.ctl.det.Flicker(1, r.now); st.Count != chunkstore.DefaultFlickerLimit || r.now-st.OutSince < 36*3600*sec || r.now-st.OutSince > 37*3600*sec {
		t.Errorf("36 hours after it was taken out the disk is %+v at %d", st, r.now)
	}
	if did, _ := r.ctl.undrainDoes(1); !strings.Contains(did, "taken back into use") || strings.Contains(did, "from 0 to 0") {
		t.Errorf("undrain says %q", did)
	}
}

// Nine flickers in two hours, three quiet days, then every voter restarts, as a rollout of the control plane makes them, and the
// disk flickers once: the old ones are out of the window.
func TestAVoterRolloutKeepsOldFlickersOld(t *testing.T) {
	r, in := poolRun(t)
	for range chunkstore.DefaultFlickerLimit - 1 {
		r.run(11 * 60 * sec)
		r.settle(in)
		r.flick(in)
	}
	r.now += 72 * 3600 * sec
	r.run(5 * sec)
	r.settle(in)
	// The next leader's host saw the record only now: recordAt is unset.
	r.failover()
	r.hearAll()
	r.settle(in)
	r.flick(in)
	if d := r.disk(1); d.Out {
		ages := []core.Tick{}
		for _, f := range d.Flickers {
			ages = append(ages, f/(3600*sec))
		}
		t.Errorf("one flicker in three days took the disk out, the flickers' ages reading %v h", ages)
	}
}

// A voter counts the flickers of a record that changes while it runs, under each Control it starts, and takes those of one it reads
// as it restarts, or within AgeStep after, while it may be catching up, for old: it cannot tell since when they stood.
func TestAVoterCountsTheFlickersItSawRecorded(t *testing.T) {
	for _, c := range []struct {
		name    string
		restart bool
		wait    core.Tick
		want    int
		again   bool
	}{{"runs on", false, 0, 1, false}, {"restarted", true, 0, 0, false}, {"restarted long ago", true, AgeStep, 1, false}, {"restarted, and one more", true, 0, 1, true}} {
		t.Run(c.name, func(t *testing.T) {
			r, beat := newFlickerHost(t, 3)
			beat(chunkstore.MemberTimeoutAfter, 1)
			beat(0, 5)
			count := func() int { return r.h.Control().Detector().Flicker(1, r.now).Count }
			if count() != 1 {
				t.Fatalf("%d flickers after one", count())
			}
			if c.restart {
				r.restart(0)
				r.lead()
				beat(0, 2)
				if count() != 0 {
					t.Fatalf("just restarted it counts %d flickers", count())
				}
			}
			if c.again {
				for r.now%(2*chunkstore.SlowDiskWindow) != 0 {
					beat(0, 1)
				}
				beat(chunkstore.MemberTimeoutAfter, 1)
				beat(0, 5)
				r.h.Control().det = nil
				beat(0, 1)
				if count() != 1 {
					t.Errorf("after one flicker under it, its detector restarted, it counts %d", count())
				}
				return
			}
			for end := r.now + c.wait; r.now < end; {
				beat(0, 1)
			}
			v := r.h.Control().diskV
			r.write(Put(ctlKey(CtlMembership, nil), bigEndian.AppendUint64(nil, v+1)))
			r.run(StepInterval)
			r.h.ctl, r.h.term = nil, 0
			beat(0, 2)
			if count() != c.want {
				t.Errorf("it counts %d flickers, want %d", count(), c.want)
			}
		})
	}
}

// A disk back by an undrain that reaches its limit again before the undrain commits is out of use: the undrain is refused, and leaves
// no audit entry.
func TestAnUndrainOfADiskOutAgainIsRefused(t *testing.T) {
	r, beat := newFlickerHost(t, 1)
	beat(chunkstore.MemberTimeoutAfter, 1)
	beat(0, 5)
	r.answers()
	entries := r.h.Control().AuditNext()
	r.admin(2, Admin{Op: AdminUndrain, Disk: 1, Audit: AuditInfo{At: 7, Command: "disk undrain"}})
	for _, oldest := range []core.Tick{0, chunkstore.MemberTimeoutAfter, 0} {
		r.activate(chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: 0x77, Oldest: oldest}, {Log: 0x78}, {Log: 0x79}, {Log: 0x7a}}})
	}
	beat(0, 5)
	if d := r.h.Control().Disks()[0]; !d.Out {
		t.Fatalf("the disk is %+v, want it out again", d)
	}
	if got := r.answers()[2]; len(got) != 1 || !strings.Contains(got[0].Refused, "again before this committed") || got[0].Did != "" {
		t.Errorf("answered %+v, want a refusal", got)
	}
	if n := r.h.Control().AuditNext(); n != entries {
		t.Errorf("%d audit entries of a refused undrain", n-entries)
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
