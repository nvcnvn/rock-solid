package fuse

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// The holder protocol ("Daemon restart and upgrade"): one request and one answer per message on a
// SOCK_SEQPACKET Unix socket, each starting with holderVersion. A hold is the op, the key and the
// descriptors as SCM_RIGHTS, which replace any the key held; a take is the op and the key, answered
// with the descriptors the key holds, none if it holds none. The holder never parses what it holds.
const (
	holderVersion byte = 1
	opHold        byte = 'H'
	opTake        byte = 'T'
	answerOK      byte = 0
	answerRefused byte = 1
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
		n, oobn, _, _, err := c.ReadMsgUnix(b, oob)
		if err != nil || n == 0 {
			return
		}
		fds, err := rights(oob[:oobn])
		if err != nil || n < 2 || b[0] != holderVersion {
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
		default:
			closeAll(fds)
			_, _ = c.Write([]byte{holderVersion, answerRefused})
		}
	}
}

// Hold hands fds to the holder at sock under key, replacing what it held there. The caller keeps
// its own copies.
func Hold(sock, key string, fds []int) error {
	if len(fds) == 0 || len(fds) > maxHeld {
		return fmt.Errorf("fuse: %d descriptors to hold", len(fds))
	}
	_, err := ask(sock, opHold, key, fds)
	return err
}

// Take is a copy of each descriptor the holder at sock holds under key, none if it holds none.
func Take(sock, key string) ([]int, error) { return ask(sock, opTake, key, nil) }

func ask(sock string, op byte, key string, fds []int) ([]int, error) {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: sock, Net: "unixpacket"})
	if err != nil {
		return nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	defer c.Close()
	if err := rootPeer(c); err != nil {
		return nil, err
	}
	if _, _, err := c.WriteMsgUnix(append([]byte{holderVersion, op}, key...), rightsOf(fds), nil); err != nil {
		return nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	b, oob := make([]byte, 16), make([]byte, unix.CmsgSpace(4*maxHeld))
	n, oobn, _, _, err := c.ReadMsgUnix(b, oob)
	if err != nil {
		return nil, fmt.Errorf("fuse: the descriptor holder: %w", err)
	}
	got, err := rights(oob[:oobn])
	if err != nil || n != 2 || b[0] != holderVersion || b[1] != answerOK {
		closeAll(got)
		return nil, ErrHolder
	}
	return got, nil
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

// rights is the descriptors oob's SCM_RIGHTS messages carry.
func rights(oob []byte) ([]int, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for i := range msgs {
		got, err := unix.ParseUnixRights(&msgs[i])
		if err != nil {
			closeAll(fds)
			return nil, err
		}
		fds = append(fds, got...)
	}
	return fds, nil
}

func closeAll(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

// stateVersion leads a mount's state memfd, so a successor of another release can tell its layout.
const stateVersion = 1

// stateSize is a state memfd's length: its version, the mount's session and its INIT parameters.
const stateSize = 4 + 8 + fuseproto.ParamsSize

// NewState is a memfd holding st, which the holder keeps beside the mount's /dev/fuse descriptor.
func NewState(st *State) (int, error) {
	fd, err := unix.MemfdCreate("rock-solid-mount", unix.MFD_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("fuse: memfd: %w", err)
	}
	b := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(make([]byte, 0, stateSize), stateVersion), st.Session)
	b = fuseproto.AppendParams(b, &st.Params)
	if _, err := unix.Pwrite(fd, b, 0); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("fuse: memfd: %w", err)
	}
	return fd, nil
}

// ReadState is the state memfd fd holds.
func ReadState(fd int) (State, error) {
	b := make([]byte, stateSize)
	n, err := unix.Pread(fd, b, 0)
	if err != nil {
		return State{}, fmt.Errorf("fuse: the mount's state: %w", err)
	}
	if n != stateSize || binary.LittleEndian.Uint32(b) != stateVersion {
		return State{}, fmt.Errorf("fuse: a mount state of %d bytes, version %d", n, binary.LittleEndian.Uint32(b))
	}
	p, err := fuseproto.DecodeParams(b[12:])
	return State{Session: binary.LittleEndian.Uint64(b[4:]), Params: p}, err
}
