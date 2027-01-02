package fsclient

import "slices"

// GrantGID marks the holder's request (prototype).
const GrantGID = 0x52534744

// granting reports a grant of ino that waits for the kernel's drop or size.
func (m *Machine) granting(ino uint64) bool {
	return slices.ContainsFunc(m.locks, func(fl *fileLocks) bool {
		return fl.ino == ino && fl.busy != nil && !fl.busy.ended && fl.busy.step >= 4 && fl.busy.step <= 6
	})
}

// behindGrant has o, whose answer carries ino's attributes, wait for the end of a grant of ino, but for the grant's own request.
func (m *Machine) behindGrant(o *op, ino uint64) bool {
	if o.req.GID == GrantGID || !m.granting(ino) {
		return false
	}
	m.grantBehind = append(m.grantBehind, o)
	return true
}

// letBehind runs the requests whose grant ended.
func (m *Machine) letBehind(out *Output) {
	ps := m.grantBehind
	m.grantBehind = nil
	for _, p := range ps {
		if ino, _ := attrWait(p); m.granting(ino) {
			m.grantBehind = append(m.grantBehind, p)
			continue
		}
		m.run(p, out)
	}
}
