package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// privFile makes a file of mode, owner uid and group gid, set by root.
func privFile(t *testing.T, mode, uid, gid uint32) (*mount, uint64) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{
		Valid: fuseproto.AttrMode | fuseproto.AttrUID | fuseproto.AttrGID, Mode: mode, UID: uid, GID: gid}}))
	return h, ino
}

func wantMode(t *testing.T, h *mount, ino uint64, want uint32) {
	t.Helper()
	if a := h.attr(ino); a.Mode != meta.ModeFile|uint64(want) {
		t.Errorf("mode %o, want %o", a.Mode&^meta.ModeType, want)
	}
}

// chown(f, -1, -1) by a user who neither owns f nor may write it reaches the daemon as the same
// SETATTR of nothing as the kernel's drop (chown_common's ATTR_CTIME crosses FUSE only under
// writeback cache), so the daemon drops a non-group-executable file's setgid bit where Linux
// answers EPERM: an accepted difference, as that bit means nothing since Linux 5.15.
func TestANonOwnersChownOfNoIDsDropsTheSetgidBitAsAWriteWould(t *testing.T) {
	h, ino := privFile(t, 0o2644, 1001, 2000)
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: 1000, GID: 1000})
	wantMode(t, h, ino, 0o644)
}

// A times-only SETATTR (touch, by a non-owner who may write) is never the kernel's drop.
func TestANonOwnersTouchKeepsTheSetgidBit(t *testing.T) {
	h, ino := privFile(t, 0o2666, 1001, 2000)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: 1000, GID: 1000, Setattr: fuseproto.Setattr{
		Valid: fuseproto.AttrAtime | fuseproto.AttrAtimeNow | fuseproto.AttrMtime | fuseproto.AttrMtimeNow}}))
	wantMode(t, h, ino, 0o2666)
}

// chmod u+s,g+s by the file's owner, or by root on another user's file, sets the bits: only a
// non-owner's SETATTR can be the kernel's drop.
func TestAnOwnersAndRootsChmodSetTheSetuidAndSetgidBits(t *testing.T) {
	for _, uid := range []uint32{1000, 0} {
		h, ino := privFile(t, 0o755, 1000, 2000)
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: uid, GID: 1000, Setattr: fuseproto.Setattr{
			Valid: fuseproto.AttrMode, Mode: 0o6755}}))
		wantMode(t, h, ino, 0o6755)
	}
}

// An owner outside the file's group writing a 2666 file: setattr_should_drop_sgid kills the
// setgid bit, fuse_setattr keeps it and sends a SETATTR of nothing, which an owner never sends
// otherwise (its chmod carries the mode). Linux leaves 0666.
func TestAnOwnerOutsideTheGroupDropsTheSetgidBitOnAWrite(t *testing.T) {
	h, ino := privFile(t, 0o2666, 1000, 2000)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: 1000, GID: 1000}))
	wantMode(t, h, ino, 0o666)
}

// Root without CAP_FSETID (a pod's securityContext dropping ALL) writing another user's 2666
// file outside its group: the kernel decides the kill and sends a SETATTR of nothing; root with
// CAP_FSETID sends none. Linux leaves 0666.
func TestRootWithoutFsetidDropsTheSetgidBitOnAWrite(t *testing.T) {
	h, ino := privFile(t, 0o2666, 1000, 2000)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: 0, GID: 0}))
	wantMode(t, h, ino, 0o666)
}

// A change to a file's contents by a caller without CAP_FSETID drops its setuid bit, and its
// setgid bit when the file is group-executable or the caller is not in its group, as Linux's
// setattr_should_drop_suidgid does (xfstests generic/683, 684). The kernel sends that drop as the
// SETATTR fuse_setattr computes before the FALLOCATE, which keeps a non-executable file's setgid
// bit, or as a SETATTR of nothing when it keeps every bit; root sends none.
func TestAFallocateDropsSetuidAndSetgidAsLinuxDoes(t *testing.T) {
	const caller, group = 1000, 1000
	callers := []struct {
		name     string
		uid, gid uint32
		owns     bool
	}{
		{"non-owner outside the group", caller, group, false},
		{"non-owner in the group", caller, 0, false},
		{"owner", caller, group, true},
		{"root", 0, 0, false},
	}
	falloc := []uint32{0, fuseproto.FallocKeepSize, fuseproto.FallocPunchHole | fuseproto.FallocKeepSize, fuseproto.FallocZeroRange, fuseproto.FallocZeroRange | fuseproto.FallocKeepSize}
	for _, c := range callers {
		for _, mode := range []uint32{0o6666, 0o6676, 0o6766, 0o6777, 0o6755, 0o6775, 0o2755, 0o2666} {
			for _, flags := range falloc {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, pattern(4096)))
				gid := uint32(0)
				set := fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: mode}
				if c.owns {
					gid = group
					set = fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrUID | fuseproto.AttrGID, Mode: mode, UID: caller, GID: group}
				}
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: set}))

				want := mode
				if c.uid != 0 {
					kernel := fuseproto.Setattr{}
					if mode&0o4000 != 0 || mode&0o2010 == 0o2010 {
						kernel = fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: mode &^ 0o4000}
						if mode&0o2010 == 0o2010 {
							kernel.Mode &^= 0o2000
						}
					}
					h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, UID: c.uid, GID: c.gid, Setattr: kernel}))
					want &^= 0o4000
					if mode&0o010 != 0 || c.gid != gid {
						want &^= 0o2000
					}
				}
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: ino, Fh: fh, UID: c.uid, GID: c.gid, Length: 8192, OpFlags: flags}))
				if a := h.attr(ino); a.Mode != meta.ModeFile|uint64(want) {
					t.Errorf("%s, mode %o, fallocate %#x: mode %o, want %o", c.name, mode, flags, a.Mode&^meta.ModeType, want)
				}
			}
		}
	}
}

// An O_TRUNC CREATE that opens a file another node made, empty or not, drops its bits as Linux's
// open does, since the kernel, which takes the file for created, sends no drop: setuid, and setgid
// unless the opener is in the file's group, by a supplementary group too. Root drops none.
func TestAnOTruncCreateOfAnotherNodesFileDropsTheSetuidAndSetgidBits(t *testing.T) {
	const member, outsider = 11, 12
	for _, c := range []struct {
		uid, pid uint32
		size     int
		want     uint32
	}{
		{1001, outsider, 0, 0o666},
		{1001, outsider, 10, 0o666},
		{1001, member, 0, 0o2666},
		{1000, member, 0, 0o2666},
		{1000, outsider, 10, 0o666},
		{0, outsider, 0, 0o6666},
	} {
		h := newMount(t, Config{})
		h.creds = map[uint32]*Creds{member: {Groups: []uint32{5, 2000}}}
		other := *h
		other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
		other.m.left = meta.SessionLease
		ino, fh := other.create(meta.RootInode, "f")
		other.ok(other.write(ino, fh, 0, pattern(c.size)))
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{
			Valid: fuseproto.AttrMode | fuseproto.AttrUID | fuseproto.AttrGID, Mode: 0o6666, UID: 1000, GID: 2000}}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), UID: c.uid, GID: 1001, PID: c.pid, Flags: 1 | oTrunc}))
		if a := h.attr(ino); a.Mode != meta.ModeFile|uint64(c.want) || a.Size != 0 {
			t.Errorf("uid %d pid %d over %d bytes: mode %o size %d, want %o and 0", c.uid, c.pid, c.size, a.Mode&^meta.ModeType, a.Size, c.want)
		}
	}
}
