package csi

import (
	"context"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stateCluster applies each Txn to one shard's state, and has pool 1 with avail bytes.
type stateCluster struct {
	s     *meta.State
	avail uint64
}

func (c *stateCluster) Txn(_ context.Context, pool core.PoolID, t *meta.Txn) (meta.Result, error) {
	if pool > 1 {
		return meta.Result{}, status.Errorf(codes.InvalidArgument, "pool %d does not exist", pool)
	}
	var r meta.Result
	err := c.s.Apply(t, &r)
	return r, err
}

func (c *stateCluster) Available(_ context.Context, pool core.PoolID) (uint64, error) {
	if pool != 1 {
		return 0, status.Errorf(codes.InvalidArgument, "pool %d does not exist", pool)
	}
	return c.avail, nil
}

func newController(t *testing.T) (*Controller, *stateCluster) {
	s, err := meta.NewState(lsm.Config{MaxPiece: 64 << 10}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c := &stateCluster{s: s, avail: 5 << 30}
	return &Controller{Cluster: c, Now: time.Now}, c
}

var rwx = []*csi.VolumeCapability{{
	AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
	AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
}}

func create(c *Controller, name string, size int64, params map[string]string) (*csi.CreateVolumeResponse, error) {
	return c.CreateVolume(context.Background(), &csi.CreateVolumeRequest{Name: name, VolumeCapabilities: rwx, Parameters: params, CapacityRange: &csi.CapacityRange{RequiredBytes: size}})
}

// A create sent again under its name answers the same volume; under that name with another size it
// is AlreadyExists; another name takes the next ID; a delete leaves the record deleting, which
// reads as no volume, and the name then makes a new volume.
func TestCreateVolumeByNameAnswersOneVolume(t *testing.T) {
	c, cl := newController(t)
	a, err := create(c, "pvc-a", 2<<30, nil)
	if err != nil || a.Volume.VolumeId != "1" || a.Volume.CapacityBytes != 2<<30 {
		t.Fatalf("the first create answered %v, %v", a, err)
	}
	if again, err := create(c, "pvc-a", 2<<30, nil); err != nil || again.Volume.VolumeId != "1" {
		t.Fatalf("pvc-a's second create answered %v, %v, want volume 1", again, err)
	}
	if _, err := create(c, "pvc-a", 3<<30, nil); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("pvc-a at another size answered %v, want AlreadyExists", err)
	}
	if b, err := create(c, "pvc-b", 0, nil); err != nil || b.Volume.VolumeId != "2" || b.Volume.CapacityBytes != DefaultSize {
		t.Fatalf("pvc-b answered %v, %v, want volume 2 of the default size", b, err)
	}
	if _, err := c.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "1"}); err != nil {
		t.Fatal(err)
	}
	f := meta.FS{Volume: 1}
	if err := f.ReadVolume(); err != nil {
		t.Fatal(err)
	}
	if r, _ := cl.Txn(context.Background(), 0, &f.Txn); r.FailedCheck != 0 {
		t.Fatalf("volume 1's record is gone after its delete: %+v", r)
	} else if v, err := meta.DecodeVolume(r.Actual); err != nil || !v.Deleting || v.Size != 2<<30 {
		t.Fatalf("volume 1's record after its delete is %+v, %v, want deleting", v, err)
	}
	if _, err := c.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{VolumeId: "1", VolumeCapabilities: rwx}); status.Code(err) != codes.NotFound {
		t.Fatalf("validating deleting volume 1 answered %v, want NotFound", err)
	}
	if _, err := c.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "1"}); err != nil {
		t.Fatalf("a second delete answered %v", err)
	}
	if again, err := create(c, "pvc-a", 3<<30, nil); err != nil || again.Volume.VolumeId != "3" {
		t.Fatalf("pvc-a after its deletion answered %v, %v, want volume 3", again, err)
	}
}

// The caseIndex parameter makes a record that keeps case-folded names; an unknown parameter, a
// missing pool and a block capability are refused.
func TestCreateVolumeParameters(t *testing.T) {
	if Name != ops.CSIDriver {
		t.Fatalf("the driver's name %q is not the one status reads persistent volumes by, %q", Name, ops.CSIDriver)
	}
	c, cl := newController(t)
	if r, err := create(c, "smb", 1<<30, map[string]string{ParamPool: "1", ParamCaseIndex: "true"}); err != nil || r.GetVolume().GetVolumeContext()[ParamPool] != "1" {
		t.Fatalf("the volume's attributes %v name no pool 1: %v", r.GetVolume().GetVolumeContext(), err)
	}
	f := meta.FS{Volume: 1}
	if err := f.ReadVolume(); err != nil {
		t.Fatal(err)
	}
	r, _ := cl.Txn(context.Background(), 0, &f.Txn)
	if v, err := meta.DecodeVolume(r.Actual); err != nil || !v.CaseIndex || v.Pool != 1 {
		t.Fatalf("the SMB class's volume record is %+v, %v", v, err)
	}
	for _, p := range []map[string]string{{"replicas": "3"}, {ParamPool: "2"}, {ParamCaseIndex: "yes"}} {
		if _, err := create(c, "bad", 1<<30, p); status.Code(err) != codes.InvalidArgument {
			t.Errorf("parameters %v answered %v, want InvalidArgument", p, err)
		}
	}
	block := []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}, AccessMode: rwx[0].AccessMode}}
	if _, err := c.CreateVolume(context.Background(), &csi.CreateVolumeRequest{Name: "blk", VolumeCapabilities: block}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a block create answered %v", err)
	}
}

// Two nodes whose mounts of a volume draw one client node ID cannot both publish it: the second
// fails, naming the first, until the first unpublishes. A publish sent again succeeds.
func TestPublishRefusesAClientNodeIDCollision(t *testing.T) {
	c, _ := newController(t)
	ctx := context.Background()
	if _, err := create(c, "pvc-a", 1<<30, nil); err != nil {
		t.Fatal(err)
	}
	if core.ClientNode("worker-108149", 1) != core.ClientNode("worker-327892", 1) {
		t.Fatal("the two nodes no longer draw one ID")
	}
	publish := func(node string) error {
		_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "1", NodeId: node, VolumeCapability: rwx[0]})
		return err
	}
	unpublish := func(node string) {
		if _, err := c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: "1", NodeId: node}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := publish("worker-108149"); err != nil {
			t.Fatal(err)
		}
	}
	if err := publish("worker-327892"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "worker-108149/1") {
		t.Fatalf("the colliding publish answered %v, want FailedPrecondition naming worker-108149/1", err)
	}
	unpublish("worker-327892")
	if err := publish("worker-327892"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the colliding node's unpublish freed the first node's ID: %v", err)
	}
	unpublish("worker-108149")
	unpublish("worker-108149")
	if err := publish("worker-327892"); err != nil {
		t.Fatal(err)
	}
}

// Publish and validation find a volume that exists and answer NotFound for one that does not;
// capacity is the pool's available bytes.
func TestPublishValidateAndCapacity(t *testing.T) {
	c, _ := newController(t)
	ctx := context.Background()
	if _, err := create(c, "pvc-a", 1<<30, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "9", "x"} {
		_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "n1", VolumeCapability: rwx[0]})
		_, verr := c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{VolumeId: id, VolumeCapabilities: rwx})
		want := codes.NotFound
		if id == "1" {
			want = codes.OK
		}
		if status.Code(err) != want || status.Code(verr) != want {
			t.Errorf("volume %s: publish %v, validate %v, want %v", id, err, verr, want)
		}
	}
	if r, err := c.GetCapacity(ctx, &csi.GetCapacityRequest{}); err != nil || r.AvailableCapacity != 5<<30 {
		t.Fatalf("capacity %v, %v", r, err)
	}
}

// A PVC grows: ControllerExpandVolume sets the record's size, keeping its pool and case_index, and
// needs no node step, since the size is the quota the record holds; a request at or below the size
// leaves it as it is, an unknown volume is NotFound, and a request without a size or with a limit
// below it is refused. The driver says it expands online.
func TestExpandVolumeOnlyGrows(t *testing.T) {
	c, _ := newController(t)
	ctx := context.Background()
	if _, err := create(c, "pvc-a", 1<<30, map[string]string{ParamCaseIndex: "true"}); err != nil {
		t.Fatal(err)
	}
	expand := func(id string, need, limit int64) (*csi.ControllerExpandVolumeResponse, error) {
		return c.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{VolumeId: id, CapacityRange: &csi.CapacityRange{RequiredBytes: need, LimitBytes: limit}})
	}
	for _, need := range []int64{2 << 30, 1 << 30, 2 << 30} {
		r, err := expand("1", need, 0)
		if err != nil || r.CapacityBytes != 2<<30 || r.NodeExpansionRequired {
			t.Fatalf("an expand to %d answered %v, %v, want 2 GiB and no node step", need, r, err)
		}
	}
	if rec, ok, err := c.read(ctx, 1); err != nil || !ok || rec != (meta.Volume{Pool: 1, Size: 2 << 30, CaseIndex: true}) {
		t.Fatalf("the record after the expands is %+v, %t, %v", rec, ok, err)
	}
	for _, e := range []struct {
		id          string
		need, limit int64
		code        codes.Code
	}{{"9", 3 << 30, 0, codes.NotFound}, {"", 3 << 30, 0, codes.InvalidArgument}, {"1", 0, 0, codes.InvalidArgument}, {"1", 3 << 30, 1 << 30, codes.OutOfRange}} {
		if _, err := expand(e.id, e.need, e.limit); status.Code(err) != e.code {
			t.Errorf("expand %q to %d..%d answered %v, want %v", e.id, e.need, e.limit, err, e.code)
		}
	}
	caps, _ := c.ControllerGetCapabilities(ctx, nil)
	if !strings.Contains(caps.String(), "EXPAND_VOLUME") {
		t.Errorf("controller capabilities %v lack EXPAND_VOLUME", caps)
	}
	plugin, _ := (&Identity{}).GetPluginCapabilities(ctx, nil)
	if !strings.Contains(plugin.String(), "ONLINE") {
		t.Errorf("plugin capabilities %v lack online expansion", plugin)
	}
}
