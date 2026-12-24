package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// SweepTimer is the resend timer of a device's sweeper client, and SweepTimer+1 the timer that
// calls its sweepers again: at once while a pass has more of the index to read, else every
// SweepIdle while the table lists a volume unswept.
const SweepTimer core.TimerID = 0x73776570 << 32

// SweepIdle is how long a device's sweepers wait before they are called again with no answer.
const SweepIdle = core.Tick(50_000)

// sweepTokens is the tokens each Sweeper of a device takes, each new one's above every earlier
// one's, so an answer to a dropped one's punch matches no live one. All have meta.ServerToken set,
// which a probe's (probeToken) lacks.
//
// ponytail: 2^40 punches per Sweeper and 2^23 Sweepers per start of the daemon.
const sweepTokens = uint64(1) << 40

// sweepHost is how a device sweeps the volumes its store's session table lists: one Sweeper per
// volume listed unswept, all punching through one client under the disk's SweeperSession at
// incarnation inc, and the volumes they swept, with the round each pass started in, for the
// node's heartbeat. rep is the replica whose table says which placement groups take punches, and always
// that a test has every punch sent and waited for.
type sweepHost struct {
	cl *chunkstore.Client
	punchWaits
	contact
	rep    *chunkstore.Replica
	always bool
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

// contact is when the control plane last answered the node's reports and when before that, 0 for before a gap.
type contact struct{ last, prev core.Tick }

// contactGap is how long after an answer a node may still be in touch with the control plane.
const contactGap = 3 * Interval

// heard takes an answer read at now. One close behind the last counts for nothing, as both may have waited for the node.
func (c *contact) heard(now core.Tick) {
	if now-c.last < Interval/2 {
		return
	}
	if c.prev = c.last; now-c.last > contactGap {
		c.prev = 0
	}
	c.last = now
}

// settled is the time before which a punch may be given up. A metadata restore can bring a volume back while a node
// stands still or is cut off, which then has as many punches out as it had, not more, until it hears that the volume
// is listed no more. An answer comes after any newer session table, and may itself be one from before the node
// stood still, so two must have come since the punch.
func (c *contact) settled(now core.Tick) core.Tick {
	if now-c.last > contactGap {
		return 0
	}
	return c.prev
}

// volSweep is the Sweeper of a listed volume, the tokens below its punches', the round of the
// volume's sweeps it swept in, 0 until it did, and the chunk it could not free for the longest.
type volSweep struct {
	sw     *chunkstore.Sweeper
	pool   core.PoolID
	volume core.VolumeID
	tokens uint64
	round  uint64
	left   leftChunk
}

// leftChunk is a chunk a sweep left and why, since when, 0 for none, and the last pass that left it.
type leftChunk struct {
	id    core.ChunkID
	why   meta.LeftWhy
	since core.Tick
	pass  uint64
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
	if h.rep, h.always = d.rep, d.ph.plants.waitsAlways; h.cl != nil {
		h.out.Reset()
		again := h.leaveLate(ctx, h.settled(ctx.Now), h.cl, &d.ph.plants, &h.out, func(p *sentPunch) { h.leave(ctx.Now, p.token, p.chunk(), meta.LeftSilent) })
		d.sweepOut(ctx, out)
		if again {
			h.again()
		}
	}
	listed, more := false, false
	for _, x := range ds {
		listed = listed || !x.Swept
		round, ok := d.st.Sweeps(x.Pool, x.Volume)
		if !ok {
			continue
		}
		var left leftChunk
		i := slices.IndexFunc(h.vols, func(v volSweep) bool { return v.pool == x.Pool && v.volume == x.Volume })
		if i >= 0 && h.vols[i].sw.Round() != 0 && h.vols[i].sw.Round() != round {
			left = h.vols[i].left
			left.pass = 0
			h.vols = slices.Delete(h.vols, i, i+1)
			i = -1
		}
		if i < 0 {
			h.tokens += sweepTokens
			h.vols = append(h.vols, volSweep{sw: chunkstore.NewSweeper(x.Pool, x.Volume, meta.ServerToken|h.tokens), pool: x.Pool, volume: x.Volume, tokens: meta.ServerToken | h.tokens, left: left})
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
			swept, err := h.vols[i].sw.Next(ctx, d.rep, h, &h.out)
			d.sweepOut(ctx, out)
			if swept {
				h.vols[i].round = h.vols[i].sw.Round()
			}
			if v := &h.vols[i]; swept || v.sw.Passes() > v.left.pass+1 {
				v.left = leftChunk{}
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
	case (listed || len(h.sent) > 0) && !h.armed:
		h.armed = true
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: SweepTimer + 1, At: ctx.Now + SweepIdle})
	}
	d.loopback(ctx, out)
}

// Punch has the client send a Sweeper's punch, or leaves it when its placement group takes none.
func (h *sweepHost) Punch(ctx *core.Context, token uint64, f chunkstore.File, off, n uint64, out *chunkstore.ClientOutput) error {
	p := sentPunch{token: token, file: f, index: uint32(off / core.ChunkSize), at: ctx.Now}
	pg, serves := h.rep.Table().PGOf(f.Pool, p.chunk())
	if p.pg = pg; !h.always && (!serves || h.isSilent(pg)) {
		h.note(ctx.Now, token, p.chunk(), meta.LeftSilent)
		return chunkstore.ErrPunchLeft
	}
	if err := h.cl.Punch(ctx, token, f, off, n, out); err != nil {
		return err
	}
	h.sent = append(h.sent, p)
	return nil
}

// volOf is the listed volume whose Sweeper sent the punch of token, nil for a dropped one's.
func (h *sweepHost) volOf(token uint64) *volSweep {
	i := slices.IndexFunc(h.vols, func(v volSweep) bool { return token > v.tokens && token <= v.tokens+sweepTokens })
	if i < 0 {
		return nil
	}
	return &h.vols[i]
}

// leave has the Sweeper of the punch of token, which was sent, leave chunk c for a later pass.
func (h *sweepHost) leave(now core.Tick, token uint64, c core.ChunkID, why meta.LeftWhy) {
	if v := h.volOf(token); v != nil {
		v.sw.Left()
		h.note(now, token, c, why)
	}
}

// note keeps c as the chunk its volume's sweep waits for unless it waits for another since before.
func (h *sweepHost) note(now core.Tick, token uint64, c core.ChunkID, why meta.LeftWhy) {
	v := h.volOf(token)
	if v == nil || v.left.since != 0 && v.left.id != c {
		return
	}
	if v.left.since == 0 {
		v.left.since = max(now, 1)
	}
	v.left.id, v.left.why, v.left.pass = c, why, v.sw.Passes()
}

// sweepLeft is the chunk of a deleted volume the device's sweeps could not free for the longest, nil for none.
func (d *Device) sweepLeft(now core.Tick) *ops.SweepLeft {
	var v *volSweep
	for i := range d.sw.vols {
		if x := &d.sw.vols[i]; x.left.since != 0 && (v == nil || x.left.since < v.left.since) {
			v = x
		}
	}
	if v == nil {
		return nil
	}
	c := v.left.id
	l := &ops.SweepLeft{Volume: uint32(c.Volume), Inode: uint64(c.Inode), Chunk: c.Index, ForUs: now - min(v.left.since, now),
		Unfound: v.left.why == meta.LeftUnfound, Refused: v.left.why == meta.LeftRefused, Chunks: uint32(v.sw.Waiting())}
	if n := d.pgs(v.pool); n > 0 {
		l.PG = &ops.PGName{Pool: uint32(v.pool), PG: core.PGIndexOf(c.Hash(), n)}
	}
	return l
}

// again has every Sweeper start its next pass without a rest.
func (h *sweepHost) again() {
	for i := range h.vols {
		h.vols[i].sw.Again()
	}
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
	h.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: chunkstore.SweeperSession(d.rep.Disk()), Incarnation: h.inc, IDBase: h.base, Timer: SweepTimer, Unfound: !h.always})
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
		freeBuf(ctx, c.Buf)
		if c.Token&meta.ServerToken == 0 {
			h.probed(c.Token)
			continue
		}
		p, _ := h.done(ctx.Now, c.Token, &d.ph.plants)
		switch v := h.volOf(c.Token); {
		case v == nil:
		case c.Status == chunkstore.StatusUnfound:
			h.leave(ctx.Now, c.Token, p.chunk(), meta.LeftUnfound)
		case c.Status == chunkstore.StatusNoSpace:
			h.leave(ctx.Now, c.Token, p.chunk(), meta.LeftRefused)
		default:
			if v.sw.Answered(); v.left.id == p.chunk() {
				v.left = leftChunk{}
			}
		}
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
	h, id := &d.sw, chunkstore.PlainID(rp.ID)
	if h.cl == nil || id <= h.base || id > h.base+purgeIDs {
		return false
	}
	h.out.Reset()
	h.cl.OnEvent(ctx, ev, &h.out)
	d.sweepOut(ctx, out)
	return true
}
