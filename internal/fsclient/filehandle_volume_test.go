package fsclient

import (
	"math"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// fileHandle is what the kernel puts in a FUSE file handle: the node ID and the generation. openable is
// fuse_get_dentry's verdict on it at a mount that does not hold the inode: ESTALE (false) on an
// error, another node ID, or another generation.
type fileHandle struct{ node, gen uint64 }

func (h *mount) openable(f fileHandle) bool {
	errno, b := h.reply(h.lookup(f.node, "."))
	if errno != 0 {
		return false
	}
	e, err := fuseproto.DecodeEntry(b[:128])
	if err != nil {
		h.t.Fatal(err)
	}
	return e.NodeID == f.node && uint32(e.Generation) == uint32(f.gen)
}

// A PVC is deleted and made again under one name and mounted at the same path, re-exported under the
// same NFS fsid: the new volume has a new ID. A handle of the old volume's file must be ESTALE there.
func TestAFileHandleOfOneVolumeOpensNothingOfAnother(t *testing.T) {
	old := newMount(t, Config{})
	_, _ = old.create(meta.RootInode, "secret")
	e := old.entry(old.lookup(meta.RootInode, "secret"))
	fh := fileHandle{e.NodeID, e.Generation}

	h := newMount(t, Config{})
	h.m.cfg.Volume = vol + 1
	var f meta.FS
	f.Volume = vol + 1
	if err := f.Root(&rootAttr); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	cfg := h.m.cfg
	h.m = New(cfg)
	h.m.left = meta.SessionLease
	h.m.node(meta.RootInode).attr = rootAttr
	ino, _ := h.create(meta.RootInode, "other")
	if h.openable(fh) {
		t.Fatalf("the handle (node %#x, generation %d) of volume %d's file \"secret\" opens volume %d's file \"other\", node %#x", fh.node, fh.gen, vol, vol+1, ino)
	}
}

// Every entry of an inode carries the volume's ID as its generation, the last one a volume can have
// too, which the kernel's 32 bits hold: a changed generation makes the kernel's inode bad. The root's
// is 0, as the kernel wants.
func TestEveryEntrysGenerationIsTheVolumeAndTheRootsIsZero(t *testing.T) {
	for _, volume := range []uint32{1, math.MaxUint32} {
		h := newMount(t, Config{})
		h.m.cfg.Volume = volume
		var f meta.FS
		f.Volume = volume
		if err := f.Root(&rootAttr); err != nil {
			t.Fatal(err)
		}
		h.apply(&f.Txn)
		root := uint64(meta.RootInode)
		var d, ino uint64
		for _, c := range []struct {
			what string
			r    fuseproto.Request
			ino  *uint64
		}{
			{"MKDIR", fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: root, Name: []byte("d"), Mode: 0o755}, &d},
			{"MKNOD", fuseproto.Request{Opcode: fuseproto.OpMknod, NodeID: root, Name: []byte("n"), Mode: 0o100644}, nil},
			{"SYMLINK", fuseproto.Request{Opcode: fuseproto.OpSymlink, NodeID: root, Name: []byte("s"), NewName: []byte("t")}, nil},
			{"CREATE", fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: root, Name: []byte("f"), Mode: 0o100644}, &ino},
			{"LOOKUP", fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: root, Name: []byte("f")}, nil},
			{"LOOKUP .", fuseproto.Request{Opcode: fuseproto.OpLookup, Name: []byte(".")}, nil},
			{"LINK", fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: root, Name: []byte("l")}, nil},
		} {
			switch c.what {
			case "LOOKUP .":
				c.r.NodeID = ino
			case "LINK":
				c.r.OldNodeID = ino
			}
			e, err := fuseproto.DecodeEntry(h.ok(h.send(c.r))[:128])
			if err != nil || uint32(e.Generation) != volume || e.Generation != uint64(volume) {
				t.Errorf("volume %d: %s answered generation %d, %v", volume, c.what, e.Generation, err)
			}
			if c.ino != nil {
				*c.ino = e.NodeID
			}
		}
		if e := h.entry(h.lookup(d, "..")); e.NodeID != root || e.Generation != 0 {
			t.Errorf("volume %d: the root's entry is node %#x, generation %d", volume, e.NodeID, e.Generation)
		}
	}
}

// The generation follows what the kernel's connection negotiated, across a daemon restart: a mount
// an older daemon made without FUSE_EXPORT_SUPPORT holds inodes of generation 0, and keeps it.
func TestAnAdoptedMountKeepsTheGenerationItsKernelHolds(t *testing.T) {
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: 1<<64 - 1}
	with, err := Negotiate(&in)
	if err != nil {
		t.Fatal(err)
	}
	without := with
	without.Flags &^= fuseproto.FlagExportSupport
	for _, c := range []struct {
		what  string
		saved *fuseproto.InitOut
		want  uint64
	}{{"a new mount", nil, vol}, {"adopted with the flag", &with, vol}, {"adopted without it", &without, 0}} {
		h := newMount(t, Config{})
		ino, _ := h.create(meta.RootInode, "f")
		ctx := &core.Context{Now: 1, Pool: h.ctx.Pool}
		g, out := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1), &MountOutput{}
		if c.saved == nil {
			if err := g.Request(ctx, 0, fuseproto.AppendRequest(nil, &fuseproto.Request{Opcode: fuseproto.OpInit, Unique: 2, Init: in}), out); err != nil {
				t.Fatal(err)
			}
		} else {
			p := fuseproto.Params{Kernel: in, Daemon: *c.saved}
			if err := Adopt(&p); err != nil {
				t.Fatal(c.what, err)
			}
			g.Resume(7, 9, p, nil, nil, 0)
		}
		g.SetSession(ctx, 7, meta.SessionLease, out)
		h.m = g.m
		h.m.left = meta.SessionLease
		if e := h.entry(h.lookup(meta.RootInode, "f")); e.NodeID != ino || e.Generation != c.want {
			t.Errorf("%s: node %#x has generation %d, want %d", c.what, e.NodeID, e.Generation, c.want)
		}
	}
}
