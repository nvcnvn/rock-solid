package sim

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Kernel is a Linux release whose fs/fuse a simulated mount plays (Kernel.Mount): the FUSE minor
// and the INIT flags it offers, and each rule of the model that differs among the releases here,
// switched on the release and naming the commit that changed it. Every other rule is the same in
// all of them. Each is its line's last stable release, or a line's first where a rule changed
// within the line.
type Kernel struct {
	Name           string
	release, minor uint32
	flags          uint64
}

func release(major, minor, patch uint32) uint32 { return major<<20 | minor<<12 | patch }

// offered are the INIT flags the codec names that every release here offers (fuse_new_init,
// inode.c); FUSE_INIT_EXT came with 5.17 (53db28933e95), FUSE_HAS_RESEND with 6.9 (760eac73f9f6)
// and FUSE_REQUEST_TIMEOUT with 6.15 (0f6439f61a6e). FUSE_OVER_IO_URING is offered only when the
// enable_uring parameter is set, which it is not by default.
const offered = fuseproto.FlagAsyncRead | fuseproto.FlagPosixLocks | fuseproto.FlagBigWrites |
	fuseproto.FlagFlockLocks | fuseproto.FlagAutoInvalData | fuseproto.FlagDoReaddirplus | fuseproto.FlagAsyncDIO |
	fuseproto.FlagWritebackCache | fuseproto.FlagParallelDirops | fuseproto.FlagMaxPages

const (
	ext      = offered | fuseproto.FlagInitExt
	resend   = ext | fuseproto.FlagHasResend
	timeouts = resend | fuseproto.FlagRequestTimeout
)

// The releases the simulated kernel plays.
var (
	Linux7_3   = Kernel{"7.3.8", release(7, 3, 8), 46, timeouts}
	Linux6_18  = Kernel{"6.18.67", release(6, 18, 67), 45, timeouts}
	Linux6_12  = Kernel{"6.12.121", release(6, 12, 121), 41, resend}
	Linux6_12a = Kernel{"6.12", release(6, 12, 0), 41, resend}
	Linux6_6   = Kernel{"6.6.164", release(6, 6, 164), 39, ext}
	Linux6_1   = Kernel{"6.1.194", release(6, 1, 194), 37, ext}
	Linux5_15  = Kernel{"5.15.227", release(5, 15, 227), 34, offered}
	// RHEL9 is CentOS Stream 9's kernel, a 5.14 whose fs/fuse took backports up to FUSE 7.37
	// but not 484ce65715b0 or d347739a0e76, so the rules see it as 5.14.
	RHEL9 = Kernel{"RHEL 9 (5.14)", release(5, 14, 0), 37, ext}
)

// Supported are the releases of the lines the operator guide supports, Linux 6.12 and later, that
// each seeded run draws from.
var Supported = []Kernel{Linux7_3, Linux6_18, Linux6_12, Linux6_12a}

// Older are long-term lines below the supported minimum that Kubernetes nodes run, drawn only for
// exploration: a failure only they show is a finding about that kernel, not a daemon bug.
var Older = []Kernel{Linux6_6, Linux6_1, Linux5_15, RHEL9}

// since reports whether k has a change mainline took at release first, or its stable line took
// at the point release backports names for it.
func (k Kernel) since(first uint32, backports ...uint32) bool {
	if k.release >= first {
		return true
	}
	for _, b := range backports {
		if k.release>>12 == b>>12 && k.release >= b {
			return true
		}
	}
	return false
}

// Resends reports whether the kernel takes FUSE_NOTIFY_RESEND (760eac73f9f6, 6.9), which a daemon
// adopting a mount needs; before it fuse_notify fails the write with EINVAL.
func (k Kernel) Resends() bool { return k.since(release(6, 9, 0)) }

// Mount mounts a FUSE filesystem on kernel k whose CLOCK_BOOTTIME is now, recording its processes'
// operations in h. Its first request is INIT; a process's operation waits for INIT's reply.
func (k Kernel) Mount(now func() core.Tick, h *History) *Mount {
	// fuse_conn_init (inode.c) starts attr_version at 1, as a request sent at 0 has its reply's attributes taken unchecked.
	m := &Mount{k: k, attrVersion: 1, now: now, hist: h, replies: map[uint64]func(int32, []byte) error{}, closing: map[uint64]bool{}, undoing: map[uint32]bool{},
		dentries: map[string]dentry{}, inodes: map[uint64]*inode{}}
	m.send(&fuseproto.Request{Opcode: fuseproto.OpInit, Init: fuseproto.InitIn{Major: 7, Minor: k.minor, MaxReadahead: 128 << 10,
		Flags: k.flags}}, m.initReply)
	return m
}

// cutsAtShortRead reports whether a short READ sent at attribute version sent may cut the size
// of a node whose attributes are at version now (fuse_read_update_size, file.c): if none changed
// since, as 484ce65715b0 (5.16, 5.15.109) has it; before, only at the very version, which a change
// to any other node of the mount since moves past.
func (k Kernel) cutsAtShortRead(sent, now uint64) bool {
	if k.since(release(5, 16, 0), release(5, 15, 109)) {
		return sent >= now
	}
	return sent == now
}

// bumpsAtWrite reports whether a write's completion that wrote written bytes moves the node's
// attribute version (fuse_write_update_attr, file.c): always since d347739a0e76 (5.16), before
// only when it wrote some.
func (k Kernel) bumpsAtWrite(written int64) bool {
	return written > 0 || k.since(release(5, 16, 0))
}

// directDrops is the pages a direct write of n bytes at off that wrote written drops: before
// its WRITEs since 80e4f25262f9 (6.6), and after them, if any byte was written, since
// b359af8275a9 (6.19, 6.18.3, 6.12.64, 6.6.120), only the pages written over since 2b0408d0284f
// (7.2). A range of first past last drops nothing.
func (k Kernel) directDrops(off, n, written int64, after bool) (first, last int64) {
	switch {
	case !after && k.since(release(6, 6, 0)):
		return off / PageSize, (off + n - 1) / PageSize
	case !after || written == 0 || !k.since(release(6, 19, 0), release(6, 18, 3), release(6, 12, 64), release(6, 6, 120)):
		return 1, 0
	case k.since(release(7, 2, 0)):
		n = written
	}
	return off / PageSize, (off + n - 1) / PageSize
}

// undoesRing reports whether an io_uring's write through a direct handle goes through fuse_direct_IO without
// O_DIRECT too, which truncates the file after one past the size that failed (fuse_direct_write_iter, file.c):
// 6.13 stopped asking for the flag.
func (k Kernel) undoesRing() bool { return k.since(release(6, 13, 0)) }

// keepsFailedWrite reports whether a WRITE that failed or came back short leaves the pages it
// filled whole uptodate, holding bytes the daemon did not take: 1a061c554253 (7.3) stopped
// clearing them, as a mapped page must never be not uptodate.
func (k Kernel) keepsFailedWrite() bool { return k.since(release(7, 3, 0)) }

// copies64 reports whether copy_file_range sends COPY_FILE_RANGE_64 first, falling back to
// COPY_FILE_RANGE on ENOSYS (7a37f55af7af, 6.18).
func (k Kernel) copies64() bool { return k.since(release(6, 18, 0)) }
