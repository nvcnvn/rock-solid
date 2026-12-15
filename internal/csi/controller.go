// Package csi is the Kubernetes CSI driver for filesystem volumes: the controller service makes and
// deletes volume records, and the node service mounts a volume through the node's daemon and
// bind-mounts it into each pod.
package csi

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Name is the driver's name, which StorageClasses and the CSIDriver object name.
const Name = "csi.rock-solid.io"

// DefaultSize is a volume's size when a create asks for none.
const DefaultSize = 1 << 30

// The StorageClass parameters: the pool a volume's data goes to, and "true" to keep case-folded
// names for a volume shared over SMB.
const (
	ParamPool      = "pool"
	ParamCaseIndex = "caseIndex"
)

// Cluster is what the controller asks of the storage cluster.
type Cluster interface {
	// Txn sends t to the group it routes to and returns its result, refusing a pool the cluster
	// does not have unless pool is 0.
	Txn(ctx context.Context, pool core.PoolID, t *meta.Txn) (meta.Result, error)
	// Available is the bytes pool can take, as its available figure gives them.
	Available(ctx context.Context, pool core.PoolID) (uint64, error)
}

// Controller is the CSI controller service.
type Controller struct {
	csi.UnimplementedControllerServer
	Cluster Cluster
	// Now is the time a volume's root is made with.
	Now func() time.Time
}

var controllerCaps = []csi.ControllerServiceCapability_RPC_Type{
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
	csi.ControllerServiceCapability_RPC_GET_CAPACITY,
	csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
}

// ControllerGetCapabilities answers create and delete, publish, which keeps attachRequired's
// VolumeAttachments, and capacity.
func (c *Controller) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	r := &csi.ControllerGetCapabilitiesResponse{}
	for _, t := range controllerCaps {
		r.Capabilities = append(r.Capabilities, &csi.ControllerServiceCapability{Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{Type: t}}})
	}
	return r, nil
}

// CreateVolume makes a filesystem volume under the request's name, or answers the volume that
// name already has if its record matches, with its pool in the volume's attributes, where the
// operator's status reads it off the persistent volume.
func (c *Controller) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "no name")
	}
	if err := checkCaps(req.GetVolumeCapabilities()); err != nil {
		return nil, err
	}
	if req.GetVolumeContentSource() != nil {
		return nil, status.Error(codes.InvalidArgument, "volumes from snapshots or clones are not supported")
	}
	rec, err := record(req.GetParameters(), req.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	id, err := c.create(ctx, []byte(req.GetName()), &rec)
	if err != nil {
		return nil, err
	}
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: strconv.FormatUint(uint64(id), 10), CapacityBytes: int64(rec.Size),
		VolumeContext: map[string]string{ParamPool: strconv.FormatUint(uint64(rec.Pool), 10)}}}, nil
}

// record is the volume record a create's parameters and capacity range ask for.
func record(params map[string]string, cr *csi.CapacityRange) (meta.Volume, error) {
	rec := meta.Volume{Pool: 1, Size: DefaultSize}
	for k, v := range params {
		switch k {
		case ParamPool:
			p, err := strconv.ParseUint(v, 10, 32)
			if err != nil || p == 0 {
				return rec, status.Errorf(codes.InvalidArgument, "parameter %s=%q is not a pool ID above 0", k, v)
			}
			rec.Pool = core.PoolID(p)
		case ParamCaseIndex:
			b, err := strconv.ParseBool(v)
			if err != nil {
				return rec, status.Errorf(codes.InvalidArgument, "parameter %s=%q is not true or false", k, v)
			}
			rec.CaseIndex = b
		default:
			return rec, status.Errorf(codes.InvalidArgument, "unknown parameter %s", k)
		}
	}
	need, limit := cr.GetRequiredBytes(), cr.GetLimitBytes()
	switch {
	case need < 0 || limit < 0 || limit != 0 && limit < need:
		return rec, status.Errorf(codes.OutOfRange, "capacity range %d..%d", need, limit)
	case need > 0:
		rec.Size = uint64(need)
	case limit > 0 && limit < DefaultSize:
		rec.Size = uint64(limit)
	}
	return rec, nil
}

// create makes a volume of rec under name and returns its ID. It takes the ID the counter answers,
// and when the name check fails reads the named volume: a match is the answer, a missing or
// deleting record a deleted volume whose name it takes over, anything else AlreadyExists.
func (c *Controller) create(ctx context.Context, name []byte, rec *meta.Volume) (uint32, error) {
	now := c.Now().UnixNano()
	root := meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2, Atime: now, Mtime: now, Ctime: now}
	f := meta.FS{Volume: 1, Req: &meta.Request{ID: rand.Uint64()}}
	var prev uint32
	for {
		if err := ctx.Err(); err != nil {
			return 0, status.FromContextError(err).Err()
		}
		if err := f.CreateVolume(rec, name, prev, &root); err != nil {
			return 0, status.Error(codes.Internal, err.Error())
		}
		r, err := c.Cluster.Txn(ctx, rec.Pool, &f.Txn)
		if err != nil {
			return 0, err
		}
		switch r.FailedCheck {
		case -1:
			return f.Volume, nil
		case 0:
			next, err := volumeID(r.Actual, 1)
			if err != nil {
				return 0, err
			}
			f.Volume = next
		case 1:
			held, err := volumeID(r.Actual, 0)
			if err != nil {
				return 0, err
			}
			got, ok, err := c.read(ctx, held)
			switch {
			case err != nil:
				return 0, err
			case !ok:
				prev = held
			case got != *rec:
				return 0, status.Errorf(codes.AlreadyExists, "volume %d is named %s with %+v", held, name, got)
			default:
				return held, nil
			}
		default:
			return 0, status.Errorf(codes.Internal, "volume %d's root exists, though the volume ID counter hands out its ID", f.Volume)
		}
	}
}

// volumeID is a volume ID a failed check answered, absent its 8 bytes when the key is absent.
func volumeID(b []byte, absent uint32) (uint32, error) {
	if len(b) == 0 && absent != 0 {
		return absent, nil
	}
	if len(b) != 8 || binary.BigEndian.Uint64(b) == 0 || binary.BigEndian.Uint64(b) > 1<<32-1 {
		return 0, status.Errorf(codes.Internal, "a volume ID key holds %x", b)
	}
	return uint32(binary.BigEndian.Uint64(b)), nil
}

// read reads volume id's record, false if it has none or it is deleting.
func (c *Controller) read(ctx context.Context, id uint32) (meta.Volume, bool, error) {
	f := meta.FS{Volume: id}
	if err := f.ReadVolume(); err != nil {
		return meta.Volume{}, false, status.Error(codes.Internal, err.Error())
	}
	r, err := c.Cluster.Txn(ctx, 0, &f.Txn)
	if err != nil || r.FailedCheck == -1 {
		return meta.Volume{}, false, err
	}
	v, err := meta.DecodeVolume(r.Actual)
	if err != nil {
		return v, false, status.Errorf(codes.Internal, "volume %d: %v", id, err)
	}
	return v, !v.Deleting, nil
}

// parseID is a volume ID string's volume, 0 for a string that names none.
func parseID(s string) uint32 {
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(id)
}

// exists answers NotFound unless volume id exists.
func (c *Controller) exists(ctx context.Context, id string) error {
	if id == "" {
		return status.Error(codes.InvalidArgument, "no volume ID")
	}
	v := parseID(id)
	if v == 0 {
		return status.Errorf(codes.NotFound, "no volume %q", id)
	}
	_, ok, err := c.read(ctx, v)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "no volume %d", v)
	}
	return err
}

// DeleteVolume marks a volume's record deleting and removes its files' metadata; a volume that
// does not exist or is already deleting is already deleted. Its chunks and record stay until the
// volume's sweep removes them.
func (c *Controller) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume ID")
	}
	id := parseID(req.GetVolumeId())
	if id == 0 {
		return &csi.DeleteVolumeResponse{}, nil
	}
	for {
		rec, ok, err := c.read(ctx, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &csi.DeleteVolumeResponse{}, nil
		}
		f := meta.FS{Volume: id}
		if err := f.DeleteVolume(&rec); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		r, err := c.Cluster.Txn(ctx, 0, &f.Txn)
		if err != nil {
			return nil, err
		}
		if r.FailedCheck == -1 {
			return &csi.DeleteVolumeResponse{}, nil
		}
	}
}

// ControllerExpandVolume grows a volume to the request's size. The size is a quota the volume's
// record holds, so no node step follows.
func (c *Controller) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	need, limit := req.GetCapacityRange().GetRequiredBytes(), req.GetCapacityRange().GetLimitBytes()
	switch {
	case req.GetVolumeId() == "":
		return nil, status.Error(codes.InvalidArgument, "no volume ID")
	case need <= 0:
		return nil, status.Error(codes.InvalidArgument, "no size: capacity_range.required_bytes must be above 0")
	case limit != 0 && limit < need:
		return nil, status.Errorf(codes.OutOfRange, "capacity range %d..%d", need, limit)
	}
	id := parseID(req.GetVolumeId())
	if id == 0 {
		return nil, status.Errorf(codes.NotFound, "no volume %q", req.GetVolumeId())
	}
	size, err := Grow(ctx, c.Cluster, id, uint64(need))
	if err != nil {
		return nil, err
	}
	return &csi.ControllerExpandVolumeResponse{CapacityBytes: int64(size)}, nil
}

// Grow sets volume id's size to size and answers its size after: a volume already that large is
// left as it is, as a volume never shrinks. It writes the record checked on the one it read, and
// reads again if another write changed it.
func Grow(ctx context.Context, cl Cluster, id uint32, size uint64) (uint64, error) {
	c := Controller{Cluster: cl}
	for {
		rec, ok, err := c.read(ctx, id)
		switch {
		case err != nil:
			return 0, err
		case !ok:
			return 0, status.Errorf(codes.NotFound, "no volume %d", id)
		case rec.Size >= size:
			return rec.Size, nil
		}
		f := meta.FS{Volume: id}
		if err := f.ResizeVolume(&rec, size); err != nil {
			return 0, status.Error(codes.Internal, err.Error())
		}
		r, err := cl.Txn(ctx, 0, &f.Txn)
		if err != nil {
			return 0, err
		}
		if r.FailedCheck == -1 {
			return size, nil
		}
	}
}

// ControllerPublishVolume claims the client node ID the node's mount of the volume draws, and
// refuses a publish whose ID another node's mount of a volume holds; otherwise any node's daemon
// can mount any volume. It also gives each node's use of a volume a VolumeAttachment.
func (c *Controller) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no node ID")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "no volume capability")
	}
	if err := checkCaps([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	if err := c.exists(ctx, req.GetVolumeId()); err != nil {
		return nil, err
	}
	id, owner := clientOwner(req.GetNodeId(), parseID(req.GetVolumeId()))
	f := meta.FS{}
	if err := f.ClaimClient(uint64(id), owner); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	r, err := c.Cluster.Txn(ctx, 0, &f.Txn)
	switch {
	case err != nil:
		return nil, err
	case r.FailedCheck != -1 && string(r.Actual) != string(owner):
		return nil, status.Errorf(codes.FailedPrecondition, "%s draws client node ID %d, which %s holds", owner, id, r.Actual)
	}
	return &csi.ControllerPublishVolumeResponse{}, nil
}

// clientOwner is the client node ID node's mount of volume draws, and its owner's name.
func clientOwner(node string, volume uint32) (uint32, []byte) {
	return core.ClientNode(node, volume), fmt.Appendf(nil, "%s/%d", node, volume)
}

// ControllerUnpublishVolume releases the client node ID the publish claimed, if the node's mount
// of the volume holds it.
func (c *Controller) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume ID")
	}
	v := parseID(req.GetVolumeId())
	if req.GetNodeId() == "" || v == 0 {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	id, owner := clientOwner(req.GetNodeId(), v)
	f := meta.FS{}
	if err := f.ReleaseClient(uint64(id), owner); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if _, err := c.Cluster.Txn(ctx, 0, &f.Txn); err != nil {
		return nil, err
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ValidateVolumeCapabilities confirms filesystem capabilities, in any access mode, of a volume
// that exists.
func (c *Controller) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if err := c.exists(ctx, req.GetVolumeId()); err != nil {
		return nil, err
	}
	if err := checkCaps(req.GetVolumeCapabilities()); err != nil {
		if status.Code(err) == codes.InvalidArgument && len(req.GetVolumeCapabilities()) != 0 {
			return &csi.ValidateVolumeCapabilitiesResponse{Message: err.Error()}, nil
		}
		return nil, err
	}
	return &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
		VolumeContext: req.GetVolumeContext(), VolumeCapabilities: req.GetVolumeCapabilities(), Parameters: req.GetParameters(),
	}}, nil
}

// GetCapacity answers the class's pool's available figure.
func (c *Controller) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	rec, err := record(req.GetParameters(), nil)
	if err != nil {
		return nil, err
	}
	n, err := c.Cluster.Available(ctx, rec.Pool)
	if err != nil {
		return nil, err
	}
	return &csi.GetCapacityResponse{AvailableCapacity: int64(min(n, 1<<63-1))}, nil
}

// checkCaps refuses no capability, one with no access mode, and a block one.
func checkCaps(caps []*csi.VolumeCapability) error {
	if len(caps) == 0 {
		return status.Error(codes.InvalidArgument, "no volume capability")
	}
	for _, c := range caps {
		switch {
		case c.GetAccessMode() == nil:
			return status.Error(codes.InvalidArgument, "a volume capability with no access mode")
		case c.GetBlock() != nil:
			return status.Error(codes.InvalidArgument, "block volumes are not supported")
		case c.GetMount() == nil:
			return status.Error(codes.InvalidArgument, "a volume capability with no access type")
		}
	}
	return nil
}
