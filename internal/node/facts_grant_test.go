package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A daemon keeps its grant whatever answer shrinks it: blocks it buffered under the old grant, or
// flushed since the heartbeat the new grant answers, are not past the new one, and its facts say
// nothing breaks.
func TestAShrunkGrantIsNotReportedAsBroken(t *testing.T) {
	for _, c := range []struct {
		name            string
		buffer, flushed uint64
		grant           uint64
	}{
		{"buffered under the old grant, the new one 0 as the pool's floors pass its cap", 90, 0, 0},
		{"flushed since the heartbeat a smaller grant answers", 90, 90, 20},
	} {
		var g meta.GrantClient
		g.Buffer(runPool, 1, 0)
		b := meta.SessionBeat{Session: 1, Request: 1}
		g.Beat(&b)
		g.Answer(&meta.SessionAnswer{Request: 1, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: runPool, Grant: 100}}})
		if !g.Buffer(runPool, c.buffer, 0) {
			t.Fatalf("%s: a grant of 100 refuses %d blocks", c.name, c.buffer)
		}
		b = meta.SessionBeat{Session: 1, Request: 2}
		g.Beat(&b)
		g.Flushed(runPool, c.flushed)
		g.Answer(&meta.SessionAnswer{Request: 2, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: runPool, Grant: c.grant}}})
		if g.Buffer(runPool, 1, 0) {
			t.Fatalf("%s: the daemon buffers past its shrunk grant", c.name)
		}
		for _, h := range g.Held(nil) {
			f := ops.Grant{Pool: uint32(h.Pool), Grant: h.Grant, Buffered: h.Buffered, Flushed: h.Flushed}
			if over := f.Over(); over != "" {
				t.Errorf("%s: a daemon keeping its grant is reported as %q (%+v)", c.name, over, f)
			}
		}
	}
}
