package node

import (
	"fmt"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// voterRep is a control-plane voter's loop: its host, formatted at the first boot and opened from
// its disk at every other. A boot on a wiped disk asks its peers first, as -format does, and stays
// fenced once they show the lost log was heard.
type voterRep struct {
	r         *nodesRun
	h         *meta.CtlHost
	out       meta.CtlHostOutput
	formatted bool
	pages     looptest.Pages
	// wiped is set by the crash that wiped the voter's disk; ask is its boot asking its peers since,
	// rng the boot's source.
	id    uint32
	wiped bool
	ask   *meta.CtlAsk
	rng   *core.Rand
	// grantor is the running host's, which grants the leader its lease.
	grantor *lease.Grantor
}

func ctlLog() disklog.Config {
	lc := disklog.DefaultConfig()
	lc.MaxRecordBytes, lc.ReadDepth, lc.NoReserve, lc.NoTrim, lc.Check = 64<<10, 4, true, true, true
	return lc
}

func (v *voterRep) boot(n *sim.Node) {
	v.r.boots[n.ID()]++
	v.id, v.rng = n.ID(), n.Fork()
	l := n.Start(sim.MachineFunc(v.onEvent), n.Disk(0))
	n.Call(l, func(ctx *core.Context, acts []core.Action) []core.Action {
		v.out.Reset()
		var err error
		switch {
		case v.wiped:
			v.ask = meta.NewCtlAsk(runGroup, n.ID(), v.rng.Uint64()|1, []uint32{firstVoter, firstVoter + 1, firstVoter + 2})
			v.ask.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: meta.AskTimer}, &v.out)
		case v.formatted:
			v.h, err = meta.OpenCtlHost(ctx, v.config(ctx), ctlLog(), ctlGeometry.DiskBlocks(), &v.out)
		default:
			cfg := v.config(ctx)
			v.h, err = meta.FormatCtlHost(ctx, cfg, ctlLog(), disklog.Superblock{LogID: v.rng.Uint64() | 1, Geometry: ctlGeometry}, &v.out)
			v.formatted = true
		}
		if err != nil {
			v.r.t.Fatal(err)
		}
		return append(acts, v.out.Actions...)
	})
}

// config is the voter's host configuration, its replica's boot state the three voters.
func (v *voterRep) config(ctx *core.Context) meta.Config {
	cs := raftpb.ConfState{}
	var peers []raftshard.Peer
	for i := range v.r.vs {
		cs.Voters = append(cs.Voters, uint64(i)+firstVoter)
		peers = append(peers, raftshard.Peer{ID: uint64(i) + firstVoter, Node: core.NodeID{Node: uint32(i) + firstVoter}})
	}
	st := raftshard.NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: cs}}); err != nil {
		v.r.t.Fatal(err)
	}
	seed := v.rng.Uint64()
	v.grantor = lease.NewGrantor(lease.DefaultConfig, v.rng.Uint64(), lease.Now(ctx))
	return meta.Config{Raft: raftshard.Config{Group: runGroup, ID: uint64(v.id), Peers: peers, Storage: st, Seed: seed, Timer: 1,
		Holder: lease.NewHolder(lease.DefaultConfig), Grantor: v.grantor},
		Tree: lsm.Config{MaxPiece: 32 << 10, StepBytes: int(ctlLog().CompactionStepBytes), Pages: &v.pages}, CheckEvery: v.r.disk.checkEvery, Release: v.r.disk.up.release(v.id, 0)}
}

func (v *voterRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	v.out.Reset()
	if v.ask != nil {
		v.ask.OnEvent(ctx, ev, &v.out)
		if ok, _ := v.ask.Done(); ok {
			h, err := v.ask.Format(ctx, v.config(ctx), ctlLog(), ctlGeometry, &v.out)
			if err != nil {
				v.r.t.Fatal(err)
			}
			v.h, v.ask = h, nil
		}
		return append(acts, v.out.Actions...)
	}
	v.h.OnEvent(ctx, ev, &v.out)
	if err := v.h.Err(); err != nil && v.r.voterErr == nil && !v.r.disk.up.refused(v.id, err) {
		v.r.voterErr = fmt.Errorf("at %d: %w", v.r.s.Time(), err)
	}
	return append(acts, v.out.Actions...)
}
