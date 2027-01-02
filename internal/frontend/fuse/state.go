package fuse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// State is what a mount's state memfd holds for a successor: the session it serves under, which the
// successor resumes, the INIT parameters it negotiated, which the successor checks, the file
// handles the kernel holds and the locks its processes hold, which the successor adopts, and, while
// it lists a lock, the mount's lock floor (fsclient.Mount.LockFloor), which the successor names,
// and the Sleep its kernel's attributes are good for (fsclient.Mount.Sleep), past which the
// successor drops them, the sessions the requests in hand were first sent under, whose records
// answer them once resent (fsclient.FirstSent), and the O_APPEND WRITEs in hand (fsclient.Append),
// which the successor places where they were once resent. Seq numbers the writes of the memfd, the
// predecessor's included.
type State struct {
	Seq     uint64
	Session uint64
	Params  fuseproto.Params
	Handles []fsclient.Handle
	Locks   []fsclient.Lock
	Floor   uint64
	Sleep   fsclient.Sleep
	// FirstSent is empty but for a mount that left a session with requests in hand.
	FirstSent []fsclient.FirstSent
	Appends   []fsclient.Append
	// Unreported is the losses no FSYNC reported (fsclient.Unreported), in statelosses.go's tail.
	Unreported []fsclient.Unreported
	// Generation is the one the kept area's entries count under, 0 for none, in which case neither Pool nor the
	// Untold, Unkept, ODirect, Undoes, ReadOnly and Gone of Handles are written (statekept.go). Pool is the volume's, which a successor counts
	// the kept blocks in at its first heartbeat, before it can read the volume's record.
	Generation uint64
	Pool       core.PoolID
}

// stateVersion leads a mount's state, so a successor of another release can tell its layout. A state
// is written as the oldest of these that holds it, so a rollback to an older release adopts every
// mount whose state that release reads: stateDirect once a handle is direct, stateFloor for a lock
// floor, which follows the locks, stateOwes only while a handle is Unheld with a commit its file
// still owes, whose marks an older release refuses, stateLeft for a FirstSent, which follows the
// floor, until its last request is answered, and stateVersion while an O_APPEND WRITE waits for its
// chunks, whose Appends follow the FirstSent.
const (
	stateVersion = 10
	stateLeft    = 9
	stateOwes    = 8
	stateFloor   = 7
	stateDirect  = 6
	statePrev    = 5
)

// lockLeft marks the mode of a lock of a session the mount left (fsclient.Lock.Left), markDirect
// the mark of a handle opened for direct I/O (fsclient.Handle.Direct), markOwes and markOwesLost an
// Unheld handle that is Wrote or Lost too.
const (
	lockLeft     = 0x80
	markDirect   = 0x80
	markOwes     = 5
	markOwesLost = 6
)

const (
	stateHead   = 4 + 8 + 8 + fuseproto.ParamsSize + 4
	stateHandle = 8 + 8 + 8 + 8 + 8 + 1
	stateLock   = 8 + 8 + 8 + 8 + 4 + 1 + 8
	stateSleep  = 8 + 8 + 4
	stateSent   = 8 + 8
	stateAppend = 8 + 8
	// stateSlot is where the memfd's second slot starts: a write goes to the slot of its Seq's
	// parity, so a crash that cuts it leaves the last whole state in the other. The memfd is
	// sparse, so the gap costs no memory.
	stateSlot = 1 << 30
)

// knownVersion reports whether this release decodes a state of version v.
func knownVersion(v uint32) bool { return v >= statePrev && v <= stateVersion }

// ErrState is a state cut short, as by a crash in its write, or otherwise not one this release wrote.
var ErrState = errors.New("fuse: not a whole mount state")

// AppendState appends st: its version (stateVersion), Seq, session, INIT parameters, the count of handles, each
// handle's number, inode, its open's request, the request that took its EIO, the last revalidation
// a resume dropped (AttrLost) and its mark (Lost,
// Fenced, Wrote or Unheld, or Unheld with Lost or Wrote, and Direct), the count of locks, each lock's inode, owner, first and last byte,
// process, mode and open file, the lock floor from stateFloor on, from stateLeft on the count of
// FirstSent and each one's session and last request, under stateVersion the count of Appends and each one's request and offset, then a CRC-32C of all before it, by which a successor tells a whole state from one its
// predecessor's crash cut short. A known Sleep follows, its Slept and Marker and a CRC-32C of the
// whole: a release that reads none takes it for the tail of an older state, which the daemon
// writes over and which is not part of the state, so every release adopts the state.
func AppendState(b []byte, st *State) []byte {
	start := len(b)
	version := uint32(statePrev)
	if len(st.Appends) > 0 {
		version = stateVersion
	} else if len(st.FirstSent) > 0 {
		version = stateLeft
	} else if slices.ContainsFunc(st.Handles, func(h fsclient.Handle) bool { return h.Unheld && (h.Lost || h.Wrote) }) {
		version = stateOwes
	} else if st.Floor != 0 {
		version = stateFloor
	} else if slices.ContainsFunc(st.Handles, func(h fsclient.Handle) bool { return h.Direct }) {
		version = stateDirect
	}
	b = binary.LittleEndian.AppendUint32(b, version)
	b = binary.LittleEndian.AppendUint64(b, st.Seq)
	b = binary.LittleEndian.AppendUint64(b, st.Session)
	b = fuseproto.AppendParams(b, &st.Params)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(st.Handles)))
	for _, h := range st.Handles {
		b = binary.LittleEndian.AppendUint64(b, h.Fh)
		b = binary.LittleEndian.AppendUint64(b, h.Ino)
		b = binary.LittleEndian.AppendUint64(b, h.Open)
		b = binary.LittleEndian.AppendUint64(b, h.Failed)
		b = binary.LittleEndian.AppendUint64(b, h.AttrLost)
		var mark byte
		switch {
		case h.Fenced:
			mark = 2
		case h.Unheld && h.Lost:
			mark = markOwesLost
		case h.Unheld && h.Wrote:
			mark = markOwes
		case h.Lost:
			mark = 1
		case h.Wrote:
			mark = 3
		case h.Unheld:
			mark = 4
		}
		if h.Direct {
			mark |= markDirect
		}
		b = append(b, mark)
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(st.Locks)))
	for _, l := range st.Locks {
		b = binary.LittleEndian.AppendUint64(b, l.Ino)
		b = binary.LittleEndian.AppendUint64(b, l.Owner)
		b = binary.LittleEndian.AppendUint64(b, l.Start)
		b = binary.LittleEndian.AppendUint64(b, l.End)
		b = binary.LittleEndian.AppendUint32(b, l.PID)
		if l.Left {
			b = append(b, l.Mode|lockLeft)
		} else {
			b = append(b, l.Mode)
		}
		b = binary.LittleEndian.AppendUint64(b, l.Fh)
	}
	if version >= stateFloor {
		b = binary.LittleEndian.AppendUint64(b, st.Floor)
	}
	if version >= stateLeft {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(st.FirstSent)))
		for _, s := range st.FirstSent {
			b = binary.LittleEndian.AppendUint64(b, s.Session)
			b = binary.LittleEndian.AppendUint64(b, s.Last)
		}
	}
	if version == stateVersion {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(st.Appends)))
		for _, a := range st.Appends {
			b = binary.LittleEndian.AppendUint64(b, a.Unique)
			b = binary.LittleEndian.AppendUint64(b, a.Offset)
		}
	}
	b = binary.LittleEndian.AppendUint32(b, core.CRC32C(b[start:]))
	if st.Sleep.Known {
		b = binary.LittleEndian.AppendUint64(b, uint64(st.Sleep.Slept))
		b = binary.LittleEndian.AppendUint64(b, st.Sleep.Marker)
		b = binary.LittleEndian.AppendUint32(b, core.CRC32C(b[start:]))
	}
	return appendKept(appendLosses(b, start, st.Unreported), start, st)
}

// DecodeState is the state b starts with; ErrState for one cut short or failing its checksum.
func DecodeState(b []byte) (State, error) {
	if len(b) < stateHead {
		return State{}, ErrState
	}
	v := binary.LittleEndian.Uint32(b)
	if !knownVersion(v) {
		return State{}, fmt.Errorf("fuse: a mount state of version %d", v)
	}
	end := stateEnd(b)
	if uint64(len(b)) < end+4 || core.CRC32C(b[:end]) != binary.LittleEndian.Uint32(b[end:]) {
		return State{}, ErrState
	}
	locks := stateHead + uint64(binary.LittleEndian.Uint32(b[stateHead-4:]))*stateHandle + 4
	p, err := fuseproto.DecodeParams(b[20 : stateHead-4])
	if err != nil {
		return State{}, err
	}
	st := State{Seq: binary.LittleEndian.Uint64(b[4:]), Session: binary.LittleEndian.Uint64(b[12:]), Params: p}
	t := end + 4
	if sleepAt(b, t) {
		st.Sleep = fsclient.Sleep{Slept: core.Tick(binary.LittleEndian.Uint64(b[t:])), Marker: binary.LittleEndian.Uint64(b[t+8:]), Known: true}
		t += stateSleep
	}
	st.Unreported = decodeLosses(b, t)
	off := lossesEnd(b, t)
	if !tied(b, end, off) { // The release before's, or left behind it.
		st.Unreported = fsclient.Doubtful(st.Unreported)
	}
	generation, pool, marks := decodeKept(b, end, off)
	st.Generation, st.Pool = generation, pool
	for h := b[stateHead : locks-4]; len(h) > 0; h = h[stateHandle:] {
		mark := h[stateHandle-1]
		if v != statePrev {
			mark &^= markDirect
		}
		if mark > markOwesLost || mark > 4 && v < stateOwes {
			return State{}, ErrState
		}
		st.Handles = append(st.Handles, fsclient.Handle{Fh: binary.LittleEndian.Uint64(h), Ino: binary.LittleEndian.Uint64(h[8:]),
			Open: binary.LittleEndian.Uint64(h[16:]), Failed: binary.LittleEndian.Uint64(h[24:]), AttrLost: binary.LittleEndian.Uint64(h[32:]),
			Lost: mark == 1 || mark == markOwesLost, Fenced: mark == 2, Wrote: mark == 3 || mark == markOwes, Unheld: mark >= 4, Direct: h[stateHandle-1]&markDirect != 0})
	}
	for i, m := range marks {
		h := &st.Handles[i]
		h.Untold, h.Unkept, h.ODirect, h.Undoes = m&keptUntold != 0, m&keptUnkept != 0, m&keptODirect != 0, m&keptUndoes != 0
		h.ReadOnly, h.Gone = m&keptReadOnly != 0, m&keptGone != 0
	}
	floors := lockEnd(b)
	if v >= stateFloor {
		st.Floor = binary.LittleEndian.Uint64(b[floors:])
	}
	if v >= stateLeft {
		sent := sentEnd(b)
		if v == stateLeft && floors+12 == end || v == stateVersion && sent+4 == end {
			return State{}, ErrState
		}
		for s := b[floors+12 : sent]; len(s) > 0; s = s[stateSent:] {
			st.FirstSent = append(st.FirstSent, fsclient.FirstSent{Session: binary.LittleEndian.Uint64(s), Last: binary.LittleEndian.Uint64(s[8:])})
		}
		for a := b[min(sent+4, end):end]; len(a) > 0; a = a[stateAppend:] {
			st.Appends = append(st.Appends, fsclient.Append{Unique: binary.LittleEndian.Uint64(a), Offset: binary.LittleEndian.Uint64(a[8:])})
		}
	}
	for l := b[min(locks, floors):floors]; len(l) > 0; l = l[stateLock:] {
		lk := fsclient.Lock{Ino: binary.LittleEndian.Uint64(l), Owner: binary.LittleEndian.Uint64(l[8:]), Start: binary.LittleEndian.Uint64(l[16:]),
			End: binary.LittleEndian.Uint64(l[24:]), PID: binary.LittleEndian.Uint32(l[32:]), Mode: l[36] &^ lockLeft, Left: l[36]&lockLeft != 0}
		lk.Fh = binary.LittleEndian.Uint64(l[37:])
		if m := lk.Mode &^ meta.LockFlock; lk.Owner == 0 && (m != 0 || lk.Left) || lk.Owner != 0 && m != meta.LockShared && m != meta.LockExclusive {
			return State{}, ErrState
		}
		st.Locks = append(st.Locks, lk)
	}
	return st, nil
}

// stateEnd is where the checksum of the state b starts with lies, as its version and counts say:
// past b's end when b is cut short of them.
func stateEnd(b []byte) uint64 {
	switch v := binary.LittleEndian.Uint32(b); {
	case v < stateFloor:
		return lockEnd(b)
	case v < stateLeft:
		return lockEnd(b) + 8
	case v == stateLeft:
		return sentEnd(b)
	}
	return listEnd(b, sentEnd(b), stateAppend)
}

// sentEnd is where the FirstSent of the state b starts with end, as stateEnd.
func sentEnd(b []byte) uint64 { return listEnd(b, lockEnd(b)+8, stateSent) }

// listEnd is where a list at off of b ends, a count and as many entries of size bytes, or where its
// count does when b is cut short of it.
func listEnd(b []byte, off, size uint64) uint64 {
	if off += 4; uint64(len(b)) >= off {
		off += uint64(binary.LittleEndian.Uint32(b[off-4:])) * size
	}
	return off
}

// lockEnd is where the locks of the state b starts with end, past b's end when b is cut short of them.
func lockEnd(b []byte) uint64 {
	locks := stateHead + uint64(binary.LittleEndian.Uint32(b[stateHead-4:]))*stateHandle + 4
	if uint64(len(b)) < locks {
		return locks
	}
	return locks + uint64(binary.LittleEndian.Uint32(b[locks-4:]))*stateLock
}

// ReadState is the newest whole state of the two slots of the memfd fd: a crash that cut its last
// write leaves the one before. A newest slot of a later release's version, which this release
// can't decode, whole or cut short, it refuses with a *NewerError, returning the older slot's state
// beside it, which may lack what the newest write changed.
func ReadState(fd int) (State, error) {
	var best State
	var newer *NewerError
	err := ErrState
	for slot := range int64(2) {
		st, serr := readSlot(fd, slot*stateSlot)
		var n *NewerError
		if errors.As(serr, &n) {
			newer = n
		}
		if serr == nil && (err != nil || st.Seq > best.Seq) {
			best, err = st, nil
		} else if err != nil && !errors.Is(serr, ErrState) {
			err = serr
		}
	}
	if err == nil && newer != nil && newer.Seq > best.Seq {
		newer.Older, newer.HasOlder = best.Seq, true
		return best, newer
	}
	return best, err
}

// NewerError is a mount state slot, Seq, whose version, Version, is a later release's. Older is
// the Seq of the slot this release decodes, when HasOlder.
type NewerError struct {
	Version  uint32
	Seq      uint64
	Older    uint64
	HasOlder bool
}

func (e *NewerError) Error() string {
	s := fmt.Sprintf("fuse: the mount's state of write %d is of version %d, newer than this release reads (%d), whole or cut short by a crash", e.Seq, e.Version, stateVersion)
	if e.HasOlder {
		s += fmt.Sprintf(", and the copy of write %d before it may lack what that write changed: the revalidations a resume dropped (AttrLost), and the files opened in its pass", e.Older)
	}
	return s
}

func readSlot(fd int, off int64) (State, error) {
	head := make([]byte, stateHead)
	if n, err := unix.Pread(fd, head, off); err != nil {
		return State{}, fmt.Errorf("fuse: the mount's state: %w", err)
	} else if n < stateHead {
		return State{}, ErrState
	}
	v, seq := binary.LittleEndian.Uint32(head), binary.LittleEndian.Uint64(head[4:])
	if v <= stateVersion || seq%2 != uint64(off/stateSlot) {
		return decodeSlot(fd, off, head)
	}
	// One flipped bit in this release's own copy reads as a later version: such a copy decodes
	// whole with the bit put back, and is corrupt rather than a later release's.
	for _, known := range []uint32{statePrev, stateDirect, stateFloor, stateOwes, stateLeft, stateVersion} {
		if bits.OnesCount32(v^known) != 1 {
			continue
		}
		binary.LittleEndian.PutUint32(head, known)
		if _, err := decodeSlot(fd, off, head); err == nil {
			return State{}, ErrState
		}
	}
	return State{}, &NewerError{Version: v, Seq: seq}
}

// decodeSlot is the state of the slot at off whose head is head, its version taken from head
// whatever the slot holds.
func decodeSlot(fd int, off int64, head []byte) (State, error) {
	b, full := head, true
	for {
		n := stateEnd(b) + 4
		if n > stateSlot {
			return State{}, ErrState
		}
		want := min(tailEnd(b, n), stateSlot)
		if n <= uint64(len(b)) && (want <= uint64(len(b)) || !full) {
			return DecodeState(b)
		}
		b = make([]byte, want)
		got, err := unix.Pread(fd, b, off)
		if err != nil {
			return State{}, fmt.Errorf("fuse: the mount's state: %w", err)
		} else if uint64(got) < n {
			return State{}, ErrState
		}
		copy(b, head[:4])
		b, full = b[:got], got == len(b)
	}
}

// writeState writes the mount's state into the slot of its next Seq, before the replies of the
// pass that changed it, so a successor adopting the mount after any reply knows every handle the
// kernel holds. A failed or short write goes to Config.StateFailed before any of those replies;
// its Seq is spent all the same, as the mount is held no longer. Where that fails too the daemon halts, with an error: it sends
// nothing of its pass, so that a successor finds it dead at the state before; but for a mount the kernel ended (ErrGone), which has no
// program left to tell of a loss: what it still holds goes to the disks.
//
// A state that raises the version and changes the locks goes into both slots: an older release told
// to adopt the copy before it (ReadState) would let a process write under a lock it does not know
// (the sessions model's LockInEveryCopy), and finds no such copy instead.
func (d *Daemon) writeState() error {
	if d.state < 0 || d.halted {
		return nil
	}
	st := d.current()
	d.sbuf, d.last = d.last, d.sbuf
	err := d.writeSlot(st)
	if err == nil && hidesLocks(d.last, d.sbuf) && !d.plant.lockInOneCopy {
		err = d.writeSlot(st)
	}
	if err != nil && d.cfg.StateFailed != nil {
		err = d.cfg.StateFailed(err)
	}
	if err == nil || errors.Is(d.broken, ErrGone) {
		return nil
	}
	d.broken, d.halted = errors.Join(d.broken, err), true
	return err
}

// writeSlot writes st as the memfd's next Seq.
func (d *Daemon) writeSlot(st *State) error {
	st.Seq++
	d.sbuf = AppendState(d.sbuf[:0], st)
	if len(d.sbuf)+slotEnd > stateSlot {
		return fmt.Errorf("fuse: the mount's state of %d handles and %d locks outgrows its slot", len(st.Handles), len(st.Locks))
	}
	return pwriteState(d.state, d.sbuf, int64(st.Seq%2)*stateSlot)
}

// hidesLocks reports whether a release that reads the state last, empty for none, and not the later
// version of b would miss a change of the locks or their floor.
func hidesLocks(last, b []byte) bool {
	if len(last) == 0 || binary.LittleEndian.Uint32(b) <= binary.LittleEndian.Uint32(last) {
		return false
	}
	was, wasFloor := lockPart(last)
	is, floor := lockPart(b)
	return floor != wasFloor || !bytes.Equal(was, is)
}

// lockPart is the locks of the whole state b, encoded, and their floor.
func lockPart(b []byte) (locks []byte, floor uint64) {
	end := lockEnd(b)
	if binary.LittleEndian.Uint32(b) >= stateFloor {
		floor = binary.LittleEndian.Uint64(b[end:])
	}
	return b[stateHead+uint64(binary.LittleEndian.Uint32(b[stateHead-4:]))*stateHandle : end], floor
}

// current is the mount's state now.
func (d *Daemon) current() *State {
	p, _ := d.g.Params()
	d.st.Session, d.st.Params, d.st.Handles, d.st.Locks, d.st.Sleep = d.g.Session(), p, d.g.Handles(d.st.Handles[:0]), d.g.Locks(d.st.Locks[:0]), d.g.Sleep()
	d.st.FirstSent = d.g.FirstSent(d.st.FirstSent[:0])
	d.st.Appends = d.g.Appends(d.st.Appends[:0])
	d.st.Unreported = d.g.Unreported(d.st.Unreported[:0])
	d.st.Generation, d.st.Pool = 0, 0
	if d.kept != nil {
		d.st.Generation, d.st.Pool = d.kept.Generation(), d.g.Pool()
	}
	d.st.Floor = 0
	if len(d.st.Locks) > 0 {
		d.st.Floor = d.g.LockFloor()
	}
	return &d.st
}
