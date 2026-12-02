package fuse

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// State is what a mount's state memfd holds for a successor: the session it serves under, which the
// successor resumes, the INIT parameters it negotiated, which the successor checks, and the file
// handles the kernel holds, which the successor adopts. Seq numbers the writes of the memfd, the
// predecessor's included.
type State struct {
	Seq     uint64
	Session uint64
	Params  fuseproto.Params
	Handles []fsclient.Handle
}

// stateVersion leads a mount's state, so a successor of another release can tell its layout.
const stateVersion = 2

const (
	stateHead   = 4 + 8 + 8 + fuseproto.ParamsSize + 4
	stateHandle = 8 + 8 + 8 + 8 + 1
	// stateSlot is where the memfd's second slot starts: a write goes to the slot of its Seq's
	// parity, so a crash that cuts it leaves the last whole state in the other. The memfd is
	// sparse, so the gap costs no memory.
	stateSlot = 1 << 30
)

// ErrState is a state cut short, as by a crash in its write, or otherwise not one this release wrote.
var ErrState = errors.New("fuse: not a whole mount state")

// AppendState appends st: its version, Seq, session, INIT parameters, the count of handles, each
// handle's number, inode, its open's request, the request that took its EIO and its mark (Lost,
// Fenced, Wrote or Unheld), then a CRC-32C of all before it, by which a successor tells a whole state from one its
// predecessor's crash cut short. The daemon writes it over an older one, which may be longer, so
// what follows it is not part of it.
func AppendState(b []byte, st *State) []byte {
	start := len(b)
	b = binary.LittleEndian.AppendUint32(b, stateVersion)
	b = binary.LittleEndian.AppendUint64(b, st.Seq)
	b = binary.LittleEndian.AppendUint64(b, st.Session)
	b = fuseproto.AppendParams(b, &st.Params)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(st.Handles)))
	for _, h := range st.Handles {
		b = binary.LittleEndian.AppendUint64(b, h.Fh)
		b = binary.LittleEndian.AppendUint64(b, h.Ino)
		b = binary.LittleEndian.AppendUint64(b, h.Open)
		b = binary.LittleEndian.AppendUint64(b, h.Failed)
		var mark byte
		switch {
		case h.Fenced:
			mark = 2
		case h.Lost:
			mark = 1
		case h.Wrote:
			mark = 3
		case h.Unheld:
			mark = 4
		}
		b = append(b, mark)
	}
	return binary.LittleEndian.AppendUint32(b, core.CRC32C(b[start:]))
}

// DecodeState is the state b starts with; ErrState for one cut short or failing its checksum.
func DecodeState(b []byte) (State, error) {
	if len(b) < stateHead {
		return State{}, ErrState
	}
	if v := binary.LittleEndian.Uint32(b); v != stateVersion {
		return State{}, fmt.Errorf("fuse: a mount state of version %d", v)
	}
	n := uint64(binary.LittleEndian.Uint32(b[stateHead-4:]))
	end := stateHead + n*stateHandle
	if uint64(len(b)) < end+4 || core.CRC32C(b[:end]) != binary.LittleEndian.Uint32(b[end:]) {
		return State{}, ErrState
	}
	p, err := fuseproto.DecodeParams(b[20 : stateHead-4])
	if err != nil {
		return State{}, err
	}
	st := State{Seq: binary.LittleEndian.Uint64(b[4:]), Session: binary.LittleEndian.Uint64(b[12:]), Params: p}
	for h := b[stateHead:end]; len(h) > 0; h = h[stateHandle:] {
		if h[32] > 4 {
			return State{}, ErrState
		}
		st.Handles = append(st.Handles, fsclient.Handle{Fh: binary.LittleEndian.Uint64(h), Ino: binary.LittleEndian.Uint64(h[8:]),
			Open: binary.LittleEndian.Uint64(h[16:]), Failed: binary.LittleEndian.Uint64(h[24:]), Lost: h[32] == 1, Fenced: h[32] == 2, Wrote: h[32] == 3, Unheld: h[32] == 4})
	}
	return st, nil
}

// ReadState is the newest whole state of the two slots of the memfd fd: a crash that cut its last
// write leaves the one before.
func ReadState(fd int) (State, error) {
	var best State
	err := ErrState
	for slot := range int64(2) {
		st, serr := readSlot(fd, slot*stateSlot)
		if serr == nil && (err != nil || st.Seq > best.Seq) {
			best, err = st, nil
		} else if err != nil && !errors.Is(serr, ErrState) {
			err = serr
		}
	}
	return best, err
}

func readSlot(fd int, off int64) (State, error) {
	head := make([]byte, stateHead)
	if n, err := unix.Pread(fd, head, off); err != nil {
		return State{}, fmt.Errorf("fuse: the mount's state: %w", err)
	} else if n < stateHead {
		return State{}, ErrState
	}
	n := stateHead + uint64(binary.LittleEndian.Uint32(head[stateHead-4:]))*stateHandle + 4
	if n > stateSlot {
		return State{}, ErrState
	}
	b := make([]byte, n)
	got, err := unix.Pread(fd, b, off)
	if err != nil {
		return State{}, fmt.Errorf("fuse: the mount's state: %w", err)
	}
	return DecodeState(b[:got])
}

// writeState writes the mount's state into the slot of its next Seq, before the replies of the
// pass that changed it, so a successor adopting the mount after any reply knows every handle the
// kernel holds. A failed or short write goes to Config.StateFailed before any of those replies;
// its Seq is spent all the same, as the mount is held no longer.
func (d *Daemon) writeState() {
	if d.state < 0 {
		return
	}
	st := d.current()
	st.Seq++
	d.sbuf = AppendState(d.sbuf[:0], st)
	var err error
	if len(d.sbuf) > stateSlot {
		err = fmt.Errorf("fuse: the mount's state of %d handles outgrows its slot", len(st.Handles))
	} else if n, werr := unix.Pwrite(d.state, d.sbuf, int64(st.Seq%2)*stateSlot); werr != nil {
		err = fmt.Errorf("fuse: the mount's state: %w", werr)
	} else if n != len(d.sbuf) {
		err = fmt.Errorf("fuse: the mount's state: wrote %d of %d bytes", n, len(d.sbuf))
	}
	if err != nil && d.cfg.StateFailed != nil {
		err = d.cfg.StateFailed(err)
	}
	if err != nil && d.broken == nil {
		d.broken = err
	}
}

// current is the mount's state now.
func (d *Daemon) current() *State {
	p, _ := d.g.Params()
	d.st.Session, d.st.Params, d.st.Handles = d.g.Session(), p, d.g.Handles(d.st.Handles[:0])
	return &d.st
}
