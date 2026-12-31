package sim

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// fcntl lock types and the end of a lock of the whole file (OFFSET_MAX).
const (
	fWrlck    = 1
	fUnlck    = 2
	offsetMax = 1<<63 - 1
	enolck    = 37
	eintr     = 4
)

// Lock asks the daemon for an fcntl write lock of the whole file, waiting for it, or with write
// unset lets go of the process's lock: F_SETLKW and F_SETLK as fuse_setlk (file.c) sends them,
// the kernel keeping no posix lock of its own once the daemon takes FUSE_POSIX_LOCKS. The lock
// owner is the process's, which its FLUSH names too (fuse_lock_owner_id). The model runs no
// kernel-local lock: a mount whose daemon refused FUSE_POSIX_LOCKS panics.
func (p *Process) Lock(write bool) {
	if !p.m.posixLocks {
		panic("sim: a lock on a mount without FUSE_POSIX_LOCKS")
	}
	typ, op := uint32(fUnlck), fuseproto.OpSetlk
	if write {
		typ, op = fWrlck, fuseproto.OpSetlkw
	}
	p.start([OpWords]uint64{FileLock | p.held(), uint64(typ)})
	h := p.file
	r := &fuseproto.Request{Opcode: op, NodeID: h.in.id, PID: p.client, Fh: h.fh, LockOwner: p.owner(),
		Lock: fuseproto.Lock{End: offsetMax, Type: typ, PID: p.client}}
	var reply func(errno int32, _ []byte) error
	reply = func(errno int32, _ []byte) error {
		switch {
		case errno == enosys:
			errno = enolck
		case errno == eintr && p.m.adv != nil:
			// fuse_setlk (file.c) turns EINTR into ERESTARTSYS: the signal's SA_RESTART handler
			// restarts the call, as a new request.
			p.m.send(r, reply)
			return nil
		}
		if errno == 0 {
			h.locked = write
		}
		p.finish([OpWords]uint64{uint64(errno)})
		return nil
	}
	p.m.send(r, reply)
}

// owner is the process's lock owner.
func (p *Process) owner() uint64 { return uint64(p.client) + 1 }

// Append writes data at the end of the file as the kernel holds it, as a write through a handle
// opened O_APPEND does: fuse_cache_write_iter takes the size under the inode lock
// (generic_write_checks) and, without writeback_cache, fetches no attributes first, so the end is
// the size the last reply or the node's own write gave, however long ago. Appends of one mount wait
// for each other, as the inode lock makes them; a plain write of the file is not held behind one.
func (p *Process) Append(data []byte) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileAppend | p.held(), 0, uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.whenFree(func() { p.write(int64(p.file.in.size), data) })
}

// whenFree runs f, an append's, once no other append of the file holds the inode lock.
func (p *Process) whenFree(f func()) {
	in := p.file.in
	if in.appending {
		p.m.block(func() { p.whenFree(f) })
		return
	}
	in.appending, p.appending = true, true
	f()
}

// AttrDrop is when, on the history's clock, the kernel last discarded an attribute answer this
// process waited for that would have changed the size it holds, or with auto_inval_data the mtime:
// one to a request sent before a write on the mount completed (attr_version), or any while a write
// there ran past the size it held (FUSE_I_SIZE_UNSTABLE). A read of the process's after it may stop
// at the size from before, or serve pages the answer would have dropped; 0 when it never did.
func (p *Process) AttrDrop() core.Tick { return p.attrDrop }
