package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// SweepTimer is the resend timer of a device's sweeper client, and SweepTimer+1 the timer that
// calls its sweepers again: at once while a pass has more of the index to read, else every
// SweepIdle while the table lists a volume unswept.
const SweepTimer core.TimerID = 0x73776570 << 32

// SweepIdle is how long a device's sweepers wait before they are called again with no answer.
const SweepIdle = core.Tick(50_000)

// sweepTokens is the tokens each Sweeper of a device takes, each new one's above every earlier
// one's, so an answer to a dropped one's punch matches no live one.
//
// ponytail: 2^40 punches per Sweeper and 2^24 Sweepers per start of the daemon.
const sweepTokens = uint64(1) << 40

// sweepHost is how a device sweeps the volumes its store's session table lists: one Sweeper per
// volume listed unswept, all punching through one client under the disk's SweeperSession at
// incarnation inc, and the volumes they swept, with the round each pass started in, for the
// node's heartbeat.
type sweepHost struct {
	cl     *chunkstore.Client
	inc    uint64
	base   core.RequestID
	vols   []volSweep
	tokens uint64
	out    chunkstore.ClientOutput
	swept  []meta.SweptVolume
	report []meta.SweptVolume
	// armed is set while the idle timer is set, and answered once the client answered a punch
	// since the sweepers last ran.
	armed, answered bool
}

// volSweep is the Sweeper of a listed volume, the tokens below its punches', and the round of the
// volume's sweeps it swept in, 0 until it did.
type volSweep struct {
	sw     *chunkstore.Sweeper
	pool   core.PoolID
	volume core.VolumeID
	tokens uint64
	round  uint64
}

// sweep runs a Sweeper for each volume the store's table lists unswept, while Store.Sweeps lets
// the disk pass over it; one whose last pass started in an older round than the table's starts
// over. Its client starts at the first punch, its incarnation the session version the store holds
// then, which a restart never lowers, so no primary fences a later start's punches.
func (d *Device) sweep(ctx *core.Context, out *DeviceOutput) {
	h := &d.sw
	h.answered = false
	if d.rep == nil {
		return
	}
	ds := d.st.Sessions().Deleting
	h.vols = slices.DeleteFunc(h.vols, func(v volSweep) bool {
		return !slices.ContainsFunc(ds, func(x chunkstore.DeletingVolume) bool { return x.Pool == v.pool && x.Volume == v.volume && !x.Swept })
	})
	listed, more := false, false
	for _, x := range ds {
		listed = listed || !x.Swept
		round, ok := d.st.Sweeps(x.Pool, x.Volume)
		if !ok {
			continue
		}
		i := slices.IndexFunc(h.vols, func(v volSweep) bool { return v.pool == x.Pool && v.volume == x.Volume })
		if i >= 0 && h.vols[i].sw.Round() != 0 && h.vols[i].sw.Round() != round {
			h.vols = slices.Delete(h.vols, i, i+1)
			i = -1
		}
		if i < 0 {
			h.tokens += sweepTokens
			h.vols = append(h.vols, volSweep{sw: chunkstore.NewSweeper(x.Pool, x.Volume, h.tokens), pool: x.Pool, volume: x.Volume, tokens: h.tokens})
			i = len(h.vols) - 1
		}
		if h.vols[i].round != 0 {
			continue
		}
		if h.cl == nil {
			d.sweepClient(ctx, out)
		}
		for range 2 {
			h.out.Reset()
			swept, err := h.vols[i].sw.Next(ctx, d.rep, h.cl, &h.out)
			d.sweepOut(ctx, out)
			if swept {
				h.vols[i].round = h.vols[i].sw.Round()
			}
			if err != nil || swept || h.vols[i].sw.More() {
				more = more || h.vols[i].sw.More()
				break
			}
		}
	}
	d.sweptReport(out)
	switch {
	case more:
		h.armed = true
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: SweepTimer + 1, At: ctx.Now})
	case listed && !h.armed:
		h.armed = true
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: SweepTimer + 1, At: ctx.Now + SweepIdle})
	}
	d.loopback(ctx, out)
}

// sweptReport outputs the volumes the device's sweepers swept when they changed.
func (d *Device) sweptReport(out *DeviceOutput) {
	h := &d.sw
	h.report = h.report[:0]
	for _, v := range h.vols {
		if v.round != 0 {
			h.report = append(h.report, meta.SweptVolume{Disk: d.rep.Disk(), Pool: v.pool, Volume: v.volume, Round: v.round})
		}
	}
	if !slices.Equal(h.report, h.swept) {
		h.swept = append(h.swept[:0], h.report...)
		out.Swept, out.Sweeps = append(out.Swept[:0], h.report...), true
	}
}

// sweepClient starts the device's sweeper client under the disk's SweeperSession, on request IDs
// apart from every purger client's.
func (d *Device) sweepClient(ctx *core.Context, out *DeviceOutput) {
	h, ph := &d.sw, &d.ph
	h.base = ph.ids
	ph.ids += purgeIDs
	h.inc = d.st.Sessions().Version
	h.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: chunkstore.SweeperSession(d.rep.Disk()), Incarnation: h.inc, IDBase: h.base, Timer: SweepTimer})
	for _, a := range ph.addrs {
		h.cl.SetAddr(a.Disk, a.At)
	}
	h.out.Reset()
	h.cl.SetTable(ctx, *d.rep.Table(), &h.out)
	d.sweepOut(ctx, out)
}

// sweepOut takes the sweeper client's output: each answer goes to the Sweeper whose tokens hold
// it, and its sends as a purger client's do.
func (d *Device) sweepOut(ctx *core.Context, out *DeviceOutput) {
	h := &d.sw
	h.answered = h.answered || len(h.out.Done) > 0
	for _, c := range h.out.Done {
		if i := slices.IndexFunc(h.vols, func(v volSweep) bool { return c.Token > v.tokens && c.Token <= v.tokens+sweepTokens }); i >= 0 {
			h.vols[i].sw.Answered()
		}
		freeBuf(ctx, c.Buf)
	}
	d.clientSends(&h.out, out)
}

// sweepEvent hands the sweeper client its resend timer or a lost connection, and runs the
// sweepers on their idle timer; it reports whether ev was only theirs.
func (d *Device) sweepEvent(ctx *core.Context, ev *core.Event, out *DeviceOutput) bool {
	h := &d.sw
	switch {
	case ev.Kind == core.EvTimer && ev.Timer == SweepTimer+1:
		h.armed = false
		d.sweep(ctx, out)
		return true
	case h.cl == nil || ev.Kind == core.EvTimer && ev.Timer != SweepTimer || ev.Kind != core.EvTimer && ev.Kind != core.EvPeerLost:
		return false
	}
	h.out.Reset()
	h.cl.OnEvent(ctx, ev, &h.out)
	d.sweepOut(ctx, out)
	d.loopback(ctx, out)
	return ev.Kind == core.EvTimer
}

// sweepAnswer hands the sweeper client an answer in its range of request IDs, and reports whether
// rp was one.
func (d *Device) sweepAnswer(ctx *core.Context, ev *core.Event, rp *chunkstore.Response, out *DeviceOutput) bool {
	h := &d.sw
	if h.cl == nil || rp.ID <= h.base || rp.ID > h.base+purgeIDs {
		return false
	}
	h.out.Reset()
	h.cl.OnEvent(ctx, ev, &h.out)
	d.sweepOut(ctx, out)
	return true
}
