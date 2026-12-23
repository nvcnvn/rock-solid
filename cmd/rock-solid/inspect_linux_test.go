package main

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A disk its daemon holds is refused, and the inspect reads nothing of it. Only a file device is
// tried: a block device's O_EXCL claim needs root and a real or loop device.
func TestInspectRefusesHeldDisk(t *testing.T) {
	dir := testDir(t)
	a := filepath.Join(dir, "inspect-held-dev")
	device(t, a, false)
	base := freeBase(t, 3)
	runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(base + 2)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a}, Class: "ssd"})
	if in, err := inspect(a, 1); !errors.Is(err, errHeld) {
		t.Fatalf("an inspect of a disk its daemon holds gave %+v, %v", in, err)
	}
}

// A disk inspected once its daemon stopped, after a few writes to one block of one chunk, reports
// what the daemon last reported of it: its log, size and reserve; its fill less the block those
// writes map, as replay holds them for the next decision, or the same fill once a decision mapped
// an earlier round of those writes, whose version of the block replay counts instead; each PG's
// newest decision, with the writes logged since in PG 0 and none in flight; and its MetaStore
// replica's term, vote and commit, at or below the commit and applied index the daemon reported.
func TestInspectMatchesLastFacts(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "inspect-dev")
	device(t, a, false)
	base := freeBase(t, 2)
	p, stop := runNodeStop(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a},
		Class: "ssd"})
	var f ops.Facts
	if !settles(c, func() bool {
		f = getFacts(t, &p.facts)
		return len(f.Disks) == 1 && f.Disks[0].State == "open" && len(f.Replicas) == 1
	}) {
		t.Fatalf("the node never joined: %+v", f)
	}
	if code, said := admin(c, "pool", "1", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "4"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if !settles(c, func() bool {
		f = getFacts(t, &p.facts)
		return len(f.Members) == 4 && !slices.ContainsFunc(f.Members, func(m ops.Member) bool {
			return !m.Active || m.Decided == 0 || m.Activated != m.Interval
		})
	}) {
		t.Fatalf("the node never led the pool's PGs: %+v", f)
	}
	cl := newClient(t, c.Port, base)
	session, ok := cl.start()
	if !ok {
		t.Fatal("no session started")
	}
	const writes = 3
	// A disk marked down and up again between the writes and the stop decides its PGs again, which
	// maps the writes, so they are made again in the interval it ends in.
	decided := func() uint32 {
		return f.Members[slices.IndexFunc(f.Members, func(m ops.Member) bool { return m.PG == 0 })].Decided
	}
	rounds, sent := 0, uint32(0)
	for was := uint32(0); was != decided(); {
		f = getFacts(t, &p.facts)
		was, rounds = decided(), rounds+1
		for range writes {
			if rp, ok := untilOK(t, c, []string{a}, func(u chunkstore.Update, to core.NodeID) (chunkstore.Response, bool) {
				u.Session, sent = session, sent+1
				return cl.write(u, to, 5*time.Second)
			}); !ok {
				t.Fatalf("a write was never acknowledged, the last answer %+v", rp)
			}
		}
		// The daemon's fill is resummed on a heartbeat every chunkstore.RetryAfter (1 s), so it is
		// settled only once it holds across two of them.
		if !within(60*time.Second, func() bool {
			was := f.Disks[0].Fill
			time.Sleep(2500 * time.Millisecond)
			f = getFacts(t, &p.facts)
			return f.Disks[0].Fill == was && f.Replicas[0].Commit == f.Replicas[0].Applied && f.Replicas[0].Term > 0
		}) {
			t.Fatalf("the daemon's fill and replica never settled: %+v", f)
		}
	}
	stop()
	var in ops.Inspect
	var err error
	if !within(5*time.Second, func() bool {
		in, err = inspect(a, 1)
		return !errors.Is(err, errHeld)
	}) || err != nil {
		t.Fatalf("inspecting the stopped node's disk: %v", err)
	}
	held := uint64(1)
	if rounds > 1 {
		held = 0
	}
	k, g := f.Disks[0], in.Disk
	if in.Torn != 0 || in.Schema != ops.InspectV1 || g.Path != a || g.Device != k.Device || g.Log != k.Log || g.Blocks != k.Blocks ||
		g.Reserve != k.Reserve || g.Fill+held != k.Fill {
		t.Fatalf("inspect read the disk as %+v (%d torn records), its daemon last reported %+v, after %d rounds of writes", g, in.Torn, k, rounds)
	}
	if in.PGCount != uint32(len(f.Members)) || in.Chunks != 1 || len(in.Members) != len(f.Members) {
		t.Fatalf("inspect read %d chunks and members %+v of %d PGs, the daemon reported %+v", in.Chunks, in.Members, in.PGCount, f.Members)
	}
	for i, m := range f.Members {
		// The last round's writes, and any sent again or made in an earlier round that were logged since the decision too.
		least, most := uint32(0), uint32(0)
		if m.PG == 0 {
			least, most = writes, sent
		}
		if o := in.Members[i]; o.Pool != m.Pool || o.PG != m.PG || o.Decided != m.Decided || o.SinceDecision < least || o.SinceDecision > most || m.InFlight != 0 {
			t.Fatalf("member %d: inspect read %+v, the daemon reported %+v, after %d writes in %d rounds", i, o, m, sent, rounds)
		}
	}
	r, o := f.Replicas[0], in.Replicas
	if len(o) != 1 || o[0].Group != r.Group || o[0].ID != r.ID || o[0].Term != r.Term || o[0].Vote != r.Leader ||
		o[0].Commit == 0 || o[0].Commit > r.Commit || o[0].Last < r.Commit || o[0].Base > r.Applied {
		t.Fatalf("inspect read replicas %+v, the daemon reported %+v", o, f.Replicas)
	}
	if len(in.Listed) != 0 {
		t.Fatalf("a single member's PGs list nothing missing, inspect read %+v", in.Listed)
	}
}
