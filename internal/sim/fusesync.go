package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

// Fsync sends FSYNC (fuse_fsync, file.c); a daemon answering ENOSYS gets none again.
func (p *Process) Fsync() { p.sync(0) }

// Fdatasync sends FSYNC as fdatasync(2), msync(2) and a write through O_DSYNC do.
func (p *Process) Fdatasync() { p.sync(fuseproto.FsyncFdatasync) }

func (p *Process) sync(flags uint32) {
	p.start([OpWords]uint64{FileFsync | p.held()})
	if p.m.noFsync {
		p.finish([OpWords]uint64{})
		return
	}
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: p.file.in.id, PID: p.client, Fh: p.file.fh, OpFlags: flags}, func(errno int32, _ []byte) error {
		if errno == enosys {
			p.m.noFsync, errno = true, 0
		}
		p.finish([OpWords]uint64{uint64(errno)})
		return nil
	})
}
