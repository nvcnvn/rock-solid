package fsclient

import (
	"bytes"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// askVolume reads the volume's record once the mount is mapped, unless its config gave the pool
// or a read of it is in flight.
func (g *Mount) askVolume(ctx *core.Context) {
	if g.cfg.Pool != 0 || !g.mapped || g.asking {
		return
	}
	key, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: g.cfg.Volume, Tag: meta.VolumeRecord})
	if err != nil {
		panic(err)
	}
	g.asking = true
	g.send(ctx, &sentRead{record: true, rd: meta.Read{Start: key, End: append(key, 0), Limit: 1}}, false)
}

// tookVolume takes the answer a to h, the read of the volume's record: the record's pool,
// case_index and size become the mount's. An error, no record or one deleting reads it again after the
// router's election wait: the volume may be created after the node starts.
func (g *Mount) tookVolume(ctx *core.Context, h *sentRead, a *meta.ReadAnswer) {
	if a.Err != nil || len(a.KVs) != 1 || !bytes.Equal(a.KVs[0].Key, h.rd.Start) {
		g.send(ctx, h, true)
		return
	}
	v, err := meta.DecodeVolume(a.KVs[0].Value)
	if err != nil || v.Deleting || v.Pool == 0 {
		g.send(ctx, h, true)
		return
	}
	g.asking = false
	g.cfg.Pool, g.cfg.CaseIndex, g.cfg.Size = v.Pool, v.CaseIndex, v.Size
	if g.m != nil {
		g.m.cfg.Pool, g.m.cfg.CaseIndex, g.m.cfg.Size = v.Pool, v.CaseIndex, v.Size
	}
	if ctx.Now < g.until {
		g.replay(ctx)
	}
}

// SetPools takes the pools' figures of the node's last membership answer, of which the machine
// keeps its pool's available figure for statfs.
func (g *Mount) SetPools(pools []meta.PoolGrant) {
	if g.m == nil {
		return
	}
	for _, p := range pools {
		if p.Pool == g.cfg.Pool {
			g.m.SetPool(p.Available)
		}
	}
}
