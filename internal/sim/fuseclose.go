package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

// Close sends FLUSH and waits for it (fuse_flush, file.c), then RELEASE, which it does not wait for
// (fuse_release, file.c); a daemon answering FLUSH with ENOSYS gets none again.
func (p *Process) Close() {
	p.start([OpWords]uint64{FileClose | p.held()})
	h := p.file
	p.file, h.in.opens = nil, h.in.opens-1
	p.m.closing[h.fh] = true
	release := func(errno int32) {
		p.m.send(&fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: h.in.id, PID: p.client, Fh: h.fh, Flags: h.flags},
			func(int32, []byte) error {
				delete(p.m.closing, h.fh)
				return nil
			})
		p.finish([OpWords]uint64{uint64(errno)})
	}
	if p.m.noFlush {
		release(0)
		return
	}
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: h.in.id, PID: p.client, Fh: h.fh, LockOwner: p.owner()}, func(errno int32, _ []byte) error {
		if errno == enosys {
			p.m.noFlush, errno = true, 0
		}
		release(errno)
		return nil
	})
}

// CloseSilent sends RELEASE with no FLUSH, as the last munmap of a file whose descriptor is closed
// does (fuse_vma_close, file.c, writes the pages back first), and a close in an io_uring's own table.
// Unlike a real one it stays busy past the RELEASE's reply, until EndClose.
func (p *Process) CloseSilent() {
	p.start([OpWords]uint64{FileClose | p.held()})
	h := p.file
	p.file, h.in.opens = nil, h.in.opens-1
	p.m.closing[h.fh] = true
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: h.in.id, PID: p.client, Fh: h.fh, Flags: h.flags},
		func(int32, []byte) error {
			delete(p.m.closing, h.fh)
			p.released = h.fh
			return nil
		})
}

// Released is the file handle of a CloseSilent whose RELEASE was answered, 0 for none.
func (p *Process) Released() uint64 { return p.released }

// EndClose ends that close, once the daemon committed what the file still owed or lost it. Its
// history says it returned only if kept: a loss then has nobody to be told.
func (p *Process) EndClose(kept bool) {
	p.released, p.busy, p.Errno = 0, false, 0
	if kept {
		p.finish([OpWords]uint64{})
	}
}
