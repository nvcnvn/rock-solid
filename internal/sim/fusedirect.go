package sim

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// O_DIRECT, as x86 numbers it, and O_DSYNC.
const (
	openDirect = 0o40000
	openDsync  = 0o10000
)

// AppendDirect is Append with O_DIRECT, in WRITEs of at most n bytes (sendDirect).
func (p *Process) AppendDirect(data []byte, n int) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileAppend | p.held(), 0, uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.whenFree(func() {
		p.wdata, p.wbase, p.written = data, int64(p.file.in.size), 0
		p.sendDirect(n, openDirect)
	})
}

// WriteSynced is Write with O_DIRECT|O_DSYNC by an io_uring or libaio, in WRITEs of at most n bytes
// (sendDirect), which no FSYNC follows (fuse_aio_complete): its bytes are durable once it returns.
func (p *Process) WriteSynced(off int64, data []byte, n int) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileWrite | p.held(), uint64(off), uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.wdata, p.wbase, p.written, p.syncing = data, off, 0, true
	p.sendDirect(n, openDirect|openDsync)
}

// sendDirect is fuse_direct_IO (file.c) through a daemon that took FUSE_ASYNC_DIO: it sends every
// WRITE of the call at once, each of at most n bytes, which stands for max_write, and waits for all,
// holding the inode lock if the call grows the file. One that fails fails the call
// (fuse_get_res_by_io), and if it was to grow the file the kernel then sets the size to the one it
// holds (fuse_do_truncate).
func (p *Process) sendDirect(n int, flags uint32) {
	in, h, data := p.file.in, p.file, p.wdata
	grows := uint64(p.wbase)+uint64(len(data)) > in.size
	drop := func() { in.invalidate(p.wbase/PageSize, (p.wbase+int64(len(data))-1)/PageSize) }
	drop()
	left, failed := 0, int32(0)
	for off := 0; off < len(data); off += n {
		b := data[off:min(off+n, len(data))]
		left++
		p.m.send(&fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(p.wbase) + uint64(off),
			Size: uint32(len(b)), Flags: h.flags | flags, Data: b}, func(errno int32, body []byte) error {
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
			drop()
			switch {
			case failed == 0:
				p.written = int64(len(data))
				p.finishWrite(0)
			case grows:
				p.Undoes = in.size + 1
				p.setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: h.fh, Size: in.size}, func(int32) {
					p.Undoes = 0
					p.finishWrite(failed)
				})
			default:
				p.finishWrite(failed)
			}
			return err
		})
	}
}
