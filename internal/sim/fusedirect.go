package sim

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// openDirect is O_DIRECT, as x86 numbers it.
const openDirect = 0o40000

// EFAULT is what a call with a bad buffer fails with.
const EFAULT = 14

// Undoing reports whether the SETATTR process pid waits for is the kernel's own, within the write call
// that failed, as /proc/<pid>/syscall shows.
func (m *Mount) Undoing(pid uint32) bool { return m.undoing[pid] }

// AppendDirect is Append with O_DIRECT, through a daemon that took FUSE_ASYNC_DIO: fuse_direct_IO
// (file.c) sends every WRITE of the call at once, each of at most n bytes, which stands for max_write,
// and waits for all, holding the inode lock, as the call grows the file. One that fails fails the call
// (fuse_get_res_by_io), and the kernel then sets the size to the one it holds (fuse_do_truncate). So
// does a call that fails before any WRITE is sent, as of a bad buffer, for an n of 0.
func (p *Process) AppendDirect(data []byte, n int) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileAppend | p.held(), 0, uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.whenFree(func() {
		in, h := p.file.in, p.file
		p.wdata, p.wbase, p.written = data, int64(in.size), 0
		drop := func() { in.invalidate(p.wbase/PageSize, (p.wbase+int64(len(data))-1)/PageSize) }
		drop()
		left, failed := 0, int32(0)
		undo := func() {
			p.m.undoing[p.client] = true
			p.setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: h.fh, Size: in.size}, func(int32) {
				delete(p.m.undoing, p.client)
				p.finishWrite(failed)
			})
		}
		if n == 0 {
			failed = EFAULT
			undo()
			return
		}
		for off := 0; off < len(data); off += n {
			b := data[off:min(off+n, len(data))]
			left++
			p.m.send(&fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(p.wbase) + uint64(off),
				Size: uint32(len(b)), Flags: h.flags | openDirect, Data: b}, func(errno int32, body []byte) error {
				size, err := fuseproto.DecodeWrite(body)
				switch {
				case errno != 0:
					err = nil
				case err != nil || int(size) != len(b):
					errno = eio
				}
				if failed == 0 {
					failed = errno
				}
				if left--; left > 0 {
					return err
				}
				if failed == 0 {
					p.written = int64(len(data))
					drop()
					p.finishWrite(0)
					return err
				}
				undo()
				return err
			})
		}
	})
}
