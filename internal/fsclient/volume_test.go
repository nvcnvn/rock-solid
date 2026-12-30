package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// mapMount hands g the run's shard map and disks, which makes it mapped.
func mapMount(ctx *core.Context, g *Mount, out *MountOutput) {
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
	}
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
}

// answerRecord answers the Read of volume vol's record among out's actions with kvs, failing t if
// there is none.
func answerRecord(t *testing.T, ctx *core.Context, g *Mount, out *MountOutput, kvs []meta.KV) {
	t.Helper()
	key, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range out.Actions {
		var rd meta.Read
		if a.Kind != core.ActNetSend || meta.DecodeRead(ctx.Pool, &a.Msg, &rd) != nil || string(rd.Start) != string(key) {
			continue
		}
		group, _, token, _ := meta.Peek(&a.Msg)
		var m core.Msg
		if err := meta.EncodeReadAnswer(ctx.Pool, group, &meta.ReadAnswer{Token: token, KVs: kvs}, &m); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: a.Peer, Msg: m}, out)
		return
	}
	t.Fatalf("no Read of the volume's record in %+v", out.Actions)
}

// A mount given no pool reads its volume's record once mapped and serves nothing before it: an
// absent or deleting record is read again after a wait, which the mount reports, and the record's pool, case_index and size are the ones
// its chunks, Txns and statfs then use, with its pool's available figure.
func TestAMountTakesItsPoolAndCaseIndexFromItsVolumesRecord(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.Settled()
	out := &MountOutput{}
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 9, Live: []uint64{7}, Incs: []uint64{9}})
	g.SetSession(ctx, 7, meta.SessionLease, out)
	mapMount(ctx, g, out)
	g.SetSession(ctx, 7, meta.SessionLease, out)
	frame := fuseproto.AppendRequest(nil, &fuseproto.Request{Opcode: fuseproto.OpGetattr, Unique: 2, NodeID: meta.RootInode})
	if err := g.Request(ctx, 0, frame, out); err != nil {
		t.Fatal(err)
	}
	if g.Ready() || len(g.waiting) != 1 {
		t.Fatalf("before the record: ready %t, %d requests held", g.Ready(), len(g.waiting))
	}
	answerRecord(t, ctx, g, out, nil)
	if g.Ready() || slices.ContainsFunc(out.Actions, func(a core.Action) bool { return a.Kind == core.ActNetSend }) || g.VolumeMissing() != "no record" {
		t.Fatalf("an absent record: ready %t, missing %q, actions %+v", g.Ready(), g.VolumeMissing(), out.Actions)
	}
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	again := func(v meta.Volume) {
		ctx.Now += raftshard.ElectionTick * raftshard.TickInterval
		out.Reset()
		g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: MountTimer}, out)
		answerRecord(t, ctx, g, out, []meta.KV{{Key: key, Value: meta.AppendVolume(nil, &v)}})
	}
	if again(meta.Volume{Pool: 2, Deleting: true}); g.Ready() || g.VolumeMissing() != "the volume is deleting" {
		t.Fatalf("a deleting record: ready %t, missing %q", g.Ready(), g.VolumeMissing())
	}
	again(meta.Volume{Pool: 2, Size: 1 << 30, CaseIndex: true})
	g.SetSession(ctx, 7, meta.SessionLease, out)
	if !g.Ready() || len(g.waiting) != 0 || g.m.Pending() != 1 || g.VolumeMissing() != "" {
		t.Fatalf("after the record: ready %t, %d requests held, %d in hand, missing %q", g.Ready(), len(g.waiting), g.m.Pending(), g.VolumeMissing())
	}
	if f := g.m.file(5); f.Pool != 2 || g.m.cfg.Size != 1<<30 {
		t.Fatalf("a chunk of the volume goes to pool %d, its size is %d", f.Pool, g.m.cfg.Size)
	}
	if g.SetPools([]meta.PoolGrant{{Pool: 1, Available: 3}, {Pool: 2, Available: 7}}); !g.m.use.poolKnown || g.m.use.avail != 7 {
		t.Fatalf("the pool's available figure taken as %d", g.m.use.avail)
	}
	o := g.m.newOp()
	if g.m.mutating(o); !o.fs.CaseIndex {
		t.Fatal("a Txn of the volume keeps no case_index")
	}
}

// A shard map that brings a voter on a node the mount has sent nothing to greets it at once, with
// no metadata call: a mount that only reads and writes its open files makes none, and a new owner
// there could not otherwise reach it to ask for its re-registration.
func TestANewMapGreetsANewVoterWithNoCall(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	out := &MountOutput{}
	mapMount(ctx, g, out)
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
	}
	plan.Voters[2] = meta.Replica{ID: 4, Node: 9, Disk: 20}
	disks = append(disks, meta.DiskAddr{Disk: 20, At: core.NodeID{Node: 9, Loop: 1}})
	out.Reset()
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	if !slices.ContainsFunc(out.Actions, func(a core.Action) bool { return greeting(a) && a.Peer == core.NodeID{Node: 9, Loop: 1} }) {
		t.Fatalf("the new voter on node 9 got no greeting: %+v", out.Actions)
	}
}

// A mount whose membership lacks a voter's disk, as the control plane's answer does once the
// voter's node has been down past node_down_after, still takes the shard map, reads its volume's
// record from the voters it has loops for, never the other, and serves (#196).
func TestAMountStartsWhileAVotersNodeIsDown(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.Settled()
	out := &MountOutput{}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	var disks []meta.DiskAddr
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		if i > 0 {
			disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
		}
	}
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	if i := slices.IndexFunc(out.Actions, func(a core.Action) bool { return a.Kind == core.ActNetSend && a.Peer.Node == 0 }); i >= 0 {
		t.Fatalf("sent to the down voter: %+v", out.Actions[i])
	}
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	answerRecord(t, ctx, g, out, []meta.KV{{Key: key, Value: meta.AppendVolume(nil, &meta.Volume{Pool: 2})}})
	g.SetSession(ctx, 7, meta.SessionLease, out)
	if !g.Ready() || g.Waiting() != "" {
		t.Fatalf("the mount is not ready, waiting for %q", g.Waiting())
	}
}

// A mount started while voter 0's node is down follows a NotLeader naming node 0 nowhere, and
// once the membership hands it node 0's disk again, to that disk's loop (#196 review).
func TestAMountStartedWhileAVoterIsDownReachesItOnceBack(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.Settled()
	out := &MountOutput{}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	var disks []meta.DiskAddr
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		if i > 0 {
			disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
		}
	}
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	notLeader := func(term uint64) {
		t.Helper()
		for _, a := range out.Actions {
			var rd meta.Read
			if a.Kind != core.ActNetSend || meta.DecodeRead(ctx.Pool, &a.Msg, &rd) != nil {
				continue
			}
			group, _, token, _ := meta.Peek(&a.Msg)
			if token == 0 {
				continue
			}
			var m core.Msg
			if err := meta.EncodeReadAnswer(ctx.Pool, group, &meta.ReadAnswer{Token: token, Err: meta.NotLeader{Group: group, Leader: 1, Node: 0, Term: term}}, &m); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: a.Peer, Msg: m}, out)
			return
		}
		t.Fatalf("no Read in %+v", out.Actions)
	}
	notLeader(2)
	for _, a := range out.Actions {
		if a.Kind == core.ActNetSend && a.Peer.Node == 0 {
			t.Fatalf("sent to the down voter: %+v", a)
		}
	}
	ctx.Now += raftshard.ElectionTick * raftshard.TickInterval
	out.Reset()
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: MountTimer}, out)
	disks = append(disks, meta.DiskAddr{Disk: metaDisk(0), At: core.NodeID{Node: 0, Loop: 5}})
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	notLeader(3)
	if !slices.ContainsFunc(out.Actions, func(a core.Action) bool {
		return a.Kind == core.ActNetSend && a.Peer == core.NodeID{Node: 0, Loop: 5}
	}) {
		t.Fatalf("the voter back on node 0 got nothing: %+v", out.Actions)
	}
}

// What a mount can miss of a disk's address: heartbeats' answers lost for 30 s, a new leader's answer that leaves the disk
// out, and a disk back at another loop. A held write goes within ClientRetryAfter of the first answer that names the disk,
// and one sent to the old loop goes to the new one within ClientResendAfter with no new table.
func TestAWriteFindsADiskWhoseAddressCameLateLeftOrMoved(t *testing.T) {
	all := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	moved := []meta.DiskAddr{all[0], all[1], {Disk: 3, At: core.NodeID{Node: 77, Loop: 2}}}
	for _, c := range []struct {
		name          string
		first, then   []meta.DiskAddr
		between       []meta.DiskAddr
		quiet, within core.Tick
		want          core.NodeID
	}{
		{"answers lost for 30 s", all[:2], all, nil, 30_000_000, chunkstore.ClientRetryAfter, all[2].At},
		{"a new leader's answer without the disk first", all[:2], all, all[:1], 0, chunkstore.ClientRetryAfter, all[2].At},
		{"known, then left out by a new leader", all, all[:1], nil, 0, chunkstore.ClientResendAfter, all[2].At},
		{"moved", all, moved, nil, 0, chunkstore.ClientResendAfter, moved[2].At},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
			g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
			out := &MountOutput{}
			tbl := runTable()
			g.SetSession(ctx, 7, meta.SessionLease, out)
			g.SetMembership(ctx, nil, c.first, out)
			g.SetTable(ctx, &tbl, nil, out)
			f := chunkstore.File{Pool: 1, Volume: vol, Inode: 2}
			for core.PGIndexOf((core.ChunkID{Volume: vol, Inode: f.Inode}).Hash(), 4) != 2 {
				f.Inode++
			}
			g.chunked(ctx, func(o *chunkstore.ClientOutput) {
				if err := g.cl.Write(ctx, 1, f, 0, []byte("a"), false, o); err != nil {
					t.Fatal(err)
				}
			})
			writes := func(d core.Tick) (to []core.NodeID) {
				for end := ctx.Now + d; ; ctx.Now += chunkstore.ClientRetryAfter {
					g.SetSession(ctx, 7, meta.SessionLease, out)
					g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.ClientTimer}, out)
					for _, a := range out.Actions {
						if k, err := chunkstore.Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && err == nil && k == chunkstore.KindWrite {
							to = append(to, a.Peer)
						}
					}
					out.Reset()
					if ctx.Now >= end {
						return to
					}
				}
			}
			before := writes(c.quiet)
			if known := len(c.first) == 3; known != (len(before) > 0) {
				t.Fatalf("before the change the write went to %v", before)
			}
			if c.between != nil {
				g.SetMembership(ctx, nil, c.between, out)
				if to := writes(1_000_000); len(to) != 0 {
					t.Fatalf("with no address the write went to %v", to)
				}
			}
			g.SetMembership(ctx, nil, c.then, out)
			if to := writes(c.within); !slices.Equal(to, []core.NodeID{c.want}) {
				t.Fatalf("the write went to %v, want one to %v within %d µs", to, c.want, c.within)
			}
		})
	}
}
