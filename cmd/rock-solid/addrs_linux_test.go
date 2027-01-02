package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// peerless starts storage node id on a device of its own in dir with no -peers, listening at port and its admin port at port+2.
func peerless(t *testing.T, dir, ctls string, id uint32, port int, out *output) *exec.Cmd {
	dev := filepath.Join(dir, fmt.Sprintf("peerless-dev%d", id))
	if _, err := os.Stat(dev); err != nil {
		device(t, dev, false)
	}
	return startNode(t, fmt.Sprintf("-node %d -ctl %s -group %d -listen %v -admin %v -device %s", id, ctls, ctlGroup, local(port), local(port+2), dev), out)
}

// wholeOnBoth waits until pool 1 is active with every PG recovered on two disks up.
func wholeOnBoth(t *testing.T, ps []*ctl, outs []output) {
	t.Helper()
	if s, ok := moving(func() (string, bool) {
		ok := onLeaderOf(t, ps, func(_ *core.Context, c *meta.Control) bool {
			tb := c.Table()
			if len(tb.Pools) != 1 || !tb.Pools[0].Recovered() {
				return false
			}
			for i := range tb.Pools[0].PGs {
				if l := c.Lead(core.PGID{Pool: 1, Index: uint32(i)}); l == nil || !l.Active {
					return false
				}
			}
			return len(upDisks(c, 11)) == 1 && len(upDisks(c, 12)) == 1
		})
		return voterState(ps[0]), ok
	}); !ok {
		t.Fatalf("the pool never recovered on both nodes: %s\n%s\n%s", s, outs[0].String(), outs[1].String())
	}
}

// hostAt is where the node whose admin port is at port says it dials node.
func hostAt(t *testing.T, port int, node uint32) string {
	t.Helper()
	f, err := readFacts(context.Background(), local(port).String())
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(f.Node.Hosts, func(h ops.Host) bool { return h.Node == node }); i >= 0 {
		return f.Node.Hosts[i].Addr
	}
	return ""
}

func createNoPeers(t *testing.T, ctls string) {
	t.Helper()
	var out bytes.Buffer
	if code := runVolume([]string{"volume", "create", "-ctl", ctls, "-group", fmt.Sprint(ctlGroup), "-pool", "1", "-size", "1048576"}, &out, &out); code != 0 {
		t.Fatalf("a create with no -peers exited %d: %s", code, out.String())
	}
}

// late is node 11 and, started after it, node 12, both with no -peers, and pool 1 whole with a replica on each.
type late struct {
	dir, ctls string
	base      int
	ps        []*ctl
	outs      []output
	twelve    *exec.Cmd
}

func startLate(t *testing.T) *late {
	t.Helper()
	l := &late{dir: testDir(t), outs: make([]output, 3)}
	var vs []voter
	l.ps, _, vs = runVoters(t, 1)
	l.ctls, l.base = joinVoters(vs), freeBase(t, 9)
	peerless(t, l.dir, l.ctls, 11, l.base, &l.outs[0])
	disksUp(t, l.ps, map[uint32]int{11: 1}, l.outs[0].String)
	l.twelve = peerless(t, l.dir, l.ctls, 12, l.base+3, &l.outs[1])
	disksUp(t, l.ps, map[uint32]int{11: 1, 12: 1}, l.outs[1].String)
	replicas, minLive, pgs := 2, 1, uint32(8)
	var err error
	if !within(time.Minute, func() bool {
		err = onLeaderOf(t, l.ps, func(_ *core.Context, c *meta.Control) error {
			return c.SetPool(1, chunkstore.PoolSpec{Replicas: &replicas, MinLive: &minLive, PGCount: &pgs, FailureDomain: chunkstore.DomainDisk}, c.AppendDisks(nil))
		})
		return err == nil
	}) {
		t.Fatal(err)
	}
	wholeOnBoth(t, l.ps, l.outs)
	return l
}

// Node 11 runs with no -peers when node 12 joins: each reaches the other at the address it reported, so a pool of two replicas
// serves on them, and the command line finds them too.
func TestANodeAddedLaterIsReachedWithoutRestart(t *testing.T) {
	t.Parallel()
	l := startLate(t)
	createNoPeers(t, l.ctls)
}

// Node 12 stops, node 13 takes its address, and node 12 starts again at another: node 11's dials of node 12 that reach node 13
// are refused, and the pool recovers once node 12 reports where it is.
func TestAMovedNodeIsDialedAtItsNewAddress(t *testing.T) {
	t.Parallel()
	l := startLate(t)
	_ = l.twelve.Process.Kill()
	_ = l.twelve.Wait()
	peerless(t, l.dir, l.ctls, 13, l.base+3, &l.outs[2])
	disksUp(t, l.ps, map[uint32]int{11: 1, 12: 0, 13: 1}, l.outs[2].String)
	peerless(t, l.dir, l.ctls, 12, l.base+6, &l.outs[1])
	wholeOnBoth(t, l.ps, l.outs)
	if at, want := hostAt(t, l.base+2, 12), local(l.base+6).String(); at != want {
		t.Fatalf("node 11 dials node 12 at %q, want %s", at, want)
	}
	createNoPeers(t, l.ctls)
}
