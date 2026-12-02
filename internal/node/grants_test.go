package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A node's heartbeat carries its mounts' asks, what they hold buffered, the grant and its issuer,
// and the cumulative flush count; the answer's grant is what they buffer under, and once their
// flushes reach half the reuse budget the node sends its heartbeat ahead of time, once the last
// was answered rate_gap ago, its timer armed once for then rather than at every pass.
func TestTheNodesHeartbeatCarriesItsMountsGrants(t *testing.T) {
	r := &run{t: t, n: New(Config{Node: 4, Release: 1, Ctls: []core.NodeID{ctl}, Group: group, Seed: 3, Client: true, Session: true}), ctx: core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(1<<20, 0)}}
	at := func(d core.Tick) { r.ctx.Now, r.ctx.Raw = r.ctx.Now+d, r.ctx.Raw+d }
	beats := func() []meta.SessionBeat {
		var bs []meta.SessionBeat
		for _, m := range r.sends(meta.KindSessionBeat) {
			var b meta.SessionBeat
			if err := meta.DecodeSessionBeat(r.ctx.Pool, &m, &b); err != nil {
				t.Fatal(err)
			}
			bs = append(bs, b)
		}
		return bs
	}
	issuer := meta.Issuer{Term: 2, Start: 5}
	answer := func(b meta.SessionBeat, grant uint64) {
		r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeRenewed(pool, group, 7, &meta.SessionAnswer{Request: b.Request, Raw: r.ctx.Raw, Status: meta.SessionRenewed, Issuer: issuer, Grants: []meta.PoolGrant{{Pool: 1, Grant: grant}}}, m)
		})
	}

	r.n.Start(&r.ctx, &r.out)
	ms := r.sends(meta.KindSessionStart)
	_, _, req, _ := meta.Peek(&ms[0])
	g := r.n.Grants()
	if g.Buffer(1, 3, r.ctx.Now) {
		t.Fatal("buffered with no grant")
	}
	r.from(ctl, func(pool core.BufPool, m *core.Msg) error { return meta.EncodeStarted(pool, group, req, 5, m) })
	bs := beats()
	if len(bs) != 1 || len(bs[0].Pools) != 1 || bs[0].Pools[0] != (meta.PoolBeat{Pool: 1, Ask: 3}) {
		t.Fatalf("heartbeats %+v", bs)
	}
	at(10)
	answer(bs[0], 100)
	gapEnd := r.ctx.Now + meta.ClientLease.RateGap
	if !g.Buffer(1, 100, r.ctx.Now) {
		t.Fatal("not buffered under the grant")
	}
	g.Flushed(1, 99)
	r.out.Reset()
	r.n.GrantsDue(&r.ctx, &r.out)
	if len(r.out.Actions) != 0 {
		t.Fatalf("acted before half the budget: %+v", r.out.Actions)
	}
	g.Flushed(1, 1)
	at(1)
	r.n.GrantsDue(&r.ctx, &r.out)
	if a := r.out.Actions; len(a) != 1 || a[0].Kind != core.ActSetTimer || a[0].Timer != SessionTimer || a[0].At != gapEnd {
		t.Fatalf("within rate_gap, half the budget did %+v, want the session timer armed at %d", a, gapEnd)
	}
	r.out.Reset()
	at(1)
	r.n.GrantsDue(&r.ctx, &r.out)
	if len(r.out.Actions) != 0 {
		t.Fatalf("the next pass within rate_gap did %+v", r.out.Actions)
	}
	at(gapEnd - r.ctx.Now)
	r.event(core.Event{Kind: core.EvTimer, Timer: SessionTimer})
	bs = beats()
	if len(bs) != 1 || bs[0].Issuer != issuer || bs[0].Pools[0] != (meta.PoolBeat{Pool: 1, Ask: 103, Held: 100, Flushed: 100}) {
		t.Fatalf("early heartbeats %+v", bs)
	}
	r.out.Reset()
	r.n.GrantsDue(&r.ctx, &r.out)
	if bs := beats(); len(bs) != 0 {
		t.Fatalf("a second early heartbeat in one window: %+v", bs)
	}
}
