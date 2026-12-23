package fsclient

import "github.com/nvcnvn/rock-solid/internal/core"

// Opener asks for the credentials of process PID beyond its request's, for a CREATE that opens a
// file already there, or with Call for the system call thread PID waits in; OpenerDone settles Token.
type Opener struct {
	Token uint64
	PID   uint32
	Call  bool
}

// Creds is a process's credentials beyond a request's: its supplementary groups, and Override when
// it holds CAP_DAC_OVERRIDE. For an Opener with Call it is Call alone.
type Creds struct {
	Groups   []uint32
	Override bool
	Call     Call
}

// OpenerDone hands the CREATE that asked Opener token its opener's credentials, nil when they
// could not be read, as of a process that exited, which answers EACCES, or a SETATTR its call.
func (m *Machine) OpenerDone(ctx *core.Context, token uint64, c *Creds, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	o.known = c != nil
	if c != nil {
		o.creds.Groups, o.creds.Override, o.creds.Call = append(o.creds.Groups[:0], c.Groups...), c.Override, c.Call
	}
	m.run(o, out)
}
