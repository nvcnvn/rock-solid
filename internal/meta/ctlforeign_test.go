package meta

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// storageDrive is a storage node's drive holding written chunks, its log checkpointed when
// checkpointed is set.
func storageDrive(t *testing.T, checkpointed bool) *storetest.SimDisk {
	d := storetest.NewSimDisk(1)
	cfg := storetest.Config()
	if checkpointed {
		cfg.Log.MaxReplayBytes = 256 << 10
	}
	r := storetest.NewRig(t, d, cfg)
	for i := range 200 {
		r.OK(r.Write(storetest.Chunk(uint32(i%8)+1), 0, storetest.Fill(core.BlockSize, byte(i)), 0))
	}
	if got := r.S.Log().Manifest().LSN != 0; got != checkpointed {
		t.Fatalf("the storage drive's log checkpointed: %v", got)
	}
	r.Settle()
	d.Restart()
	return d
}

// A voter started on a storage drive, which shares the control plane's superblock, refuses its
// log, whether or not the store checkpointed it, and writes nothing on it.
func TestCtlRefusesAStorageDrivesLog(t *testing.T) {
	for _, checkpointed := range []bool{false, true} {
		d := storageDrive(t, checkpointed)
		before := d.D.Read(0, d.Blocks())
		r := &hostRun{t: t, lc: ctlLogConfig(), hs: make([]*CtlHost, 1), pool: sim.NewPool(16<<20, 0), now: 5_000_000, failing: true,
			fresh: make([]bool, 1), down: make([]bool, 1), paused: make([]bool, 1), holders: make([]*lease.Holder, 1), grantors: make([]*lease.Grantor, 1)}
		r.disks = append(r.disks, d.D)
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			h, err := OpenCtlHost(ctx, r.config(0), r.lc, d.Blocks(), out)
			if err != nil {
				t.Fatal(err)
			}
			r.hs[0] = h
		})
		r.h = r.hs[0]
		r.drain()
		if !errors.Is(r.h.Err(), ErrNotCtlLog) {
			t.Fatalf("checkpointed %v: a voter on a storage drive's log stopped with %v, started %v", checkpointed, r.h.Err(), r.h.Shard() != nil)
		}
		if !bytes.Equal(d.D.Read(0, d.Blocks()), before) {
			t.Fatalf("checkpointed %v: the voter changed the storage drive", checkpointed)
		}
	}
}

// A storage node started on a control-plane voter's drive refuses its log, whether or not the
// voter checkpointed it, and writes nothing on it. 3000 Txns leave a tree whose runs do not load
// as a chunk index, which the store reads before it replays the voter's rounds.
func TestAStorageNodeRefusesAControlPlanesLog(t *testing.T) {
	for _, checkpointed := range []bool{false, true} {
		lc := ctlLogConfig()
		if checkpointed {
			lc.MaxReplayBytes = 64 << 10
		}
		r := newHostGroupOn(t, 1, lc)
		r.lead()
		txns := uint64(0)
		if checkpointed {
			txns = 3000
		}
		for k := uint64(1); k <= txns; k++ {
			if a := r.txnAt(0, k, string(storetest.Fill(200, byte(k)))); a == nil || a.Err != nil {
				t.Fatalf("checkpointed %v: Txn %d got %+v", checkpointed, k, a)
			}
		}
		if got := r.h.Log().Manifest().LSN != 0; got != checkpointed {
			t.Fatalf("the voter's log checkpointed: %v", got)
		}
		r.hs[0].Close()
		d := storetest.NewSimDiskOf(1, ctlGeometry.DiskBlocks()*core.BlockSize)
		d.D = r.disks[0]
		before := d.D.Read(0, d.Blocks())
		s, act, _ := storetest.StartRig(t, d, storetest.Config(), core.NewRand(1))
		if act != chunkstore.StartFailed || !errors.Is(s.S.Err(), chunkstore.ErrNotStorageLog) {
			t.Fatalf("checkpointed %v: a storage node on a voter's log: %v, %v", checkpointed, act, s.S.Err())
		}
		if !bytes.Equal(d.D.Read(0, d.Blocks()), before) {
			t.Fatalf("checkpointed %v: the storage node changed the voter's drive", checkpointed)
		}
	}
}
