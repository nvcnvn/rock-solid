package fuse

import (
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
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
func (d *Dropper) Drop(dr fsclient.Drop, failed func(error), done func()) {
	go func() {
		d.sem <- struct{}{}
		defer func() { <-d.sem }()
		for !d.Held.Load() || d.asks(dr) != nil {
			err := Device{Fd: d.fd}.drop(dr)
			if err == nil || errors.Is(err, ErrGone) {
				break
			}
			failed(err)
			time.Sleep(dropRetry)
		}
		done()
	}()
}

// drop writes each of dr's notifications.
func (d Device) drop(dr fsclient.Drop) error {
	for b := dr.AppendDrop(nil); len(b) > 0; {
		n := binary.LittleEndian.Uint32(b)
		if err := d.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// asks has the holder make drop dr. A connection from before the holder's restart fails,
// and the next is tried, last a new one.
func (d *Dropper) asks(dr fsclient.Drop) error {
	op, body := opDrop, binary.LittleEndian.AppendUint64(nil, dr.Ino)
	if dr.Size > 0 {
		op, body = opRaise, binary.LittleEndian.AppendUint64(body, dr.Size)
	}
	for {
		c, pooled, err := d.conn()
		if err != nil {
			return err
		}
		_, _, err = exchange(c, op, string(body)+d.key, nil)
		if err == nil {
			select {
			case d.idle <- c:
			default:
				c.Close()
			}
			return nil
		}
		c.Close()
		if !pooled || errors.Is(err, ErrHolder) {
			return err
		}
	}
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

// drop makes the drop b names, an inode, for an opRaise the size, and the mount's key, on a copy of the device held under it.
func (h *Holder) drop(op byte, b string) error {
	var dr fsclient.Drop
	fields := []*uint64{&dr.Ino}
	if op == opRaise {
		fields = append(fields, &dr.Size)
	}
	for _, v := range fields {
		if len(b) < 8 {
			return ErrHolder
		}
		*v, b = binary.LittleEndian.Uint64([]byte(b[:8])), b[8:]
	}
	h.mu.Lock()
	fds, fd, err := h.held[b], -1, ErrHolder
	if len(fds) > 0 {
		fd, err = unix.FcntlInt(uintptr(fds[0]), unix.F_DUPFD_CLOEXEC, 0)
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return Device{Fd: fd}.drop(dr)
}
