package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// unlisted is the Owner of a left lock that stands for one the adopted state may lack: some
// process's that has open file Fh. The kernel's owners are hashes, so no request names it, and only
// the open file's last close lets it go.
const unlisted = 1<<64 - 1

// ResumeOlder says that the state given to Resume, just before, is an older copy than the
// predecessor's last (-adopt-older-state), which may lack locks taken since, with their floor. It
// lists the open file of each: a lock request goes out only after the open's answer, which waited
// for a state of its own. So each open file counts as holding a left lock, which has the mount
// refuse changes until the file is closed, but one on whose file the session holds no lock key
// (Machine.doubt): a process that locked the file relies on a key, and one whose lock the mount
// does not know would write on after the key passed to another holder.
func (g *Mount) ResumeOlder() {
	if g.plant.unlistedTrusted {
		return
	}
	g.older = true
	for _, h := range g.adopted {
		if h.Fenced || h.Unheld {
			continue
		}
		for _, kind := range [...]byte{0, meta.LockFlock} {
			g.adoptedLocks = append(g.adoptedLocks, Lock{Ino: h.Ino, Owner: unlisted, Fh: h.Fh, End: 1<<64 - 1, Mode: kind | meta.LockExclusive, Left: true})
		}
	}
}

// doubting reports whether the mount holds every request until its scans tell which files the
// session holds a lock key of: one refused sooner might be of a process that locks nothing.
func (g *Mount) doubting() bool { return g.m != nil && g.m.doubts > 0 }

// decided serves the requests held while the mount was doubting.
func (g *Mount) decided(ctx *core.Context) {
	if g.older && !g.doubting() && ctx.Now < g.until {
		g.older = false
		g.replay(ctx)
	}
}

// doubt has the settle of l's file say whether l, an unlisted left lock, stays.
func (m *Machine) doubt(l *Lock) {
	fl := m.fileLocks(l.Ino, l.Mode&meta.LockFlock, true)
	if !fl.doubted {
		fl.doubted, fl.adopted = true, true
		m.doubts++
	}
}

// decide ends the doubt of fl by a settle's scan, held telling whether it found a key of the
// session, and reports whether it could: past the lease another holder may have deleted the key of
// a fenced session, so o scans again.
func (m *Machine) decide(o *op, fl *fileLocks, held bool, out *Output) bool {
	if m.left <= 0 {
		m.poll(o, fl, out)
		return false
	}
	if !held {
		m.leftLocks = slices.DeleteFunc(m.leftLocks, func(l Lock) bool {
			return l.Owner == unlisted && l.Ino == fl.ino && l.Mode&meta.LockFlock == fl.kind
		})
		m.changed = true
	}
	m.undoubt(fl)
	return true
}

// undoubt ends the doubt of fl, its unlisted locks kept as they are, as once the mount leaves the session, whose key a
// later holder may have deleted, and no scan tells.
func (m *Machine) undoubt(fl *fileLocks) {
	if fl.doubted {
		fl.doubted = false
		m.doubts--
	}
}
