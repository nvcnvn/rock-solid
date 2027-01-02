package main

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// swallow takes at, which nothing listens on any more, and answers no new connection there, as an address whose machine is
// off: the kernel drops a SYN once the listener's queue, which nobody accepts from, is full.
func swallow(t *testing.T, at netip.AddrPort) {
	t.Helper()
	fd, _, err := tcp.ListenTCP(at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		c, err := tcp.DialTCP(at)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(c) })
	}
	time.Sleep(100 * time.Millisecond)
	pool := core.NewPool([][]byte{make([]byte, core.BlockSize)}, 0)
	start := time.Now()
	if c, err := tcp.Dial(at, 1, core.NodeID{Node: 99}, pool, start.Add(300*time.Millisecond)); err == nil {
		_ = c.Close()
		t.Fatalf("%v took a connection", at)
	} else if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("%v refused after %v: %v", at, d, err)
	}
}

// hang takes at, which nothing listens on any more, and answers nothing on the connections it takes, as a machine whose
// kernel runs and whose processes do not.
func hang(t *testing.T, at netip.AddrPort) {
	t.Helper()
	fd, _, err := tcp.ListenTCP(at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
}

// The machine of the first of three voters goes off, or hangs, with the first replica of the metadata group on it. The CSI
// controller creates a claim's volume within the 10 s its caller allows, on the first or second try, and the next claim's on the
// first without waiting for that machine.
func TestAClaimIsCreatedWhileTheFirstVotersMachineIsOff(t *testing.T) {
	t.Parallel()
	t.Run("off", func(t *testing.T) { t.Parallel(); claimWithout(t, swallow) })
	t.Run("hung", func(t *testing.T) { t.Parallel(); claimWithout(t, hang) })
}

func claimWithout(t *testing.T, silence func(t *testing.T, at netip.AddrPort)) {
	dir := testDir(t)
	ps, stops, vs := runVoters(t, 3)
	base := freeBase(t, 6)
	var peers []voter
	for i := range 3 {
		peers = append(peers, voter{uint32(11 + i), local(base + 2*i)})
	}
	list := func(vs []voter) (s string) {
		for i, v := range vs {
			if i > 0 {
				s += ","
			}
			s += fmt.Sprintf("%d=%v", v.Node, v.Addr)
		}
		return s
	}
	var cmds []*exec.Cmd
	outs := make([]output, 3)
	up := map[uint32]int{}
	for i, p := range peers {
		dev := filepath.Join(dir, fmt.Sprintf("off-dev%d", p.Node))
		device(t, dev, false)
		cmds = append(cmds, startNode(t, fmt.Sprintf("-node %d -ctl %s -group %d -listen %v -peers %s -device %s",
			p.Node, list(vs), ctlGroup, p.Addr, list(slices.DeleteFunc(slices.Clone(peers), func(o voter) bool { return o == p })), dev), &outs[i]))
		up[p.Node] = 1
	}
	disksUp(t, ps, up, func() string { return outs[0].String() })
	replicas, pgs := 3, uint32(8)
	if s, ok := moving(func() (string, bool) {
		n := 0
		err := onLeaderOf(t, ps, func(_ *core.Context, c *meta.Control) error {
			if n = len(c.Pools()); n > 0 {
				return nil
			}
			return c.SetPool(1, chunkstore.PoolSpec{Replicas: &replicas, PGCount: &pgs, FailureDomain: chunkstore.DomainDisk}, c.AppendDisks(nil))
		})
		return fmt.Sprint(err), n > 0
	}); !ok {
		t.Fatal("the pool never committed: ", s)
	}
	var first uint32
	if s, ok := moving(func() (string, bool) {
		ok := onLeaderOf(t, ps, func(_ *core.Context, c *meta.Control) bool {
			gs := c.ShardMap().Groups
			if len(gs) != 2 || len(gs[1].Voters) != 3 {
				return false
			}
			var ids []uint64
			for _, v := range gs[1].Voters {
				ids = append(ids, v.ID)
			}
			first = gs[1].Voters[0].Node
			return !slices.ContainsFunc(gs[1].Voters, func(v meta.Replica) bool { return !hosts(c, v.Node, v.ID, ids...) })
		})
		return voterState(ps[0]), ok
	}); !ok {
		t.Fatalf("the data group never had three voters: %s", s)
	}
	ctl := &csi.Controller{Now: time.Now, Cluster: &csiCluster{cfg: csiConfig{Peers: peers,
		adminConfig: adminConfig{Ctls: vs, Group: ctlGroup, Timeout: 30 * time.Second}}}}
	create := func(name string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		_, err := ctl.CreateVolume(ctx, &csipb.CreateVolumeRequest{Name: name, VolumeCapabilities: []*csipb.VolumeCapability{{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}}}})
		t.Logf("create %s: %v after %v", name, err, time.Since(start).Round(time.Millisecond))
		return err
	}
	if !within(time.Minute, func() bool { return create("before") == nil }) {
		t.Fatal("no claim was created before the fault")
	}

	i := slices.IndexFunc(peers, func(p voter) bool { return p.Node == first })
	t.Logf("node %d goes off; voter 1 leads: %v", first, ctlLeads(ps[0]))
	_ = cmds[i].Process.Kill()
	_ = cmds[i].Wait()
	stops[0]()
	silence(t, vs[0].Addr)
	silence(t, peers[i].Addr)
	// As a controller started since, which begins at the first voter.
	answered.Delete(vs[0])

	tries := 1
	for ; create("during") != nil; tries++ {
		if tries == 6 {
			t.Fatalf("no claim was created in %d tries of 10 s", tries)
		}
		time.Sleep(time.Second)
	}
	if tries > 2 {
		t.Errorf("the claim took %d tries", tries)
	}
	start := time.Now()
	if err := create("later"); err != nil || time.Since(start) > 4*time.Second {
		t.Errorf("the next claim's first try took %v: %v", time.Since(start), err)
	}
}
