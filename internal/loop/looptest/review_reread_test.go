package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device whose log has many headers that fail every read names one block once, opens within seconds, and names each
// record it gave up once.
func TestReviewADeviceWithManyBadHeadersSaysSoOnce(t *testing.T) {
	for _, bad := range []int{2, 8, 20} {
		sd := storetest.NewSimDisk(1)
		r := storetest.NewRig(t, sd, storetest.Config())
		for i := range uint32(2*bad + 2) {
			r.OK(r.Write(storetest.Chunk(i+1), 0, storetest.Fill(core.BlockSize, byte(i+1)), 0))
		}
		for i := range uint32(bad) {
			e, ok := r.S.Index().Lookup(storetest.PoolID, storetest.Chunk(2*i+2), 0)
			if !ok || e.Header == 0 {
				t.Fatal("no record")
			}
			sd.D.StickyBad(e.Header, e.Header, sim.FailIO)
		}
		s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
		n := s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {})
		k := NewKernel(s, n.ID())
		pool := sim.NewPool(storetest.PoolBytes, 0)
		dr, err := NewDisk(k, sd.D, pool)
		if err != nil {
			t.Fatal(err)
		}
		m := &deviceOnLoop{cfg: node.DeviceConfig{Device: 7, Blocks: sd.Blocks(), Store: storetest.Config(), Seed: 1}}
		l := loop.New(loop.Config{Node: n.ID(), Pool: pool}, k, m, diskDriver{dr})
		if err := l.AttachDisk(dr); err != nil {
			t.Fatal(err)
		}
		m.lg = l.AttachLog(nil, storetest.Config().Log, chunkstore.FirstLogIO, chunkstore.EndLogIO, 1)
		AddWithDisk(n, k, l, dr)
		l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: 1})
		from := k.Clocks().Boot
		for i := 0; i < 1<<20 && m.opened+m.failed == 0 && s.Step(); i++ {
		}
		took := k.Clocks().Boot - from
		if m.opened != 1 || len(m.rereads) != 1 || took > 5_000_000 {
			t.Fatalf("%d bad headers: opened %d, failed %d, waits named %v, %d us", bad, m.opened, m.failed, m.rereads, took)
		}
		if got := m.d.Store().Overwritten(); len(got) != bad {
			t.Errorf("%d bad headers: the device names %d records given up: %v", bad, len(got), got)
		}
	}
}
