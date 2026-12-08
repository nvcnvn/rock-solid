package looptest

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// staller is an owner machine that fails its log's items stalled for room as the store does when
// its cleaner finds no victim: in its own output, which the round driver never reads.
type staller struct {
	out disklog.Output
}

func (m *staller) OnEvent(_ *core.Context, _ *core.Event, out []core.Action) []core.Action {
	return out
}

func (m *staller) OnLog(ctx *core.Context, lg *loop.Log, _ *disklog.Event, out []core.Action) []core.Action {
	if log := lg.Log(); log.Stalled() {
		log.FailStalled(ctx, &m.out)
		out = append(out, m.out.Actions...)
		m.out.Reset()
	}
	return out
}

// TestAShardIsToldOnlyItsOwnRecordsOutcome hands the log one batch of two shards' blobs on a disk
// with room for the first's alone: the stall fails the second's, while the first's lands. The
// first is told durable with its place, the second ErrNoSpace: a shard told failed restarts on
// storage lacking its round, so a round that landed would outlive it in the log (floorf1 review
// B1).
func TestAShardIsToldOnlyItsOwnRecordsOutcome(t *testing.T) {
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	node := s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {})
	pool := sim.NewPool(16<<20, 0)
	cfg := roundLogConfig(0)
	geo, err := disklog.GeometryFor(16 * core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.Context{Now: 1, Raw: 1, Pool: pool}
	var out disklog.Output
	log, err := disklog.Format(&ctx, cfg, disklog.Superblock{LogID: 1, Geometry: geo}, 1, &out)
	if err != nil {
		t.Fatal(err)
	}
	for len(out.Actions) > 0 {
		acts := append([]core.Action(nil), out.Actions...)
		out.Reset()
		for i := range acts {
			log.OnEvent(&ctx, &core.Event{Kind: core.EvDiskDone, IO: acts[i].IO}, &out)
		}
	}
	k := NewKernel(s, node.ID())
	var drv diskDriver
	l := loop.New(loop.Config{Node: node.ID(), Pool: pool}, k, &staller{}, &drv)
	dr, err := NewDisk(k, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.AttachDisk(dr); err != nil {
		t.Fatal(err)
	}
	drv.r = dr
	AddWithDisk(node, k, l, dr)
	lg := l.AttachLog(log, cfg, 1, logIOs, 1)
	run := func() {
		for s.Step() {
		}
	}
	fill := &stub{l: l, pool: pool, kind: 99, size: 2 * core.BlockSize}
	fill.id = l.AddShard(fill, lg)
	for range 2 {
		fill.propose(0)
		run()
	}
	if fill.err != nil || fill.durable != 2 {
		t.Fatalf("the filler: %d durable, %v", fill.durable, fill.err)
	}
	landed := &stub{l: l, pool: pool, size: core.BlockSize}
	drained := &stub{l: l, pool: pool, size: 2 * core.BlockSize}
	landed.id, drained.id = l.AddShard(landed, lg), l.AddShard(drained, lg)
	landed.propose(0)
	drained.propose(0)
	run()
	if !errors.Is(drained.err, disklog.ErrNoSpace) || drained.told != 1 {
		t.Fatalf("the shard whose blob had no room was told %d times, %v", drained.told, drained.err)
	}
	if landed.err != nil || len(landed.refs) != 1 || landed.refs[0].LSN == 0 {
		t.Fatalf("the shard whose blob landed was told %v with places %v", landed.err, landed.refs)
	}
}
