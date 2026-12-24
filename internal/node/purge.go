package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// PurgeTimer is the resend timer of the purger client of the MetaStore replica a device hosts
// first, PurgeTimer+i that of the i-th.
const PurgeTimer core.TimerID = 0x70757267 << 32

// purgeIDs is the request IDs each purger client may take. Each new one starts past every earlier
// one's, so a late answer to a dropped client matches no request of a live one, and a later
// client of the same term numbers its punches above the dropped one's.
//
// ponytail: 2^40 punches per client and 2^23 clients per start of the daemon; a client could
// take a fresh range when it runs out.
const purgeIDs = core.RequestID(1) << 40

// purgeClient is the chunkstore.Client a purger term's punches go through: its replica's group
// and slot, the term, and the first request ID of its range, with its punches' waits.
type purgeClient struct {
	group, term uint64
	slot        int
	base        core.RequestID
	cl          *chunkstore.Client
	punchWaits
}

// purgeHost is how a device hosts its replicas' purgers: a client per purger term, the request IDs
// they took, the last chunk client the device made, the disks' loops and the device's own, the
// punches a purger asked for, a client's output, and the sends between a client and the device's own
// chunk replica, which never leave the loop.
type purgeHost struct {
	clients []purgeClient
	ids     core.RequestID
	last    *chunkstore.Client
	addrs   []meta.DiskAddr
	self    core.NodeID
	punches []meta.PurgePunch
	out     chunkstore.ClientOutput
	local   []core.Event
	// answered is set once a client answered a punch since the purgers last ran.
	answered bool
	plants   purgePlants
}

// purgePlants are bugs a test plants: keepClient keeps a term's client once its lease or term
// ended, so it resends; droppedOK answers a dropped punch OK; sameIDs starts every client at the
// same request IDs; keepLeft goes on sending a punch the purger left (neg-skip-old-lands), waitsAlways
// leaves none (neg-skip-none), samePatience waits no longer for a slow placement group on a later
// try (neg-skip-impatient), and keepPatience goes on waiting as long for one that answers at once again.
type purgePlants struct {
	keepClient, droppedOK, sameIDs, keepLeft, waitsAlways, samePatience, keepPatience bool
}

// purge runs the purger of each replica the device hosts, once its chunk replica holds a
// placement table, and sends the punches each asks for through its term's client.
func (d *Device) purge(ctx *core.Context, out *DeviceOutput) {
	d.ph.answered = false
	d.dropPurgers(ctx)
	if d.rep == nil || d.rep.Table().Epoch == 0 {
		return
	}
	ph := &d.ph
	for i, a := range d.metas {
		if d.closed(i) || d.running(i) == nil {
			continue
		}
		for j := range ph.clients {
			if ph.clients[j].slot == i {
				d.leaveLate(ctx, &ph.clients[j], out)
			}
		}
		for range purgeTurns {
			out.Actions, ph.punches = d.sv.PurgeRound(ctx, a, out.Actions, ph.punches[:0])
			left := false
			for _, p := range ph.punches {
				pc := d.purgeClient(ctx, i, &p)
				pg, serves := d.rep.Table().PGOf(p.Pool, chunkOf(&p))
				if !ph.plants.waitsAlways && (!serves || pc.isSilent(pg) || left && p.Again) {
					d.sv.PunchLeft(p.Token, meta.LeftSilent)
					left = true
					continue
				}
				ph.out.Reset()
				f := chunkstore.File{Pool: p.Pool, Volume: core.VolumeID(p.Volume), Inode: core.InodeID(p.Inode)}
				pc.cl.SetFloor(p.Floor)
				if pc.cl.Punch(ctx, p.Token, f, uint64(p.Index)*core.ChunkSize+uint64(p.Off), core.ChunkSize-uint64(p.Off), &ph.out) != nil {
					d.sv.Punched(p.Token, false)
				} else {
					pc.sent = append(pc.sent, sentPunch{token: p.Token, pg: pg, file: f, index: p.Index, at: ctx.Now})
				}
				d.purgeOut(ctx, pc, out)
			}
			if !left {
				break
			}
		}
	}
	d.loopback(ctx, out)
}

// leaveLate has the purger of pc leave the entries whose punch is not answered in time, and try them again
// once a placement group that was silent answers.
func (d *Device) leaveLate(ctx *core.Context, pc *purgeClient, out *DeviceOutput) {
	ph := &d.ph
	ph.out.Reset()
	again := pc.punchWaits.leaveLate(ctx, ctx.Now, pc.cl, &ph.plants, &ph.out, func(p *sentPunch) { d.sv.PunchLeft(p.token, meta.LeftSilent) })
	d.purgeOut(ctx, pc, out)
	if again {
		d.sv.PurgeAgain(pc.group)
	}
}

// newClient makes a chunk client that reaches the disks known and keeps what the last one knew of the pools.
func (ph *purgeHost) newClient(cfg chunkstore.ClientConfig) *chunkstore.Client {
	cl := chunkstore.NewClient(cfg)
	if ph.last != nil {
		cl.InheritMade(ph.last)
	}
	ph.last = cl
	for _, a := range ph.addrs {
		cl.SetAddr(a.Disk, a.At)
	}
	return cl
}

// purgeClient is the client of p's term on the replica in slot, made if there is none.
func (d *Device) purgeClient(ctx *core.Context, slot int, p *meta.PurgePunch) *purgeClient {
	ph := &d.ph
	group := p.Session &^ chunkstore.PurgerSession(0)
	if i := slices.IndexFunc(ph.clients, func(c purgeClient) bool { return c.group == group && c.term == p.Incarnation }); i >= 0 {
		return &ph.clients[i]
	}
	pc := purgeClient{group: group, term: p.Incarnation, slot: slot, base: ph.ids}
	if !ph.plants.sameIDs {
		ph.ids += purgeIDs
	}
	pc.cl = ph.newClient(chunkstore.ClientConfig{Session: p.Session, Incarnation: p.Incarnation, IDBase: pc.base, Timer: PurgeTimer + core.TimerID(slot), Unfound: !ph.plants.waitsAlways})
	ph.out.Reset()
	pc.cl.SetTable(ctx, *d.rep.Table(), &ph.out)
	ph.clients = append(ph.clients, pc)
	return &ph.clients[len(ph.clients)-1]
}

// leases reports whether pc's replica still leads in pc's term under its lease, so pc may send.
func (d *Device) leases(ctx *core.Context, pc *purgeClient) bool {
	a := d.Meta(pc.group)
	if a == nil || a.Err() != nil || d.closed(pc.slot) || d.running(pc.slot) == nil || d.metas[pc.slot] != a {
		return false
	}
	r := a.Shard().Raft()
	return r.Leader() == a.ReplicaID() && r.Term() == pc.term && r.LeaseRead(ctx)
}

// dropPurgers drops each client whose replica no longer leads its term under its lease, before
// any call that could have it send, and answers each punch it held failed: nothing sends a
// dropped term's punches again, to their primary or a new one.
func (d *Device) dropPurgers(ctx *core.Context) {
	ph := &d.ph
	for i := 0; i < len(ph.clients); {
		pc := &ph.clients[i]
		if ph.plants.keepClient || d.leases(ctx, pc) {
			i++
			continue
		}
		ph.out.Reset()
		pc.cl.Abandon(ctx, &ph.out)
		for _, c := range ph.out.Done {
			d.sv.Punched(c.Token, ph.plants.droppedOK)
		}
		ph.out.Reset()
		ph.clients = slices.Delete(ph.clients, i, i+1)
	}
}

// purgeOut takes the output of purger client pc: its answers go to the purger, its sends out.
func (d *Device) purgeOut(ctx *core.Context, pc *purgeClient, out *DeviceOutput) {
	ph := &d.ph
	ph.answered = ph.answered || len(ph.out.Done) > 0
	for _, c := range ph.out.Done {
		freeBuf(ctx, c.Buf)
		if c.Token&meta.ServerToken == 0 {
			pc.probed(c.Token)
			continue
		}
		pc.done(ctx.Now, c.Token, &ph.plants)
		switch {
		case c.Status == chunkstore.StatusOK || ph.plants.waitsAlways:
			d.sv.Punched(c.Token, c.Status == chunkstore.StatusOK)
		case c.Status == chunkstore.StatusUnfound:
			d.sv.PunchLeft(c.Token, meta.LeftUnfound)
		default:
			d.sv.PunchLeft(c.Token, meta.LeftRefused)
		}
	}
	d.clientSends(&ph.out, out)
}

// clientSends takes a purger or sweeper client's sends: one to the device's own loop, whose chunk
// replica may be the primary, waits for loopback; any other goes out Established but a hello, so
// a connect that completes after the lease ended writes no punch. A client that waits for a newer
// table has the node fetch it.
func (d *Device) clientSends(co *chunkstore.ClientOutput, out *DeviceOutput) {
	ph := &d.ph
	for _, a := range co.Actions {
		if a.Kind == core.ActNetSend && a.Peer == ph.self {
			ph.local = append(ph.local, core.Event{Kind: core.EvNetRecv, Peer: ph.self, Msg: a.Msg})
			continue
		}
		if k, err := chunkstore.Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && (err != nil || k != chunkstore.KindHello) {
			a.Established = true
		}
		out.Actions = append(out.Actions, a)
	}
	if co.Fetch > d.rep.Table().Epoch {
		out.Fetch = true
	}
	co.Reset()
}

// loopback delivers the sends between the purger clients and the device's own chunk replica, an
// answer to the client its request ID names and anything else to the replica, until none is left.
func (d *Device) loopback(ctx *core.Context, out *DeviceOutput) {
	ph := &d.ph
	for len(ph.local) > 0 {
		ev := ph.local[0]
		ph.local = slices.Delete(ph.local, 0, 1)
		if d.purgeAnswer(ctx, &ev, out) {
			continue
		}
		if d.rep == nil {
			free(ctx, &ev.Msg)
			continue
		}
		d.rep.OnEvent(ctx, &ev, &d.rout)
		d.take(ctx, out)
	}
}

// purgeAnswer hands a chunk store's answer to the purger client whose range holds its request
// ID, if that client may still send, and reports whether ev was one; an answer to a dropped
// client is freed.
func (d *Device) purgeAnswer(ctx *core.Context, ev *core.Event, out *DeviceOutput) bool {
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	var rp chunkstore.Response
	if k, err := chunkstore.Peek(frame); err != nil || k != chunkstore.KindReply && !chunkstore.ClientRead(frame) || chunkstore.DecodeResponse(frame, data, &rp) != nil {
		return false
	}
	if d.sweepAnswer(ctx, ev, &rp, out) {
		return true
	}
	d.dropPurgers(ctx)
	ph := &d.ph
	id := chunkstore.PlainID(rp.ID)
	i := slices.IndexFunc(ph.clients, func(c purgeClient) bool { return id > c.base && id <= c.base+purgeIDs })
	if i < 0 {
		free(ctx, &ev.Msg)
		return true
	}
	ph.out.Reset()
	ph.clients[i].cl.OnEvent(ctx, ev, &ph.out)
	d.purgeOut(ctx, &ph.clients[i], out)
	return true
}

// purgeEvent hands a purger client its resend timer, and every client a lost connection, once
// the clients whose lease ended are dropped; it reports whether ev was only theirs.
func (d *Device) purgeEvent(ctx *core.Context, ev *core.Event, out *DeviceOutput) bool {
	timer := ev.Kind == core.EvTimer && ev.Timer >= PurgeTimer && ev.Timer-PurgeTimer < core.TimerID(len(d.metas))
	if !timer && ev.Kind != core.EvPeerLost {
		return false
	}
	d.dropPurgers(ctx)
	ph := &d.ph
	for i := range ph.clients {
		if pc := &ph.clients[i]; !timer || ev.Timer == PurgeTimer+core.TimerID(pc.slot) {
			ph.out.Reset()
			pc.cl.OnEvent(ctx, ev, &ph.out)
			d.purgeOut(ctx, pc, out)
		}
	}
	return timer
}

// purgeTable hands each purger client and the sweeper client the chunk replica's newer table.
func (d *Device) purgeTable(ctx *core.Context, out *DeviceOutput) {
	d.dropPurgers(ctx)
	ph := &d.ph
	for i := range ph.clients {
		ph.out.Reset()
		ph.clients[i].cl.SetTable(ctx, *d.rep.Table(), &ph.out)
		d.purgeOut(ctx, &ph.clients[i], out)
		ph.clients[i].newTable(ctx.Now)
	}
	for _, a := range d.metas {
		if a != nil {
			d.sv.PurgeAgain(a.Group())
		}
	}
	if h := &d.sw; h.cl != nil {
		h.out.Reset()
		h.cl.SetTable(ctx, *d.rep.Table(), &h.out)
		d.sweepOut(ctx, out)
		h.newTable(ctx.Now)
		h.again()
	}
}

// purgeAddrs keeps the disks' loops for the purger and sweeper clients, and the device's own.
func (d *Device) purgeAddrs(ds []meta.DiskAddr) {
	ph := &d.ph
	ph.addrs = append(ph.addrs[:0], ds...)
	for _, a := range ds {
		if a.Log == d.log {
			ph.self = a.At
		}
		for i := range ph.clients {
			ph.clients[i].cl.SetAddr(a.Disk, a.At)
		}
		if d.sw.cl != nil {
			d.sw.cl.SetAddr(a.Disk, a.At)
		}
	}
}

func freeBuf(ctx *core.Context, b core.IOBuf) {
	if b != core.NoBuf {
		ctx.Pool.Free(b)
	}
}
