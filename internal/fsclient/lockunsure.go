package fsclient

import (
	"bytes"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// answers reports whether memory answers o, a lock request that leaves fl's key as it is: the key is known, or o unlocks what
// its owner holds nothing of, which changes nothing.
func (m *Machine) answers(o *op, fl *fileLocks) bool {
	return !fl.unsure || m.plant.unsureTrusted || o.lmode == 0 && fl.owner(o.req.LockOwner) < 0
}

// readKey takes fl's key as a scan found it, val its value, and reports whether it names another daemon. An unsure
// key weaker than the owners' locks need stays unsure: a change of it landed that its process was told had failed, or
// a predecessor's did, so what the owners hold in memory is no proof of a lock.
func (m *Machine) readKey(fl *fileLocks, key byte, val []byte) (foreign bool) {
	foreign = key != 0 && !bytes.Equal(val, m.writer())
	fl.key, fl.unsure = key, foreign || fl.unsure && key < fl.need()
	return foreign
}

// lets reports whether r is granted though another session's key refuses the one the owners need: an unlock always
// lets go, and a downgrade always weakens, as Linux refuses neither, when the session's own fence freed the key, which loses the
// owners' other locks. A downgrade under an unsure key gets only what the key is read to cover:
// one naming a dead daemon, whose late unlock may still free it, was rewritten first.
func (m *Machine) lets(fl *fileLocks, r *fuseproto.Request) bool {
	mode := lockMode(r.Lock.Type)
	if mode == meta.LockExclusive || !fl.weakens(r) {
		return false
	}
	return mode == 0 || !fl.unsure || mode <= fl.key || m.plant.unsureGranted
}

// mayLeave reports whether o, a lock request that ended, may have left a key in the store stronger than fl's owners need: a
// change of it was sent that did not succeed.
func (m *Machine) mayLeave(o *op, fl *fileLocks) bool {
	return fl.unsure && o.lmode > fl.need() && !m.plant.unsureLeft
}

// refusedWeaker has o's owner, whose downgrade is refused under an unsure key, hold in memory no more than it asked for: it
// relies on no more, and a flock's upgrade then drops it.
func (m *Machine) refusedWeaker(o *op, fl *fileLocks) {
	if mode, i := lockMode(o.req.Lock.Type), fl.owner(o.req.LockOwner); mode == meta.LockShared && fl.weakens(&o.req) && fl.owners[i].mode() > mode {
		m.holds(o, fl)
	}
}
