package fuse

import (
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"golang.org/x/sys/unix"
)

// maxDrops is the most drops a mount has in the kernel at once, each a thread asleep there while a
// READ or WRITE of its file is in hand.
const maxDrops = 64

// dropRetry is the wait before a drop the kernel refused goes again: its lock waits, as a grant without
// it could show old bytes.
const dropRetry = time.Second

// Dropper has the kernel drop files' pages beside the event loop. A thread that does so sleeps, whatever
// signal comes, until the daemon answered each READ and WRITE that holds one of the pages locked. A
// daemon killed meanwhile never finishes exiting, so no successor starts to answer them. So the
// descriptor holder makes the call while it holds the mount, and the daemon only without one, or with
// one of a release that knows no opDrop.
type Dropper struct {
	sock, key string
	// fd is a copy of the mount's device, kept until the process exits: a drop may be asked once the
	// daemon closed its own, whose number another file has by then, or while no descriptor is free.
	fd int
	// Held says that the holder's last hold of the mount landed and stands: under the key before that
	// may lie an earlier mount's descriptor.
	Held atomic.Bool
	idle chan *net.UnixConn
	sem  chan struct{}
	// Says is told why the mount's locks lack a part of their promise (sized), once each time that changes, "" once they lack none.
	Says func(why string)
	why  atomic.Pointer[string]
}

// NewDropper drops through the holder at sock, "" for none, which holds the mount under key.
func NewDropper(sock, key string) *Dropper {
	return &Dropper{sock: sock, key: key, fd: -1, idle: make(chan *net.UnixConn, maxDrops), sem: make(chan struct{}, maxDrops)}
}

// Attach takes a copy of dev, the device of the mount whose drops d makes, before the first of them.
func (d *Dropper) Attach(dev Device) (err error) {
	d.fd, err = unix.FcntlInt(uintptr(dev.Fd), unix.F_DUPFD_CLOEXEC, 0)
	return err
}

// Drop makes drop dr and calls done once the kernel holds no page from before it, or has ended the
// mount, with each error the kernel gives told to failed.
func (d *Dropper) Drop(dr fsclient.Drop, failed func(error), done func(fsclient.DropEnd)) {
	go func() {
		d.sem <- struct{}{}
		defer func() { <-d.sem }()
		if dr.Size > 0 {
			d.makes(opRaise, dr, failed)
			done(fsclient.DropSized)
			return
		}
		if gone := d.makes(opDrop, dr, failed); gone {
			done(fsclient.DropUnsized)
			return
		}
		done(d.sized(dr))
	}()
}

// makes makes dr's notifications, through the holder if that can, until the kernel took them, and reports whether the mount is gone.
func (d *Dropper) makes(op byte, dr fsclient.Drop, failed func(error)) (gone bool) {
	for !d.Held.Load() || d.asks(op, dr) != nil {
		err := notify(Device{Fd: d.fd}, op, dr)
		if gone = errors.Is(err, ErrGone); gone || err == nil {
			return gone
		}
		failed(err)
		time.Sleep(dropRetry)
	}
	return false
}

// notify writes what op asks of the kernel for dr.
func notify(dev Device, op byte, dr fsclient.Drop) error {
	if op == opRaise {
		if err := dev.Write(dr.AppendDrop(nil)); err != nil {
			return err
		}
		if err := dev.Write(dr.AppendRaise(nil)); err != nil {
			return err
		}
	}
	return dev.Write(dr.AppendDrop(nil))
}

// sized has the holder ask the kernel for the attributes of dr's file until it holds the size answered. Only the holder can: a thread of
// the daemon would wait for the daemon's answer, and hold its exit if it was killed meanwhile.
func (d *Dropper) sized(dr fsclient.Drop) fsclient.DropEnd {
	err := ErrHolder
	if d.Held.Load() {
		err = d.asks(opSize, dr)
	}
	switch {
	case err == nil:
		d.told("")
		return fsclient.DropSized
	case !d.Held.Load():
		d.told("it has no descriptor holder now (-holder)")
		return fsclient.DropUnsized
	case errors.Is(err, errUnsized):
		d.told("the descriptor holder could not ask the kernel for a file's size, most often for want of one of these: running as root with CAP_DAC_READ_SEARCH, in the PID namespace the mount was made in or one inside it, with the mount's path in its view")
		return fsclient.DropUnsized
	case errors.Is(err, errUntaken):
		return fsclient.DropUnsized
	case errors.Is(err, ErrHolder):
		d.told("the descriptor holder is of an older release: upgrade it")
		return fsclient.DropOld
	}
	return fsclient.DropUnsized
}

// told says once, each time it changes, why the mount's locks do not have the whole of their promise, "" if they do.
func (d *Dropper) told(why string) {
	if was := d.why.Swap(&why); d.Says != nil && (was == nil && why != "" || was != nil && *was != why) {
		d.Says(why)
	}
}

// asks has the holder do op for dr. A connection from before the holder's restart fails,
// and the next is tried, last a new one.
func (d *Dropper) asks(op byte, dr fsclient.Drop) error {
	for {
		c, pooled, err := d.conn()
		if err != nil {
			return err
		}
		_, _, err = exchange(c, op, string(appendDrop(nil, op, dr))+d.key, nil)
		if err == nil || errors.Is(err, errUnsized) || errors.Is(err, errUntaken) {
			select {
			case d.idle <- c:
			default:
				c.Close()
			}
			return err
		}
		c.Close()
		if !pooled || errors.Is(err, ErrHolder) {
			return err
		}
	}
}

// appendDrop appends dr as op's request names it, before the key: the inode, and for opSize the generation of its handle and the drop's token, for opRaise the
// size and the last byte.
func appendDrop(b []byte, op byte, dr fsclient.Drop) []byte {
	b = binary.LittleEndian.AppendUint64(b, dr.Ino)
	switch op {
	case opSize:
		b = binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(b, dr.Gen), dr.Token)
	case opRaise:
		b = append(binary.LittleEndian.AppendUint64(b, dr.Size), dr.Last)
	}
	return b
}

func decodeDrop(op byte, s string) (dr fsclient.Drop, key string, err error) {
	n := map[byte]int{opDrop: 8, opSize: 20, opRaise: 17}[op]
	if len(s) < n {
		return dr, "", ErrHolder
	}
	b := []byte(s[:n])
	dr.Ino = binary.LittleEndian.Uint64(b)
	switch op {
	case opSize:
		dr.Gen, dr.Token = binary.LittleEndian.Uint32(b[8:]), binary.LittleEndian.Uint64(b[12:])
	case opRaise:
		if dr.Size, dr.Last = binary.LittleEndian.Uint64(b[8:]), b[16]; dr.Size == 0 {
			return dr, "", ErrHolder
		}
	}
	return dr, s[n:], nil
}

// conn is a connection to the holder with no deadline, pooled if an earlier drop used it.
func (d *Dropper) conn() (c *net.UnixConn, pooled bool, err error) {
	select {
	case c = <-d.idle:
		return c, true, nil
	default:
	}
	if c, err = dial(d.sock); err != nil {
		return nil, false, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		c.Close()
		return nil, false, err
	}
	return c, false, nil
}

// drop does op, of the drops, for the file b names, on a copy of the device held under b's key.
func (h *Holder) drop(op byte, b string) error {
	dr, key, err := decodeDrop(op, b)
	if err != nil {
		return err
	}
	h.mu.Lock()
	fds, fd, err := h.held[key], -1, ErrHolder
	if len(fds) > 0 {
		fd, err = unix.FcntlInt(uintptr(fds[0]), unix.F_DUPFD_CLOEXEC, 0)
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if op == opSize {
		return askSize(key, dr)
	}
	return notify(Device{Fd: fd}, op, dr)
}

// sizeWait is how long the kernel is asked for a file's attributes while it takes no answer: as long as the mount's session may live unheard.
var sizeWait = time.Duration(lease.DefaultConfig.Window) * time.Microsecond

// errUnsized is a kernel that could not be asked for a file's attributes, errUntaken one that took no answer for sizeWait.
var (
	errUnsized = errors.New("fuse: the kernel could not be asked for the file's size")
	errUntaken = errors.New("fuse: the kernel took no size of the file")
)

// fileidInoGen is FILEID_INO64_GEN (include/linux/exportfs.h): an inode in two halves, the high one first, and its generation.
const fileidInoGen = 0x81

// askSize has the kernel of the mount at path ask the daemon for the attributes of dr's file, as often as it takes until it holds the
// size answered (fuseproto.SizeTaken). The handle names the inode alone: the process that asks for the lock has it open, so no LOOKUP is sent.
// The mount's root is open no longer than this, as an open one keeps the mount from being unmounted.
func askSize(path string, dr fsclient.Drop) error {
	dir, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Join(errUnsized, err)
	}
	defer unix.Close(dir)
	h := binary.NativeEndian.AppendUint32(nil, uint32(dr.Ino>>32))
	h = binary.NativeEndian.AppendUint32(h, uint32(dr.Ino))
	h = binary.NativeEndian.AppendUint32(h, dr.Gen)
	fd, err := unix.OpenByHandleAt(dir, unix.NewFileHandle(fileidInoGen, h), unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		return errors.Join(errUnsized, err)
	}
	defer unix.Close(fd)
	size := func(how int) (uint64, error) {
		var st unix.Statx_t
		for {
			err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|how, unix.STATX_SIZE, &st)
			if err != unix.EINTR {
				return st.Size, err
			}
		}
	}
	// The daemon tells this thread's requests from others' by the PID that the GETXATTR carries.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for err = unix.EINTR; err == unix.EINTR; {
		_, err = unix.Fgetxattr(dir, fuseproto.GrantXattr(dr.Ino, dr.Token), nil)
	}
	if err != unix.ENODATA {
		return errors.Join(errUnsized, err)
	}
	var taken fuseproto.SizeTaken
	before, err := size(unix.AT_STATX_DONT_SYNC)
	for end, pause := time.Now().Add(sizeWait), 50*time.Microsecond; err == nil; pause = min(2*pause, time.Millisecond) {
		var answer, after uint64
		if answer, err = size(unix.AT_STATX_FORCE_SYNC); err == nil {
			after, err = size(unix.AT_STATX_DONT_SYNC)
		}
		switch {
		case err != nil:
		case taken.Answered(before, answer, after):
			return nil
		case time.Now().After(end):
			return errUntaken
		}
		before = after
		time.Sleep(pause)
	}
	return errors.Join(errUnsized, err)
}
