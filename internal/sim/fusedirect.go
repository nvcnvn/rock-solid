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

// EFAULT is what a call with a bad buffer fails with.
const EFAULT = 14

// Undoing reports whether the SETATTR process pid waits for is the kernel's own, after a write call that
// failed, whether a daemon adopted the mount since the call began, and whether an io_uring made that call:
// /proc/<pid>/syscall then shows io_uring_enter, which is no more a write than an ftruncate.
func (m *Mount) Undoing(pid uint32) (adopted, ring, undoing bool) {
	u, undoing := m.undoing[pid]
	return undoing && u.resends != m.resends, u.ring, undoing
}

// AppendDirect is Append with O_DIRECT, in WRITEs of at most n bytes (sendDirect); through a direct handle it is
// libaio's, as Linux sends a pwrite's one by one there and undoes none.
func (p *Process) AppendDirect(data []byte, n int) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileAppend | p.held(), 0, uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.whenFree(func() {
		p.wdata, p.wbase, p.written = data, int64(p.file.in.size), 0
		p.sendDirect(n, openDirect)
	})
}

// WriteSynced is Write with O_DSYNC by an io_uring, in WRITEs of at most n bytes, which no FSYNC follows: its
// bytes are durable once it returns. Through a cached handle it has O_DIRECT too (sendDirect,
// fuse_aio_complete). Through a direct one it has not, and Linux before 6.13 sends its WRITEs one by one, as
// a pwrite's, and undoes none. Linux makes a call with O_DIRECT past the size wait, under the inode lock, and
// sends an FSYNC after it; here it does neither, which asks more of the daemon.
func (p *Process) WriteSynced(off int64, data []byte, n int) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileWrite | p.held(), uint64(off), uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.wdata, p.wbase, p.written, p.syncing = data, off, 0, true
	switch {
	case !p.file.direct:
		p.sendDirect(n, openDirect|openDsync)
	case p.m.k.undoesRing():
		p.sendDirect(n, openDsync)
	default:
		p.writeDirect(int64(n), openDsync)
	}
}

// sendDirect is fuse_direct_IO (file.c) through a daemon that took FUSE_ASYNC_DIO: it sends every
// WRITE of the call at once, each of at most n bytes, which stands for max_write, and waits for all,
// the caller holding the inode lock if the call appends. One that fails fails the call
// (fuse_get_res_by_io), and if it was to grow the file the kernel then sets the size to the one it
// holds (fuse_do_truncate). So does a call that fails before any WRITE is sent, as of a bad buffer, for
// an n of 0.
func (p *Process) sendDirect(n int, flags uint32) {
	in, h, data := p.file.in, p.file, p.wdata
	grows := uint64(p.wbase)+uint64(len(data)) > in.size
	drop := func(after bool) {
		first, last := p.wbase/PageSize, (p.wbase+int64(len(data))-1)/PageSize
		if h.direct {
			first, last = p.m.k.directDrops(p.wbase, int64(len(data)), p.written, after)
		}
		in.invalidate(first, last)
	}
	drop(false)
	left, failed, began := 0, int32(0), p.m.resends
	fail := func() {
		if !grows {
			p.finishWrite(failed)
			return
		}
		p.m.undoing[p.client] = undo{p.syncing, began}
		p.setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: h.fh, Size: in.size}, func(int32) {
			delete(p.m.undoing, p.client)
			p.finishWrite(failed)
		})
	}
	if n == 0 {
		failed = EFAULT
		fail()
		return
	}
	for off := 0; off < len(data); off += n {
		b := data[off:min(off+n, len(data))]
		left++
		if h.direct {
			p.sendsDirect()
		}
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
			if failed == 0 {
				p.written = int64(len(data))
			}
			drop(true)
			if failed != 0 {
				fail()
				return err
			}
			p.finishWrite(0)
			return err
		})
	}
}

// sendsDirect notes the WRITE p is about to send through a direct handle for History.ReadBack.
func (p *Process) sendsDirect() {
	drops := func(after bool) bool {
		first, last := p.m.k.directDrops(0, 1, 1, after)
		return first <= last
	}
	w := lastWrite{unique: p.m.unique + 2}
	if drops(false) {
		w.from = p.m.hist.ops[p.op].Invoke
	}
	if !drops(true) {
		p.m.hist.writes(p.op, w)
	}
}
