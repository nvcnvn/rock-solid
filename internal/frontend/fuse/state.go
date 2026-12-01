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
// handles the kernel holds, which the successor adopts.
type State struct {
	Session uint64
	Params  fuseproto.Params
	Handles []fsclient.Handle
}

// stateVersion leads a mount's state, so a successor of another release can tell its layout.
const stateVersion = 1

const (
	stateHead   = 4 + 8 + fuseproto.ParamsSize + 4
	stateHandle = 8 + 8 + 1
)

// ErrState is a state cut short, as by a crash in its write, or otherwise not one this release wrote.
var ErrState = errors.New("fuse: not a whole mount state")

// AppendState appends st: its version, session, INIT parameters, the count of handles, each
// handle's number, inode and whether it lost writes or its session was fenced, then a CRC-32C of all before it, by which a
// successor tells a whole state from one its predecessor's crash cut short. The daemon writes it
// over the last, which may be longer, so what follows it is not part of it.
func AppendState(b []byte, st *State) []byte {
	start := len(b)
	b = binary.LittleEndian.AppendUint32(b, stateVersion)
	b = binary.LittleEndian.AppendUint64(b, st.Session)
	b = fuseproto.AppendParams(b, &st.Params)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(st.Handles)))
	for _, h := range st.Handles {
		b = binary.LittleEndian.AppendUint64(b, h.Fh)
		b = binary.LittleEndian.AppendUint64(b, h.Ino)
		var mark byte
		switch {
		case h.Fenced:
			mark = 2
		case h.Lost:
			mark = 1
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
	p, err := fuseproto.DecodeParams(b[12 : stateHead-4])
	if err != nil {
		return State{}, err
	}
	st := State{Session: binary.LittleEndian.Uint64(b[4:]), Params: p}
	for h := b[stateHead:end]; len(h) > 0; h = h[stateHandle:] {
		if h[16] > 2 {
			return State{}, ErrState
		}
		st.Handles = append(st.Handles, fsclient.Handle{Fh: binary.LittleEndian.Uint64(h), Ino: binary.LittleEndian.Uint64(h[8:]), Lost: h[16] == 1, Fenced: h[16] == 2})
	}
	return st, nil
}

// writeState writes the mount's state over the last, before the replies of the pass that changed
// it, so a successor adopting the mount after any reply knows every handle the kernel holds. A
// failed write is reported by Refused: the mount serves on, but its successor would adopt an older
// state.
func (d *Daemon) writeState() {
	if d.state < 0 {
		return
	}
	d.sbuf = AppendState(d.sbuf[:0], d.current())
	if _, err := unix.Pwrite(d.state, d.sbuf, 0); err != nil {
		d.refused = fmt.Errorf("fuse: the mount's state: %w", err)
	}
}

// current is the mount's state now.
func (d *Daemon) current() *State {
	p, _ := d.g.Params()
	d.st.Session, d.st.Params, d.st.Handles = d.g.Session(), p, d.g.Handles(d.st.Handles[:0])
	return &d.st
}
