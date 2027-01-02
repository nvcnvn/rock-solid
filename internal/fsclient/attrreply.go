package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// timeouts are the cache times of an entry and the attributes of ino, of mode, none reaching past
// the session lease, and those of a file whose size fails (sizeless) none: the kernel would take
// the size from them without a GETATTR to fail.
func (m *Machine) timeouts(ino, mode uint64) (entry, attr timeout) {
	t := m.cacheFor()
	if m.node(ino).owed || m.unreported.of(ino) != nil || m.untold(m.node(ino), ino) {
		t = 0
	}
	a := timeout{uint64(t) / 1_000_000, uint32(uint64(t)%1_000_000) * 1000}
	if t > 0 {
		m.node(ino).given = m.seq
	}
	if mode&meta.ModeType == meta.ModeFile && !m.plant.entryCached {
		return timeout{}, a
	}
	return a, a
}

// cacheFor is how long the kernel may cache what a reply gives now, and the machine an inode's xattrs read now.
func (m *Machine) cacheFor() core.Tick {
	if m.cfg.Strict {
		return 0
	}
	if m.plant.attrPastLease {
		return cacheTime
	}
	return min(cacheTime, remaining(m.left*bootSlowest/1000, leaseSlack))
}

// remaining is the time from now to end, 0 once it passed.
func remaining(end, now core.Tick) core.Tick {
	if end > now {
		return end - now
	}
	return 0
}

// timeout is a cache time as FUSE gives it, in seconds and nanoseconds.
type timeout struct {
	sec  uint64
	nsec uint32
}

// cacheTime is an entry's and attributes' cache time, and leaseSlack what a timeout keeps from
// the lease's end, which the timeout counts from the pass's clock reading: the kernel rounds it up
// to a whole jiffy and trusts it through that jiffy, so up to two ticks past it, 20 ms at the
// lowest HZ. The kernel counts it from when the requesting thread wakes after the reply, which
// scheduling delay or a CFS quota can put up to 100 ms later; no constant here bounds that, the
// lease.HiddenSuspend (1.05 s) the session's holder takes off the lease absorbs it. bootSlowest, in
// thousandths, is the slowest CLOCK_BOOTTIME runs against CLOCK_MONOTONIC_RAW, which a time daemon
// slews at most 22.6% slow: the lease's time left counts the raw clock's ticks as boot ticks when
// that clock ends it first, and the kernel counts a timeout in jiffies, at CLOCK_BOOTTIME's slewed rate.
const (
	cacheTime   core.Tick = 1_000_000
	leaseSlack  core.Tick = 25_000
	bootSlowest core.Tick = 774
)

func split(t int64) (uint64, uint32) {
	s, ns := t/1e9, t%1e9
	if ns < 0 {
		s, ns = s-1, ns+1e9
	}
	return uint64(s), uint32(ns)
}

func fuseAttr(ino uint64, a *meta.Attr) fuseproto.Attr {
	f := fuseproto.Attr{Ino: ino, Size: a.Size, Blocks: (a.Size + 511) / 512, Mode: uint32(a.Mode), Nlink: uint32(a.Nlink), UID: uint32(a.UID), GID: uint32(a.GID), Blksize: core.BlockSize}
	switch {
	case device(a.Mode):
		f.Size, f.Blocks, f.Rdev = 0, 0, uint32(a.Size)
	case a.Mode&meta.ModeType == meta.ModeFile:
		end := min(a.Size, a.AllocEnd*core.ChunkSize)
		f.Blocks = (end - (min(a.HoleHi*core.ChunkSize, end) - min(a.HoleLo*core.ChunkSize, end)) + 511) / 512
	}
	f.Atime, f.AtimeNsec = split(a.Atime)
	f.Mtime, f.MtimeNsec = split(a.Mtime)
	f.Ctime, f.CtimeNsec = split(a.Ctime)
	return f
}

// generation is the generation the kernel holds of ino, which a file handle carries beside the ID, is the volume's: IDs are never reused
// within a volume, but every volume numbers its first files alike. The kernel wants the root's to be
// 0, and one that changes under an inode it holds makes the inode bad (fuse_iget, fs/fuse/inode.c).
func (m *Machine) generation(ino uint64) uint64 {
	if !m.cfg.Exported || ino == meta.RootInode {
		return 0
	}
	return uint64(m.cfg.Volume)
}

// entry is ino's entry with attributes a, given to the kernel after the request's lookup counted.
func (m *Machine) entry(ino uint64, a *meta.Attr) fuseproto.Entry {
	m.dropping(m.node(ino), a, 1)
	ev, av := m.timeouts(ino, a.Mode)
	return fuseproto.Entry{NodeID: ino, Generation: m.generation(ino), EntryValid: ev.sec, EntryValidNsec: ev.nsec, AttrValid: av.sec, AttrValidNsec: av.nsec, Attr: fuseAttr(ino, a)}
}
