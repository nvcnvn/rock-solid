package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// twoPools starts a voter and storage node 2 on dev with pools 1 and 2 on it, the node given flags too.
func twoPools(t *testing.T, dir, dev, flags string, out *output) (base int, node *exec.Cmd) {
	t.Helper()
	base = freeBase(t, 3)
	pc, _ := runCtlOn(t, dir, base, true)
	device(t, dev, false)
	node = startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s %s", base, ctlGroup, base+1, dev, flags), out)
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; the node said:\n%s", out.String())
	}
	for _, pool := range []string{"1", "2"} {
		if code, said := admin(pc, "pool", pool, "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
			t.Fatalf("pool %s exited %d: %s", pool, code, said)
		}
	}
	return base, node
}

// createInClass asks the CSI controller of the cluster at base for a volume of a StorageClass naming pool.
func createInClass(t *testing.T, base int, pool string) (*csipb.CreateVolumeResponse, error) {
	t.Helper()
	cfg, err := parseCSI([]string{"controller", "-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup), "-admin", "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := csi.Controller{Cluster: &csiCluster{cfg: cfg}, Now: time.Now}
	return c.CreateVolume(ctx, &csipb.CreateVolumeRequest{Name: "pvc-" + pool, Parameters: map[string]string{csi.ParamPool: pool},
		VolumeCapabilities: []*csipb.VolumeCapability{{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		}}})
}

// A StorageClass naming a pool the cluster does not have fails the create with that pool's ID, and makes no volume.
func TestCreateInAMissingPoolNamesIt(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	var out output
	base, _ := twoPools(t, dir, filepath.Join(dir, "class-dev"), "", &out)
	if r, err := createInClass(t, base, "9"); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "pool 9 does not exist") {
		t.Fatalf("a create in pool 9 answered %v, %v", r, err)
	}
	if r, err := createInClass(t, base, "2"); err != nil || r.Volume.VolumeId != "1" {
		t.Fatalf("the next create, in pool 2, answered %v, %v, want volume 1", r, err)
	}
}

// With pools 1 and 2 on one disk, a volume of a class naming pool 2 has its record in pool 2, and what its mount writes reaches
// PGs of pool 2 and none of pool 1. Needs root and RS_FUSE_DIR.
func TestVolumeInItsClassPool(t *testing.T) {
	base0 := os.Getenv("RS_FUSE_DIR")
	switch {
	case base0 == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	mnt, err := os.MkdirTemp(base0, "mnt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(mnt) })
	dir := testDir(t)
	dev := filepath.Join(dir, "class-dev")
	var out output
	t.Cleanup(func() {
		if mounted(mnt) {
			if err := unix.Unmount(mnt, unix.MNT_DETACH); err != nil {
				t.Errorf("unmount %s: %v", mnt, err)
			}
		}
	})
	base, node := twoPools(t, dir, dev, "-mount 1:"+mnt, &out)
	if r, err := createInClass(t, base, "2"); err != nil || r.Volume.VolumeId != "1" {
		t.Fatalf("the create answered %v, %v, want volume 1; the node said:\n%s", r, err, out.String())
	}
	var shown bytes.Buffer
	if code := runVolume([]string{"volume", "show", "1", "-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup)}, &shown, &shown); code != 0 || !strings.Contains(shown.String(), ": pool 2,") {
		t.Fatalf("volume show exited %d: %s", code, shown.String())
	}
	if !within(time.Minute, func() bool { return mounted(mnt) }) {
		t.Fatalf("the node never mounted %s; it said:\n%s", mnt, out.String())
	}
	f, err := os.Create(filepath.Join(mnt, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 16<<20)); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Unmount(mnt, 0); err != nil {
		t.Fatal(err)
	}
	_ = node.Process.Kill()
	_ = node.Wait()
	writes := func(pool uint32) (n uint32) {
		var in ops.Inspect
		var err error
		// The kernel closes what a killed daemon's io_uring held only after the daemon is gone.
		if !within(20*time.Second, func() bool { in, err = inspect(dev, pool); return !errors.Is(err, errHeld) }) || err != nil {
			t.Fatal(err)
		}
		if len(in.Members) != 8 {
			t.Fatalf("the disk holds %d PGs of pool %d, want 8", len(in.Members), pool)
		}
		for _, m := range in.Members {
			n += m.SinceDecision
		}
		return n
	}
	if one, two := writes(1), writes(2); one != 0 || two == 0 {
		t.Fatalf("the disk logged %d writes in pool 1 and %d in pool 2, want all in pool 2", one, two)
	}
}
