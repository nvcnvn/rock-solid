package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A new owner's ask to re-register can reach a mount before a membership names the loop of any of
// the group's voters, as after a restart of everything. The mount's Read then goes to loop 0 of the
// owner's node, which hosts no replica: its answer has the mount send the Read to the owner's loop
// once the membership names it, whether or not that node serves a mount too.
func TestAReadAskedForBeforeAnyLoopIsNamedReachesTheOwner(t *testing.T) {
	for _, mount := range []Mount{nil, &procMount{}} {
		ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 1<<20)}, 0)}
		store := newProc(mount, false)
		store.Begin(ctx)
		g := fsclient.NewMount(fsclient.Config{Volume: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
		g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
		g.Settled()
		out := &fsclient.MountOutput{}
		g.SetSession(ctx, 7, meta.SessionLease, out)
		owner := core.NodeID{Node: 1, Loop: 1}
		plans := []meta.Group{{ID: runGroup}, {ID: runGroup + 1, Start: []byte{meta.SpaceCtl + 1}, Voters: []meta.Replica{{ID: 1, Node: owner.Node, Disk: 5}}}}
		// pass hands the store's loop 0 what the mount sent it and the mount the answers, and
		// reports whether a Read reached the owner.
		pass := func() (reached bool) {
			for len(out.Actions) > 0 {
				acts := append([]core.Action(nil), out.Actions...)
				out.Reset()
				for _, a := range acts {
					_, kind, token, ok := meta.Peek(&a.Msg)
					if a.Kind != core.ActNetSend || !ok || kind != meta.KindRead || token == 0 {
						continue
					}
					if a.Peer == owner {
						reached = true
						continue
					}
					store.Begin(ctx)
					for _, r := range store.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 8}, Msg: a.Msg}, nil) {
						if r.Kind == core.ActNetSend && r.Peer == (core.NodeID{Node: 8}) {
							g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: a.Peer, Msg: r.Msg}, out)
						}
					}
				}
			}
			return reached
		}
		ask := func() {
			ev := core.Event{Kind: core.EvNetRecv, Peer: owner}
			if err := meta.EncodeReclaim(ctx.Pool, runGroup+1, 7, 2, &ev.Msg); err != nil {
				t.Fatal(err)
			}
			g.OnEvent(ctx, &ev, out)
		}
		g.SetMembership(ctx, plans, []meta.DiskAddr{}, out)
		ask()
		reached := pass()
		g.SetMembership(ctx, plans, []meta.DiskAddr{{Disk: 5, At: owner}}, out)
		for range 20 {
			ctx.Now += meta.ReclaimGap
			g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: fsclient.MountTimer}, out)
			ask()
			reached = pass() || reached
		}
		if !reached {
			t.Errorf("mount beside the store %v: no Read of the mount reached the owner in 2 s of asks", mount != nil)
		}
	}
}

// Loop 0 of a node hosts no metadata replica, and answers a Read or an export read sent to it so rather than drop it: the
// sender has no timeout.
func TestTheFirstLoopRefusesAReadOfAGroupItDoesNotHost(t *testing.T) {
	for name, encode := range map[string]func(core.BufPool, *core.Msg) error{
		"Read": func(p core.BufPool, m *core.Msg) error {
			return meta.EncodeRead(p, runGroup+1, 7, &meta.Read{Limit: 1}, m)
		},
		"export": func(p core.BufPool, m *core.Msg) error {
			return meta.EncodeExportRead(p, runGroup+1, 7, &meta.ExportRead{}, m)
		},
	} {
		for _, mount := range []Mount{nil, &procMount{}} {
			ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 1<<20)}, 0)}
			p := newProc(mount, false)
			p.Begin(ctx)
			ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 8}}
			if err := encode(ctx.Pool, &ev.Msg); err != nil {
				t.Fatal(err)
			}
			answered := false
			for _, a := range p.OnEvent(ctx, &ev, nil) {
				_, _, token, ok := meta.Peek(&a.Msg)
				answered = answered || a.Kind == core.ActNetSend && a.Peer == ev.Peer && ok && token == 7
			}
			if !answered {
				t.Errorf("mount beside the store %v: loop 0 dropped the %s", mount != nil, name)
			}
		}
	}
}
