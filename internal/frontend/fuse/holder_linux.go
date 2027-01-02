package fuse

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The holder protocol ("Daemon restart and upgrade"): one request and one answer per message on a
// SOCK_SEQPACKET Unix socket, each starting with holderVersion. A hold is the op, the key and the
// descriptors as SCM_RIGHTS, which replace any the key held; a take is the op and the key, answered
// with the descriptors the key holds, none if it holds none; a release is the op and the key, whose
// descriptors the holder closes; a list is the op alone, answered with each key held, in order,
// each ended by a NUL; a drop is the op, an inode number and the key, answered once the kernel of the
// mount held there dropped the file's pages (Dropper); a size is the op, an inode, its generation and the key, which is the
// mount's path, answered once that kernel holds the file's stored size (askSize); a raise is the op, an inode, a size, a byte and the key,
// a drop that raises the kernel's size too. A message the kernel cut short, of more descriptors than maxHeld
// or a longer key than the holder reads, is refused. The holder never parses what it holds.
const (
	holderVersion byte = 1
	opHold        byte = 'H'
	opTake        byte = 'T'
	opRelease     byte = 'R'
	opList        byte = 'L'
	opDrop        byte = 'D'
	opSize        byte = 'S'
	opRaise       byte = 'U'
	answerOK      byte = 0
	answerRefused byte = 1
	answerUnsized byte = 2
	answerUntaken byte = 3
)

// maxHeld is the most descriptors one key holds, under the kernel's SCM_MAX_FD of 253.
const maxHeld = 64

// ErrHolder is a holder that refused a request, or a peer that is not root.
var ErrHolder = errors.New("fuse: the descriptor holder refused")

// Holder keeps each mount's descriptors under its key, as opaque objects, for whichever root process
// asks for them back, so that a mount outlives the daemon that serves it.
type Holder struct {
	mu   sync.Mutex
	held map[string][]int
}

// NewHolder is a holder that holds nothing.
func NewHolder() *Holder { return &Holder{held: map[string][]int{}} }

// Listen is a SOCK_SEQPACKET Unix socket at path for Serve.
func Listen(path string) (*net.UnixListener, error) {
	return net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
}

// Serve answers the connections l accepts, each of a root peer, until l is closed.
func (h *Holder) Serve(l *net.UnixListener) error {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return err
		}
		go h.serve(c)
	}
}

func (h *Holder) serve(c *net.UnixConn) {
	defer c.Close()
	if rootPeer(c) != nil {
		return
	}
	b, oob := make([]byte, 4096), make([]byte, unix.CmsgSpace(4*maxHeld))
	for {
		n, oobn, flags, _, err := c.ReadMsgUnix(b, oob)
		if err != nil || n == 0 {
			return
		}
		fds, err := rights(oob[:oobn])
		if err != nil || flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 || n < 2 || b[0] != holderVersion {
			closeAll(fds)
			_, _ = c.Write([]byte{holderVersion, answerRefused})
			continue
		}
		key := string(b[2:n])
		switch b[1] {
		case opHold:
			h.mu.Lock()
			closeAll(h.held[key])
			h.held[key] = fds
			h.mu.Unlock()
			_, _ = c.Write([]byte{holderVersion, answerOK})
		case opTake:
			closeAll(fds)
			h.mu.Lock()
			_, _, err = c.WriteMsgUnix([]byte{holderVersion, answerOK}, rightsOf(h.held[key]), nil)
			h.mu.Unlock()
			if err != nil {
				return
			}
		case opRelease:
			closeAll(fds)
			h.mu.Lock()
			closeAll(h.held[key])
			delete(h.held, key)
			h.mu.Unlock()
			_, _ = c.Write([]byte{holderVersion, answerOK})
		case opDrop, opSize, opRaise:
			closeAll(fds)
			answer := answerOK
			switch err := h.drop(b[1], key); {
			case errors.Is(err, errUntaken):
				answer = answerUntaken
			case err != nil && b[1] == opSize: // Whatever it is: a refusal says that the holder knows no such request.
				answer = answerUnsized
			case err != nil:
				answer = answerRefused
			}
			_, _ = c.Write([]byte{holderVersion, answer})
		case opList:
			closeAll(fds)
			ans := []byte{holderVersion, answerOK}
			h.mu.Lock()
			for _, k := range slices.Sorted(maps.Keys(h.held)) {
				ans = append(append(ans, k...), 0)
			}
			h.mu.Unlock()
			_, _ = c.Write(ans)
		default:
			closeAll(fds)
			_, _ = c.Write([]byte{holderVersion, answerRefused})
		}
	}
}

// Hold hands fds to the holder at sock under key, replacing what it held there. The caller keeps
// its own copies.
func Hold(sock, key string, fds []int) error {
	c, err := HoldOpen(sock, key, fds)
	if err == nil {
		c.Close()
	}
	return err
}

// HoldOpen holds fds as Hold does and leaves the hold's connection open: a read of it ends once
// the holder closes it, as on a restart, after which it holds them no more.
func HoldOpen(sock, key string, fds []int) (*net.UnixConn, error) {
	if len(fds) == 0 || len(fds) > maxHeld {
		return nil, fmt.Errorf("fuse: %d descriptors to hold", len(fds))
	}
	c, err := dial(sock)
	if err != nil {
		return nil, err
	}
	if _, _, err := exchange(c, opHold, key, fds); err != nil {
		c.Close()
		return nil, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Take is a copy of each descriptor the holder at sock holds under key, none if it holds none.
func Take(sock, key string) ([]int, error) {
	fds, _, err := ask(sock, opTake, key, nil)
	return fds, err
}

// holderWait bounds a call to the holder: a mount whose state write failed waits for its release
// on the event loop.
const holderWait = 5 * time.Second

// Release has the holder at sock close what it holds under key, as once the mount is gone.
func Release(sock, key string) error {
	_, _, err := ask(sock, opRelease, key, nil)
	return err
}

// List is each key the holder at sock holds descriptors under, in order.
func List(sock string) ([]string, error) {
	_, b, err := ask(sock, opList, "", nil)
	if err != nil {
		return nil, err
	}
	keys := strings.Split(string(b), "\x00")
	return keys[:len(keys)-1], nil
}

func ask(sock string, op byte, key string, fds []int) ([]int, []byte, error) {
	c, err := dial(sock)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	return exchange(c, op, key, fds)
}

// dial connects to the holder at sock, a root peer, with holderWait to answer.
func dial(sock string) (*net.UnixConn, error) {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: sock, Net: "unixpacket"})
	if err != nil {
		return nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	if err := c.SetDeadline(time.Now().Add(holderWait)); err != nil {
		c.Close()
		return nil, err
	}
	if err := rootPeer(c); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func exchange(c *net.UnixConn, op byte, key string, fds []int) ([]int, []byte, error) {
	if _, _, err := c.WriteMsgUnix(append([]byte{holderVersion, op}, key...), rightsOf(fds), nil); err != nil {
		return nil, nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	b, oob := make([]byte, 1<<16), make([]byte, unix.CmsgSpace(4*maxHeld))
	n, oobn, flags, _, err := c.ReadMsgUnix(b, oob)
	if err != nil {
		return nil, nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	got, err := rights(oob[:oobn])
	if n == 2 && b[0] == holderVersion && op == opSize && (b[1] == answerUnsized || b[1] == answerUntaken) {
		closeAll(got)
		return nil, nil, map[byte]error{answerUnsized: errUnsized, answerUntaken: errUntaken}[b[1]]
	}
	if err != nil || flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 || n < 2 || b[0] != holderVersion || b[1] != answerOK || n > 2 && op != opList {
		closeAll(got)
		return nil, nil, ErrHolder
	}
	return got, b[2:n], nil
}

// rootPeer checks that c's peer runs as root, by SO_PEERCRED: a descriptor is the whole filesystem.
func rootPeer(c *net.UnixConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	cerr := raw.Control(func(fd uintptr) { cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	if cerr != nil {
		return cerr
	}
	if err != nil {
		return err
	}
	if cred.Uid != 0 {
		return fmt.Errorf("%w: peer pid %d runs as uid %d", ErrHolder, cred.Pid, cred.Uid)
	}
	return nil
}

func rightsOf(fds []int) []byte {
	if len(fds) == 0 {
		return nil
	}
	return unix.UnixRights(fds...)
}

// rights is the descriptors oob's SCM_RIGHTS messages carry. If any message fails, it closes
// those of every other, since the kernel installed them all.
func rights(oob []byte) ([]int, error) {
	var fds []int
	var failed error
	for len(oob) > 0 {
		h, data, rest, err := unix.ParseOneSocketControlMessage(oob)
		if err != nil {
			failed = err
			break
		}
		got, err := unix.ParseUnixRights(&unix.SocketControlMessage{Header: h, Data: data})
		if err != nil {
			failed = err
		}
		fds, oob = append(fds, got...), rest
	}
	if failed != nil {
		closeAll(fds)
		return nil, failed
	}
	return fds, nil
}

func closeAll(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

// NewState is a memfd holding st, which the holder keeps beside the mount's /dev/fuse descriptor.
func NewState(st *State) (int, error) {
	fd, err := unix.MemfdCreate("rock-solid-mount", unix.MFD_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("fuse: memfd: %w", err)
	}
	if err := firstState(fd, st); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func firstState(fd int, st *State) error {
	if err := pwriteState(fd, AppendState(nil, st), int64(st.Seq%2)*stateSlot); err != nil {
		return fmt.Errorf("fuse: memfd: %w", err)
	}
	return nil
}

// State is the mount's state memfd, made on the first call after the kernel's INIT, which the
// daemon keeps open and rewrites before each reply that changes it.
func (d *Daemon) State() (int, error) {
	if d.state < 0 {
		fd, err := d.memfd, error(nil)
		if fd >= 0 {
			err = firstState(fd, d.current())
		} else {
			fd, err = NewState(d.current())
		}
		if err != nil {
			return -1, err
		}
		d.state, d.sbuf = fd, AppendState(d.sbuf[:0], &d.st)
	}
	return d.state, nil
}
