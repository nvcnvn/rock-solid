package main

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A disk its daemon holds is refused, and the inspect reads nothing of it.
func TestInspectRefusesHeldDisk(t *testing.T) {
	dir := testDir(t)
	a := filepath.Join(dir, "inspect-held-dev")
	device(t, a, false)
	base := freeBase(t, 3)
	runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(base + 2)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a}, Class: "ssd", Pool: 1})
	if in, err := inspect(a, 1); !errors.Is(err, errHeld) {
		t.Fatalf("an inspect of a disk its daemon holds gave %+v, %v", in, err)
	}
}

// A disk inspected once its daemon stopped reports what the daemon last reported of it: its log,
// size, reserve and fill, each PG member's newest decision and held writes, and its replicas.
func TestInspectMatchesLastFacts(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "inspect-dev")
	device(t, a, false)
	p, stop := runNodeStop(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Pool: 1})
	var f ops.Facts
	if !within(60*time.Second, func() bool {
		f = getFacts(t, &p.facts)
		return len(f.Disks) == 1 && f.Disks[0].State == "open" && len(f.Replicas) == 1
	}) {
		t.Fatalf("the node never joined: %+v", f)
	}
	if code, said := admin(c, "pool", "1", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "4"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if !within(60*time.Second, func() bool {
		f = getFacts(t, &p.facts)
		return len(f.Members) == 4 && !slices.ContainsFunc(f.Members, func(m ops.Member) bool {
			return !m.Active || m.Decided == 0 || m.Activated != m.Interval
		})
	}) {
		t.Fatalf("the node never led the pool's PGs: %+v", f)
	}
	time.Sleep(time.Second)
	f = getFacts(t, &p.facts)
	stop()
	var in ops.Inspect
	var err error
	if !within(5*time.Second, func() bool {
		in, err = inspect(a, 1)
		return !errors.Is(err, errHeld)
	}) || err != nil {
		t.Fatalf("inspecting the stopped node's disk: %v", err)
	}
	k, g := f.Disks[0], in.Facts.Disks[0]
	if !in.Clean || in.Schema != ops.InspectV1 || in.Facts.Schema != ops.FactsV1 || g.Path != a || g.Device != k.Device ||
		g.Log != k.Log || g.Blocks != k.Blocks || g.Reserve != k.Reserve || g.Fill != k.Fill {
		t.Fatalf("inspect read the disk as %+v (clean %v), its daemon last reported %+v", g, in.Clean, k)
	}
	if len(in.Facts.Members) != len(f.Members) {
		t.Fatalf("inspect read members %+v, the daemon reported %+v", in.Facts.Members, f.Members)
	}
	for i, m := range f.Members {
		if o := in.Facts.Members[i]; o.Pool != m.Pool || o.PG != m.PG || o.Decided != m.Decided || o.Held != m.Held {
			t.Fatalf("member %d: inspect read %+v, the daemon reported %+v", i, o, m)
		}
	}
	if len(in.Facts.Replicas) != len(f.Replicas) || in.Facts.Replicas[0].Group != f.Replicas[0].Group || in.Facts.Replicas[0].ID != f.Replicas[0].ID {
		t.Fatalf("inspect read replicas %+v, the daemon reported %+v", in.Facts.Replicas, f.Replicas)
	}
	if len(in.Listed) != 0 {
		t.Fatalf("a single member's PGs list nothing missing, inspect read %+v", in.Listed)
	}
}
