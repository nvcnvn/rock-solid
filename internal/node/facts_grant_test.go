package node

import (
	"fmt"
	"strings"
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
		f := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 4, Release: 1, Roles: []string{"mount"}}, Session: ops.Session{ID: 1, Incarnation: 1}}
		for _, h := range g.Held(nil) {
			f.Session.Grants = append(f.Session.Grants, ops.Grant{Pool: uint32(h.Pool), Grant: h.Grant, Buffered: h.Buffered, Flushed: h.Flushed})
		}
		text, err := ops.Assess(&ops.Input{Reads: []ops.Read{{Node: 4, Facts: &f}}}).Explain("node", "node-4")
		want := fmt.Sprintf("grant    pool %d: %d blocks, %d buffered, %d flushed since the heartbeat its answer named; budget %d blocks", runPool, c.grant, f.Session.Grants[0].Buffered, f.Session.Grants[0].Flushed, (1+meta.ReuseBudget)*c.grant)
		if err != nil || len(f.Session.Grants) != 1 || !strings.Contains(text, want) || strings.Contains(text, "past") {
			t.Errorf("%s: explain node of a daemon keeping its grant prints no %q: %v\n%s", c.name, want, err, text)
		}
	}
}
