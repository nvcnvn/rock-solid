package fsclient

import (
	"errors"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// chunk makes one chunk-client call. A flush the client refuses for want of pool waits to be sent
// again, as a shortage of this node's memory loses no acknowledged write; any other call it cannot
// take, or made while take has no client in place, completes each chunk it covers with an error,
// which the machine answers EIO.
func (g *Mount) chunk(ctx *core.Context, c *ChunkCall) {
	var err error
	if !c.Read && ctx.Now >= g.until && !g.plant.writeLapsed {
		if n := len(g.writes); n < cap(g.writes) {
			g.writes = g.writes[:n+1]
		} else {
			g.writes = append(g.writes, heldWrite{})
		}
		w := &g.writes[len(g.writes)-1]
		w.c, w.data = *c, append(w.data[:0], c.Data...)
		w.c.Data = w.data
		return
	}
	if g.cl == nil {
		g.failed(ctx, c)
		return
	}
	g.chunked(ctx, func(o *chunkstore.ClientOutput) {
		switch {
		case c.Read:
			err = g.cl.Read(ctx, c.Token, c.File, c.Off, c.N, o)
		case c.Punch != 0:
			err = g.cl.PunchAt(ctx, c.Token, c.File, c.Off, c.Punch, c.At, o)
		default:
			err = g.cl.Write(ctx, c.Token, c.File, c.Off, c.Data, c.Granted, o)
		}
	})
	if err != nil && c.Granted && errors.Is(err, core.ErrPoolExhausted) && !g.plant.flushDropped {
		g.refused = append(g.refused, *c)
		return
	}
	if err != nil && !g.plant.dropRefused {
		g.failed(ctx, c)
	}
}

// failed completes each chunk c covers with an error, which the machine answers EIO.
func (g *Mount) failed(ctx *core.Context, c *ChunkCall) {
	for off, n := c.Off, c.len(); off < c.Off+n; off = (off/core.ChunkSize + 1) * core.ChunkSize {
		done := chunkstore.Completion{Token: c.Token, Off: off, Status: chunkstore.StatusMissing, Buf: core.NoBuf}
		g.feed(ctx, func(o *Output) { g.m.ChunkDone(ctx, &done, o) })
	}
}

// chunked runs f on the chunk client, under the session lease as it stands, and hands each completion to the machine.
func (g *Mount) chunked(ctx *core.Context, f func(o *chunkstore.ClientOutput)) {
	o := g.couts.get()
	defer g.couts.put()
	o.Reset()
	if !g.plant.writeLapsed {
		g.cl.SetLease(ctx, g.until, o)
	}
	f(o)
	g.out.Actions = append(g.out.Actions, o.Actions...)
	g.fetch = max(g.fetch, o.Fetch)
	for i := range o.Done {
		g.feed(ctx, func(out *Output) { g.m.ChunkDone(ctx, &o.Done[i], out) })
	}
}
