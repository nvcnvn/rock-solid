package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Lock is a lock a successor adopting the mount takes: owner Owner's, last taken through open file
// Fh, of process PID, on bytes [Start, End] of file Ino in Mode, meta.LockFlock set for a flock; one
// of Owner 0 names a file whose lock key of kind Mode (meta.LockFlock or 0) the session may hold.
// Left marks one taken under a session the mount has left, which its owner may still rely on.
type Lock struct {
	Ino, Owner, Fh, Start, End uint64
	PID                        uint32
	Mode                       byte
	Left                       bool
}

// dropLocks forgets every lock of a session the mount left: its keys are free once its fence is
// acknowledged, and a request in flight under it fails. It keeps each owner's ranges as left, but
// those an unlock in flight lets go of, the kernel's or the mount's own, as its letting go came
// first. A request waiting on a file then starts over, which fails it through its left handle.
func (m *Machine) dropLocks(out *Output) {
	for _, fl := range m.locks {
		for _, w := range fl.owners {
			for _, o := range m.ops {
				if unlocking(o, fl, w.id) {
					w.set(o.req.Lock.Start, lockEnd(o.req.Lock.End), 0)
				}
			}
			for _, r := range w.ranges {
				if !m.plant.leftForgotten {
					m.leftLocks = append(m.leftLocks, Lock{Ino: fl.ino, Owner: w.id, Fh: w.fh, PID: w.pid, Start: r.start, End: r.end, Mode: fl.kind | r.mode, Left: true})
				}
			}
		}
		fl.owners, fl.key, fl.unsure, fl.adopted, fl.releasing = nil, 0, false, false, nil
	}
	for _, fl := range slices.Clone(m.locks) {
		m.wake(fl, out)
	}
}

// leave keeps locks, a predecessor's taken under a session the mount does not serve, as left.
func (m *Machine) leave(locks []Lock) {
	for _, l := range locks {
		if l.Owner != 0 && !m.plant.leftForgotten {
			l.Left = true
			m.leftLocks = append(m.leftLocks, l)
		}
	}
	m.changed = true
}

// letGo forgets the left locks r lets go of, as Linux frees them: a process's fcntl locks of a
// file at any close of it (FLUSH names the process), an open file's flock and OFD locks at its
// last close (RELEASE), and an owner's bytes at their unlock. The kernel answers an unlock of a
// lock it never held, so a process that saw its writes fail can always let go.
func (m *Machine) letGo(r *fuseproto.Request) {
	if m.plant.leftSticks {
		return
	}
	changed := false
	for i := range len(m.leftLocks) {
		l := &m.leftLocks[i]
		flock, gone := l.Mode&meta.LockFlock != 0, false
		switch r.Opcode {
		case fuseproto.OpFlush:
			gone = !flock && l.Ino == r.NodeID && l.Owner == r.LockOwner
		case fuseproto.OpRelease:
			gone = l.Ino == r.NodeID && (l.Fh == r.Fh || flock && r.OpFlags&fuseproto.ReleaseFlockUnlock != 0 && l.Owner == r.LockOwner)
		case fuseproto.OpSetlk, fuseproto.OpSetlkw:
			start, end := r.Lock.Start, lockEnd(r.Lock.End)
			if r.Lock.Type != fuseproto.LockUnlock || l.Ino != r.NodeID || l.Owner != r.LockOwner || flock != (lockKind(r) != 0) ||
				start > lockEnd(l.End) || end < l.Start {
				continue
			}
			if end < lockEnd(l.End) {
				rest := *l
				rest.Start = end + 1
				m.leftLocks = append(m.leftLocks, rest)
				l = &m.leftLocks[i]
			}
			if gone = l.Start >= start; !gone {
				l.End = start - 1
			}
			changed = true
		}
		if gone {
			l.Ino, changed = 0, true
		}
	}
	if changed {
		m.leftLocks = slices.DeleteFunc(m.leftLocks, func(l Lock) bool { return l.Ino == 0 })
		m.changed = true
	}
}

// lockEnd is a lock's last byte, the kernel's OFFSET_MAX for the end of the file as any later.
func lockEnd(end uint64) uint64 {
	if end >= 1<<63-1 {
		return 1<<64 - 1
	}
	return end
}
