package csi

import (
	"context"
	"errors"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Node is the CSI node service: a volume's stage asks the node's daemon to mount it at the staging
// path, and each publish bind-mounts that into a pod.
type Node struct {
	csi.UnimplementedNodeServer
	// ID is the Kubernetes node's name.
	ID      string
	Mounter interface {
		Mount(ctx context.Context, volume uint32, path string) error
	}
	FS NodeFS
}

// NodeFS is the node's mount table.
type NodeFS interface {
	// Bind bind-mounts source at target, a directory it makes, read-only if ro; a target that is
	// already a mount is left as it is.
	Bind(source, target string, ro bool) error
	// Unbind unmounts target if it is a mount and removes it.
	Unbind(target string) error
	// Group gives the root of the filesystem at path group gid, writable and inherited by what is
	// made in it, without touching anything below.
	Group(path string, gid int) error
}

var nodeCaps = []csi.NodeServiceCapability_RPC_Type{
	csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
	csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP,
}

// NodeGetCapabilities answers stage and unstage, and the mount group that keeps kubelet from
// changing every file's ownership for fsGroup.
func (n *Node) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	r := &csi.NodeGetCapabilitiesResponse{}
	for _, t := range nodeCaps {
		r.Capabilities = append(r.Capabilities, &csi.NodeServiceCapability{Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: t}}})
	}
	return r, nil
}

// NodeGetInfo answers the node's name, by which ControllerPublish names it.
func (n *Node) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.ID}, nil
}

// NodeStageVolume has the daemon mount the volume at the staging path.
func (n *Node) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	id, err := nodeArgs(req.GetVolumeId(), req.GetStagingTargetPath(), req.GetVolumeCapability())
	if err != nil {
		return nil, err
	}
	if err := n.Mounter.Mount(ctx, id, req.GetStagingTargetPath()); err != nil {
		code := codes.Internal
		if errors.Is(err, errSlow) {
			code = codes.Unavailable
		}
		return nil, status.Errorf(code, "mount volume %d at %s: %v", id, req.GetStagingTargetPath(), err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume has the daemon stop serving the staging path and unmount it.
func (n *Node) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume ID or staging path")
	}
	if err := n.Mounter.Mount(ctx, 0, req.GetStagingTargetPath()); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", req.GetStagingTargetPath(), err)
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume bind-mounts the staged volume at the pod's target, after giving its root the
// pod's fsGroup.
func (n *Node) NodePublishVolume(_ context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if _, err := nodeArgs(req.GetVolumeId(), req.GetTargetPath(), req.GetVolumeCapability()); err != nil {
		return nil, err
	}
	stage := req.GetStagingTargetPath()
	if stage == "" {
		return nil, status.Error(codes.FailedPrecondition, "no staging path: the volume is not staged")
	}
	if g := req.GetVolumeCapability().GetMount().GetVolumeMountGroup(); g != "" {
		gid, err := parseGID(g)
		if err != nil {
			return nil, err
		}
		if err := n.FS.Group(stage, gid); err != nil {
			return nil, status.Errorf(codes.Internal, "fsGroup %d on %s: %v", gid, stage, err)
		}
	}
	if err := n.FS.Bind(stage, req.GetTargetPath(), req.GetReadonly()); err != nil {
		return nil, status.Errorf(codes.Internal, "bind %s at %s: %v", stage, req.GetTargetPath(), err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts the pod's target.
func (n *Node) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "no volume ID or target path")
	}
	if err := n.FS.Unbind(req.GetTargetPath()); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", req.GetTargetPath(), err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// nodeArgs checks a stage's or publish's arguments and returns its volume.
func nodeArgs(volume, path string, c *csi.VolumeCapability) (uint32, error) {
	if volume == "" || path == "" {
		return 0, status.Error(codes.InvalidArgument, "no volume ID or path")
	}
	if c == nil {
		return 0, status.Error(codes.InvalidArgument, "no volume capability")
	}
	if err := checkCaps([]*csi.VolumeCapability{c}); err != nil {
		return 0, err
	}
	id := parseID(volume)
	if id == 0 {
		return 0, status.Errorf(codes.NotFound, "no volume %q", volume)
	}
	return id, nil
}

func parseGID(s string) (int, error) {
	id := parseID(s)
	if id == 0 && s != "0" || id > 1<<31-1 {
		return 0, status.Errorf(codes.InvalidArgument, "volume mount group %q is not a group ID", s)
	}
	return int(id), nil
}
