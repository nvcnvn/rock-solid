package fsclient

import (
	"bytes"
	"errors"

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
	v, err := volumeOf(h, a)
	if err != nil {
		g.missing = err.Error()
		g.send(ctx, h, true)
		return
	}
	g.missing, g.asking = "", false
	if g.plant.startUnsized {
		v.Size = g.cfg.Size
	}
	g.cfg.Pool, g.cfg.CaseIndex, g.cfg.Size = v.Pool, v.CaseIndex, v.Size
	if g.m != nil {
		g.m.cfg.Pool, g.m.cfg.CaseIndex, g.m.cfg.Size = v.Pool, v.CaseIndex, v.Size
	}
	if ctx.Now < g.until {
		g.replay(ctx)
	}
}

// Why a read of the volume's record gives a mount no pool.
var (
	errNoRecord = errors.New("no record")
	errDeleting = errors.New("the volume is deleting")
	errNoPool   = errors.New("the record names no pool")
)

// volumeOf is the volume's record that a, the answer to h, holds, or why it gives the mount no pool.
func volumeOf(h *sentRead, a *meta.ReadAnswer) (meta.Volume, error) {
	switch {
	case a.Err != nil:
		return meta.Volume{}, a.Err
	case len(a.KVs) != 1 || !bytes.Equal(a.KVs[0].Key, h.rd.Start):
		return meta.Volume{}, errNoRecord
	}
	v, err := meta.DecodeVolume(a.KVs[0].Value)
	switch {
	case err != nil:
	case v.Deleting:
		err = errDeleting
	case v.Pool == 0:
		err = errNoPool
	}
	return v, err
}

// Waiting says why the mount cannot serve yet, "" once it can.
func (g *Mount) Waiting() string {
	switch {
	case g.m == nil:
		return "no session: the control plane has not started one for this node"
	case !g.mapped:
		return "no shard map: no membership answer from the control plane's leader"
	case g.cfg.Pool == 0 && g.missing != "":
		return "its volume's record: " + g.missing
	case g.cfg.Pool == 0:
		return "its volume's record: no answer from the record's metadata group"
	}
	return ""
}

// VolumeMissing says why the last read of the volume's record gave the mount no pool, "" once one
// did or before any answered.
func (g *Mount) VolumeMissing() string { return g.missing }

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
