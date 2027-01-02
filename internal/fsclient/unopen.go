package fsclient

import "github.com/nvcnvn/rock-solid/internal/meta"

// unregister closes at its owner the file whose open o asked for and has no handle of, as the owner may have
// registered it: left there, it would keep an unlinked file's space until the session ends.
func (m *Machine) unregister(o *op, out *Output) {
	ino := o.registers
	if o.registers = 0; ino == 0 || o.session != m.cfg.Session || m.plant.failedOpenLeft {
		return
	}
	c := m.newOp()
	c.req.Opcode, c.req.NodeID = opUnopen, ino
	m.run(c, out)
}

// unopen sends unregister's close, in its turn among the file's opens and closes, unless the mount has the file open by then.
func (m *Machine) unopen(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	if o.step == 0 {
		if !m.lock(o, n) {
			return
		}
		if o.session == m.cfg.Session && m.opens(n) == 0 {
			m.get(o, 0, ino, meta.InodeAttr, nil, out)
			m.reg(meta.RegRelease, o.session, out)
			o.step = 1
			return
		}
	}
	m.end(o, out)
	m.drop(ino, n)
}
