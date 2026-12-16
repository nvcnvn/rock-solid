package fsclient

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// daemon is one start of daemon k, on node clientAt[k]: the Mount serving the sim.Mount, whose
// processes start once setup's requests, sent through the same Mount after the Txn that creates
// the root, have unlinked and created the files again.
type daemon struct {
	r      *fsRun
	n      *sim.Node
	k      int
	loop   core.NodeID
	g      *Mount
	out    MountOutput
	mount  *sim.Mount
	frames [][]byte
	ready  bool
	procs  []*runProc
	// steps are setup's requests in order, step the next to send, and advance set once its last
	// reply is in.
	steps   []fuseproto.Request
	step    int
	advance bool
	// waiting is set while setup's last request sent has no reply, parked while a churn's create
	// waits for the next churn, and churnAt is when daemon 0 next unlinks a file while its processes
	// run.
	waiting, parked bool
	churnAt         core.Tick
	// dirAt is when the daemon next makes or moves a directory, in a run with dirs.
	dirAt core.Tick
	frame []byte
	// rc sends the root's Txn under rootTok, from a client of its own on the same loop.
	rc      *meta.Client
	rout    meta.RouterOutput
	root    meta.FS
	rootTok uint64
	ans     meta.ReadAnswer
	txn     meta.Txn
	upd     chunkstore.Update
	rp      chunkstore.Response
	held    []heldSend
	// askedAt is when a new owner last asked the daemon to re-register.
	askedAt core.Tick
	// armed is set while readTimer is set, for armedAt.
	armed   bool
	armedAt core.Tick
	ctx     *core.Context
	acts    []core.Action
	// up has bit i set while the mount was handed replica i's disk, -1 before its first membership,
	// and readyDown once the mount was ready while up lacked one.
	up        int
	readyDown bool
	// crashAt is when the daemon crashes next and fenceAt when its session is fenced. session is
	// the node's, takeAt when the daemon takes one the devices have first, 0 if none waits, or
	// earlier, while an open's registration is in flight, if takeOnOpen; ownersFirst whether the
	// replicas hold the table that fences the old session before then, so an owner may refuse it
	// first; and refusedIDs the IDs of the writes the devices refused the old session's client since.
	crashAt, fenceAt, takeAt core.Tick
	takeOnOpen, ownersFirst  bool
	// fenceLapse is set when the lapse run fences the daemon once its lease has run out in the
	// lapse it is in, and lapseFenced from that fence until the daemon takes a new session, which
	// it does when it would renew, as a node's renewal learns of its fence.
	fenceLapse, lapseFenced bool
	session                 uint64
	refusedIDs              map[core.RequestID]bool
	// live is the session it took, live in the session table until its fence, 0 from then until it
	// takes the next.
	live uint64
	// h holds its session lease and asks numbers its renewals. leaseEnd is when the lease ends,
	// as CLOCK_BOOTTIME read at its last pass, 0 once it ran out, withheld from
	// when it tells the mount its lease has run out, before it has, until the next renewal, leaseOut
	// when leaseEnd comes on its clocks as they ran at its last pass, cutUntil until when it cannot
	// renew, and maxWrite the highest chunk write ID it sent.
	h                                      *lease.Holder
	asks                                   uint64
	leaseEnd, withheld, leaseOut, cutUntil core.Tick
	maxWrite                               core.RequestID
	// stopFor is how long the lapse run stops its node, as stop, breaking its connections if
	// stopLost, once a request the kernel queued waits unread, so a resume's dry read finds it.
	stopFor  core.Tick
	stop     clock.Stop
	stopLost bool
	// renewing is set from a resume until its leaseTimer, whose pass renews the lease, as a node's
	// renewal is answered in a pass of its own, after which the mount takes the lease.
	renewing bool
	// resumed is set by a resume until its pass ends, when the run checks the kernel's trust.
	resumed bool
	// inc is the incarnation of its live session, 0 for a session's first, and the rest is its
	// adoption's (adoptRun).
	inc uint64
	adoptState
}

// answered reports a Read answer d holds from node id to an open's registration.
func (d *daemon) answered(id uint32) bool {
	return slices.ContainsFunc(d.held, func(h heldSend) bool {
		_, _, tok, _ := meta.Peek(&h.ev.Msg)
		s, ok := d.g.reads[tok]
		return h.recv && h.ev.Peer.Node == id && ok && s.rd.Reg == meta.RegOpen
	})
}

// holds reports a process of d's holding a file, or an open of d's mount in flight.
func (d *daemon) holds() bool {
	return d.ready && (d.registering() || slices.ContainsFunc(d.procs, func(pr *runProc) bool { return pr.open && pr.ino != 0 }))
}

// registering reports an OPEN of d's mount whose registration is in flight.
func (d *daemon) registering() bool {
	return d.g.m != nil && slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.req.Opcode == fuseproto.OpOpen && o.step == 1 })
}

// heldSend is a Read's send, or with recv a Read's answer, that the daemon holds until at.
type heldSend struct {
	a    core.Action
	ev   core.Event
	recv bool
	at   core.Tick
	// again marks a copy of an owner's ask taken again, outside its connection's order.
	again bool
}

// setupUnique is where setup's request uniques start, above any the kernel takes.
const setupUnique = 1 << 40

// member hands the mount the membership with the disk of each replica whose node is up, as a
// control plane's answer leaves out a node down past node_down_after, and the whole membership
// once each is up again; up records whose disks it handed.
func (d *daemon) member() {
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := make([]meta.DiskAddr, 0, 6)
	up := 0
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: uint32(i) + 1, At: devAt(i)})
		if d.r.s.Node(uint32(i)).Up() {
			up |= 1 << i
			disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
		}
	}
	if d.up >= 0 && up != 7 {
		return
	}
	d.up = up
	d.g.SetMembership(d.ctx, []meta.Group{{ID: 1}, plan}, disks, &d.out)
}

// metaDisk is the disk of replica i's node, which the shard map names its voter by.
func metaDisk(i int) uint32 { return uint32(11 + i) }

func (r *fsRun) bootDaemon(n *sim.Node, k int) {
	old := r.adopt.kept[k]
	r.adopt.kept[k], r.adopt.unclaimed[k] = nil, nil
	r.incs++
	if old == nil || old.live != old.stSession {
		r.session++
		r.next = r.session + 1
	}
	r.version++
	d := &daemon{r: r, n: n, k: k, g: NewMount(Config{Volume: vol, Pool: r.pool(), Size: r.volSize, Mount: 1, SlotLimit: 1 << 20}, 2*r.incs),
		session: r.session, live: r.session, up: -1, refusedIDs: map[core.RequestID]bool{}}
	if r.writeBack {
		d.g.SetGrants(granted(1, meta.WritebackBuffer), 8<<20)
	}
	d.crashAt = r.s.Time() + core.Tick(r.rng.Below(uint64(faultGap)))
	d.fenceAt = r.s.Time() + core.Tick(r.rng.Below(uint64(fenceGap)))
	d.churnAt = r.s.Time() + core.Tick(r.rng.Below(uint64(churnGap)))
	router, err := meta.NewRouter(&meta.ShardMap{Groups: []meta.Group{{ID: 1}, {ID: runGroup, Start: []byte{meta.SpaceCtl + 1}, Voters: []meta.Replica{{ID: 1, Node: 0}, {ID: 2, Node: 1}, {ID: 3, Node: 2}}}}}, routerTimer)
	if err != nil {
		r.t.Fatal(err)
	}
	d.rc = meta.NewClient(router, 2*r.incs+1)
	for i := range 3 {
		d.rc.SetLoop(uint32(i), runGroup, 1)
	}
	// The kernel counts its timeouts in jiffies, which follow CLOCK_MONOTONIC.
	d.mount = r.kernel.Mount(func() core.Tick { return n.Clock().Read(r.s.Time()).Mono }, r.hist)
	if r.adversary != nil {
		d.mount.Adversary(r.adversary.Fork())
	}
	if old != nil {
		r.adopted(d, old)
	}
	if r.mix != nil && r.ds[k] != nil {
		r.mix.forget(r.ds[k])
	}
	r.ds[k] = d
	for i := range r.files {
		if f := &r.files[i]; k == 0 && (f.ino == 0 || old == nil && r.rng.Chance(1, 2)) {
			if f.ino != 0 {
				d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(f.name)})
			}
			d.steps = append(d.steps, createStep(f.name))
		}
	}
	d.loop = n.Start(sim.MachineFunc(d.onEvent), nil)
	n.AddActor(d.loop, d)
	for _, pr := range d.procs {
		n.AddActor(d.loop, pr)
	}
	for range 4 - len(d.procs) {
		r.clients++
		r.nodeOf = append(r.nodeOf, k)
		pr := &runProc{d: d, p: d.mount.Process(r.clients - 1), client: r.clients - 1}
		d.procs = append(d.procs, pr)
		n.AddActor(d.loop, pr)
	}
	n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			if old != nil {
				r.resume(d, old)
			}
			d.h = lease.NewHolder(daemonLease)
			d.renewLease()
			d.leaseOut, _ = d.n.Clock().When(r.s.Time(), d.leaseEnd)
			if old != nil {
				d.dry()
			}
			d.g.SetSession(d.ctx, d.session, d.left(), &d.out)
			d.g.m.plant, d.g.plant = r.plant, r.plant
			// lastingMissing goes on the second mount only, whose opens' ENOENT the run may excuse.
			d.g.plant.lastingMissing = r.plant.lastingMissing && k == 1
			d.member()
			tbl := runTable()
			d.g.SetTable(d.ctx, &tbl, nil, &d.out)
			d.root.Volume = vol
			if err := d.root.Root(&rootAttr); err != nil {
				panic(err)
			}
			rec, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
			if err != nil {
				panic(err)
			}
			d.root.Txn.Ops = append(d.root.Txn.Ops, meta.Put(rec, meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: r.volSize})))
			d.sendRoot()
		})
	})
}

// pass runs f as one pass of the daemon's loop, with the pool the mount allocates from, flushes
// what the mount emitted and returns the actions it took.
func (d *daemon) pass(ctx *core.Context, acts []core.Action, f func()) []core.Action {
	c := *ctx
	c.Pool = runPool{BufPool: ctx.Pool, d: d}
	d.ctx, d.acts = &c, acts
	before := len(acts)
	d.out.Reset()
	f()
	if d.up >= 0 && d.up != 7 {
		if !d.readyDown && d.g.Ready() {
			d.readyDown = true
			d.r.readyDown++
		}
		d.member()
	}
	d.flush()
	if d.resumed {
		d.resumed = false
		for _, ino := range d.g.m.held {
			if d.mount.Trusts(ino) && d.r.trustErr == nil {
				d.r.trustErr = d.r.inodeErrorf(ino, "daemon %d's kernel trusts inode %#x's attributes after a resume", d.k, ino)
			}
		}
	}
	if d.g.Fenced() != 0 && d.takeAt != 0 {
		now := d.r.s.Time()
		d.takeAt = now
		d.r.ownerFences++
		d.r.faultAt[d.k] = append(d.r.faultAt[d.k], now)
		d.r.tape.Record(0, 0, d.k, "daemon %d's mount is fenced by a file's owner", d.k)
	}
	for d.advance {
		d.advance = false
		d.out.Reset()
		d.next()
		d.flush()
	}
	// A flush the pool refused goes again at the mount's next SetSession, which a node's session
	// and heartbeat timers bring within an Interval; this loop renews only at its passes, so an
	// idle one wakes for its next renewal, unless a cut or resume already armed leaseTimer.
	if len(d.g.refused) > 0 && !d.renewing && d.r.s.Time() >= d.cutUntil {
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: max(d.h.Next(leaseGrantor, lease.Now(d.ctx)), d.ctx.Now+1)})
	}
	if d.cutDone {
		return d.acts[:before]
	}
	for fr, ok := d.mount.Read(); ok; fr, ok = d.mount.Read() {
		d.frames = append(d.frames, fr)
	}
	return d.acts
}

// flush hands each opener the credentials of a process that holds only its request's, writes the
// mount's state and replies and makes its actions; in the adoption run, a crash cutting it writes
// only some of them (cutFlush).
func (d *daemon) flush() {
	if d.r.adopting {
		d.cutFlush()
	} else {
		d.g.Flush(d.ctx, &d.out, func(uint32) *Creds { return &Creds{} }, func() {}, d.reply)
	}
	for i := range d.out.Actions {
		d.act(&d.out.Actions[i])
	}
}

// act makes action a, holding a Read's send for up to readLatency, and notes the inodes a Txn
// creates and the chunks a write goes to.
func (d *daemon) act(a *core.Action) {
	if a.Kind == core.ActNetSend {
		switch _, kind, _, ok := meta.Peek(&a.Msg); {
		case ok && kind == meta.KindRead && a.Msg.Buf == core.NoBuf:
			d.hold(heldSend{a: *a, at: d.ctx.Now + core.Tick(d.r.rng.Below(uint64(readLatency)))})
			return
		case ok && kind == meta.KindTxn:
			d.created(&a.Msg)
			d.lapseAtRaise()
			d.crashAtCommit()
		case !ok && a.Peer.Node >= devAt(0).Node && a.Peer.Node < firstClient:
			d.wrote(&a.Msg)
		}
	}
	d.acts = append(d.acts, *a)
}

// lapseAtRaise has the lapse run's daemon, one time in two that it sends a WRITE's raise of
// alloc_end, cut off from renewing past its lease's end and, from the next pass, tell the mount no
// lease is left, so the WRITE's chunk write is held. The lease itself runs on to runLease less
// lease_drift past its last ask: the mount gave the kernel timeouts that reach that far, and a
// fence waits for it.
func (d *daemon) lapseAtRaise() {
	r, now := d.r, d.r.s.Time()
	if !r.lapsing || now >= rebootsEnd || now < d.cutUntil || d.leaseEnd == 0 || d.ctx.Now >= d.leaseEnd ||
		!slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.req.Opcode == fuseproto.OpWrite && o.step == writeRaise }) || !r.rng.Chance(1, 2) {
		return
	}
	d.cutUntil, d.withheld = now+runLease+1+core.Tick(r.rng.Below(uint64(maxCut-runLease))), d.ctx.Now+1
	d.fenceLapse = r.rng.Chance(1, 2)
}

// crashAtCommit has the adoption run's daemon, one time in eight that it sends a Txn while a
// FLUSH's or FSYNC's commit is in flight, crash within 3 ms, so the commit may land with its reply cut and the kernel
// resend the request to the successor, whose commit replays the first send's result.
func (d *daemon) crashAtCommit() {
	r := d.r
	if !r.adopting || !slices.ContainsFunc(d.g.m.ops, func(o *op) bool {
		return (o.req.Opcode == fuseproto.OpFlush || o.req.Opcode == fuseproto.OpFsync) && o.step == 3
	}) || !r.rng.Chance(1, 8) {
		return
	}
	d.crashAt = min(d.crashAt, r.s.Time()+core.Tick(r.rng.Below(3000)))
}

// crashAtTake has the adoption run's daemon, one time in two that it takes a new session while a
// RELEASE waits on its deregistration, crash within 3 ms, so its successor resumes the new
// session with that RELEASE in hand.
func (d *daemon) crashAtTake() {
	r := d.r
	if !r.adopting || !slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.req.Opcode == fuseproto.OpRelease && o.step == 1 }) || !r.rng.Chance(1, 2) {
		return
	}
	d.crashAt = min(d.crashAt, r.s.Time()+core.Tick(r.rng.Below(3000)))
}

// created checks that no inode a Txn creates was created by a request of another replay key.
func (d *daemon) created(msg *core.Msg) {
	r := d.r
	if err := meta.DecodeTxn(d.ctx.Pool, msg, &d.txn); err != nil {
		panic(err)
	}
	if d.txn.Replay == nil {
		return
	}
	for _, op := range d.txn.Ops {
		var k meta.Key
		if op.Kind != meta.OpPut || meta.DecodeKey(op.Key, &k) != nil || k.Tag != meta.InodeEntry {
			continue
		}
		ino, _, err := meta.DecodeEntry(op.Value)
		if !slices.ContainsFunc(d.txn.Ops, func(o meta.Op) bool {
			var a meta.Key
			return o.Kind == meta.OpPut && meta.DecodeKey(o.Key, &a) == nil && a.Tag == meta.InodeAttr && a.Inode == ino
		}) {
			// A rename puts an entry of an inode it does not create.
			continue
		}
		if prev, ok := r.creates[ino]; err == nil && ok && prev != string(d.txn.Replay) && r.idErr == nil {
			r.idErr = r.inodeErrorf(ino, "inode %#x created by request %#x and by %#x", ino, prev, d.txn.Replay)
		}
		r.creates[ino] = string(d.txn.Replay)
	}
}

// wrote notes the chunk a write goes to and, half the time for a file's first, one time in 32
// for another and, in the adoption run, one in four inside the file's committed size, so its
// successor adopts an overwrite, crashes the daemon within 3 ms; one time in 16 it fences its session within 1 ms,
// while the write is in flight.
func (d *daemon) wrote(msg *core.Msg) {
	r := d.r
	frame, data := chunkstore.Frame(d.ctx.Pool, msg)
	if kind, err := chunkstore.Peek(frame); err != nil || kind != chunkstore.KindWrite {
		return
	}
	if err := chunkstore.DecodeUpdate(frame, data, &d.upd); err != nil {
		panic(err)
	}
	ino, last := uint64(d.upd.Chunk.Inode), uint64(d.upd.Chunk.Index)
	_, ok := r.last[ino]
	if !ok {
		r.last[ino] = map[uint64]bool{}
	}
	r.last[ino][last] = true
	end := last*core.ChunkSize + uint64(d.upd.Off) + uint64(d.upd.Len)
	if n := d.g.m.nodes[ino]; r.rng.Chance(1, 32) || !ok && r.rng.Chance(1, 2) || r.adopting && n != nil && end <= n.attr.Size && r.rng.Chance(1, 4) {
		d.crashAt = min(d.crashAt, r.s.Time()+core.Tick(r.rng.Below(3000)))
	}
	if r.rng.Chance(1, 16) {
		d.fenceAt = min(d.fenceAt, r.s.Time()+core.Tick(r.rng.Below(1000)))
	}
	if d.upd.ID > d.maxWrite {
		d.maxWrite = d.upd.ID
		if d.left() == 0 && r.lapsedErr == nil {
			r.lapsedErr = fmt.Errorf("daemon %d sent write %d of session %d with no lease left", d.k, d.upd.ID, d.upd.Session)
		}
	}
	if d.takeAt != 0 && d.refusedIDs[d.upd.ID] {
		delete(d.refusedIDs, d.upd.ID)
		r.retried++
	}
	if data == 0 || r.sessionErr != nil {
		return
	}
	id := binary.LittleEndian.Uint64(d.ctx.Pool.Bytes(msg.Buf)[d.upd.Off%core.BlockSize:]) >> 32
	if id == 0 {
		// A copy of a hole writes zeros, which name no handle.
		return
	}
	i := slices.IndexFunc(d.procs, func(pr *runProc) bool { return pr.id == id })
	if r.truncating {
		i = -1
		if w := r.tg.writes[id]; w != nil {
			c := r.hist.Ops()[w.op].Client
			i = slices.IndexFunc(d.procs, func(pr *runProc) bool { return pr.client == c })
		}
	}
	if i >= 0 {
		if h := d.g.m.handles[d.procs[i].p.Fh()]; h != nil && h.session != d.upd.Session {
			r.sessionErr = fmt.Errorf("daemon %d sent write %d of a handle of session %d under session %d", d.k, d.upd.ID, h.session, d.upd.Session)
		}
	}
}

// asked takes a new owner's ask to re-register: the old leader's Read answers held for a move come
// in soon after it, so an owner that failed may answer an open after its re-registration.
func (d *daemon) asked() {
	d.askedAt = d.r.s.Time()
	if d.r.moveEnd == 0 || d.r.movedAt > d.askedAt {
		return
	}
	if d.answered(d.r.moved) {
		d.r.late++
	}
	held := d.held
	d.held, d.armed = nil, false
	for _, h := range held {
		if h.recv && h.ev.Peer.Node == d.r.moved {
			h.at = min(h.at, d.ctx.Now+1+core.Tick(d.r.rng.Below(uint64(answerLatency))))
		}
		d.hold(h)
	}
}

// heldFrom reports whether the daemon holds a message from peer, and until when the last: a
// connection delivers in order, so what comes after it is held as long.
func (d *daemon) heldFrom(peer core.NodeID) (core.Tick, bool) {
	var at core.Tick
	held := false
	for _, h := range d.held {
		if h.recv && !h.again && h.ev.Peer == peer {
			at, held = max(at, h.at), true
		}
	}
	return at, held
}

// release takes every message held from peer, in order, before its connection's loss.
func (d *daemon) release(peer core.NodeID) {
	held := d.held
	d.held = nil
	for _, h := range held {
		if h.recv && !h.again && h.ev.Peer == peer {
			_, _, tok, _ := meta.Peek(&h.ev.Msg)
			d.answer(&h.ev, tok)
		} else {
			d.held = append(d.held, h)
		}
	}
}

// askAgain holds a copy of ev, an owner's drain ask, to take after ReclaimGap and up to
// askAgainAfter more, as the owner's ask sent again before it counted the daemon's answer comes in
// once the purge ran.
func (d *daemon) askAgain(ev *core.Event) {
	group, session, term, volume, ino, err := meta.DecodeDrain(d.ctx.Pool, &ev.Msg)
	var m core.Msg
	if err != nil || meta.EncodeDrain(d.ctx.Pool, group, session, term, volume, ino, &m) != nil {
		return
	}
	at := d.ctx.Now + meta.ReclaimGap + core.Tick(d.r.rng.Below(uint64(askAgainAfter)))
	d.hold(heldSend{ev: core.Event{Kind: core.EvNetRecv, Peer: ev.Peer, Msg: m}, recv: true, at: at, again: true})
}

// hold keeps h until its time, arming readTimer for it if the timer is not armed sooner.
func (d *daemon) hold(h heldSend) {
	d.held = append(d.held, h)
	if !d.armed || h.at < d.armedAt {
		d.armed, d.armedAt = true, h.at
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: readTimer, At: h.at})
	}
}

// sendRoot sends the Txn that creates the volume's root, whose failed check on a later start says
// it is there.
func (d *daemon) sendRoot() {
	d.rout.Reset()
	tok, err := d.rc.Txn(d.ctx, &d.root.Txn, &d.rout)
	if err != nil {
		panic(err)
	}
	d.rootTok = tok
	d.routedRoot()
}

// routedRoot makes the root client's actions and, once the root's Txn is answered, sends setup's
// first request, unless an adopting daemon's churn sent one already, or the Txn again for an
// answer that promises nothing.
func (d *daemon) routedRoot() {
	d.acts = append(d.acts, d.rout.Actions...)
	for _, a := range d.rout.Answers {
		switch {
		case d.r.resizeAnswered(d, a):
		case a.Token != d.rootTok:
		case errResend(a.Err):
			d.sendRoot()
		default:
			d.advance = !d.waiting
		}
	}
}

// next sends setup's next request, or once none is left lets the processes start, the files
// written by the node's processes of an earlier start left without a writer.
func (d *daemon) next() {
	r := d.r
	if d.step == len(d.steps) {
		if d.ready {
			return
		}
		d.ready = true
		for i := range r.files {
			if f := &r.files[i]; f.writer != nil && f.writer.d.k == d.k {
				f.writer = nil
			}
		}
		return
	}
	d.step++
	d.waiting = true
	if d.steps[d.step-1].Opcode == opDirStep {
		d.steps[d.step-1] = r.dirRequest()
	}
	rq := d.steps[d.step-1]
	for _, f := range r.files {
		if rq.Opcode == fuseproto.OpUnlink && f.name == string(rq.Name) {
			r.gaps[f.name] = append(r.gaps[f.name], [2]core.Tick{r.s.Time(), 0})
		}
	}
	rq.Unique = setupUnique + 2*(d.stepsBefore+uint64(d.step))
	d.frame = fuseproto.AppendRequest(d.frame[:0], &rq)
	if err := d.g.Request(d.ctx, d.realtime(), d.frame, &d.out); err != nil {
		panic(err)
	}
}

// left is the lease's time left that the daemon tells the mount.
func (d *daemon) left() core.Tick {
	if d.withheld != 0 && d.ctx.Now >= d.withheld {
		return 0
	}
	return d.h.Left(leaseGrantor, lease.Now(d.ctx))
}

func leaseAt(c core.Clocks) lease.Time { return lease.Time{Boot: c.Boot, Raw: c.Raw} }

// renewLease renews the session lease when its holder is due to ask, the grant coming at once, and
// sets leaseEnd from the lease's time left, ending the node's lapse once it runs again; while none
// runs yet, as before the holder's first bound, it arms leaseTimer for the next renewal.
func (d *daemon) renewLease() {
	t := lease.Now(d.ctx)
	if d.h.Due(leaseGrantor, t) {
		d.asks++
		d.h.Ask(leaseGrantor, core.RequestID(d.asks), t)
		d.h.OnGrant(leaseGrantor, lease.Grant{ID: core.RequestID(d.asks), Run: 1, Raw: t.Raw}, t)
	}
	left := d.h.Left(leaseGrantor, t)
	if left == 0 {
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: d.h.Next(leaseGrantor, t)})
		return
	}
	if d.leaseEnd == 0 {
		d.r.leaseRuns(d.k)
	}
	d.leaseEnd, d.withheld = d.ctx.Now+left, 0
}

func (d *daemon) realtime() int64 { return realtime + int64(d.ctx.Now)*1000 }

// renew hands the mount its session and the lease's time left, but on a resume, whose clocks may
// have stood still, counts the daemon's session lease as its node's session client would, hands the mount the session and the lease's time left again,
// then a Resumed, reading the kernel's queue dry first, as a node's loop does: the lease is
// renewed at its passes when its holder is due, but while it is cut off from the control plane,
// and ends on a Resumed, renewed no sooner than the next pass, as a renewal is a round trip, in a
// pass of its own. It notes in lapses from when the lease ran out to when it ran again, and arms
// leaseTimer for a cut's end or a resume's next pass, at which it renews.
func (d *daemon) renew(resumed bool) {
	r, now := d.r, d.r.s.Time()
	if resumed {
		d.h.Resumed()
		r.adopt.woke[d.k] = append(r.adopt.woke[d.k], now)
	} else {
		d.g.SetSession(d.ctx, d.g.session, d.left(), &d.out)
	}
	before := d.g.until > d.ctx.Now
	if left := d.h.Left(leaseGrantor, lease.Now(d.ctx)); left != 0 {
		d.leaseEnd = d.ctx.Now + left
	} else if d.leaseEnd != 0 {
		r.lapses[d.k] = append(r.lapses[d.k], [2]core.Tick{lapseAt(d.n.Clock(), d.leaseOut, d.leaseEnd, now, resumed), 0})
		d.leaseEnd = 0
	}
	switch {
	case now < d.cutUntil:
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: d.ctx.Now + d.cutUntil - now})
	case d.lapseFenced:
		if d.takeAt == 0 {
			d.takeAt = now
		}
	case resumed:
		d.renewing = true
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: leaseTimer, At: d.ctx.Now + 1})
	case d.renewing:
	default:
		d.renewLease()
	}
	d.leaseOut, _ = d.n.Clock().When(now, d.leaseEnd)
	d.g.SetSession(d.ctx, d.g.session, d.left(), &d.out)
	if resumed {
		n := len(d.g.waiting)
		d.dry()
		if before {
			r.resumeHeld += len(d.g.waiting) - n
		}
		d.g.Resumed(&d.out)
		d.resumed = d.g.m != nil
	}
}

// lapseAt is when a lease ending at CLOCK_BOOTTIME leaseEnd ran out, found at real time now:
// leaseOut is when leaseEnd came on the clocks as they ran at the last pass, now on a resume.
// A pause since the last pass rebased the clocks, past leaseEnd if it came during the pause, and
// When then answers its first argument. The run's stops never speed CLOCK_BOOTTIME up, so leaseOut
// is no later than leaseEnd came, and When from it is exact unless the clocks changed twice since.
func lapseAt(c *clock.Model, leaseOut, leaseEnd, now core.Tick, resumed bool) core.Tick {
	if t, ok := c.When(leaseOut, leaseEnd); ok && !resumed {
		return min(t, now)
	}
	return now
}

// leaseRuns ends client node k's lapse, if one is open, now that a daemon's lease runs again: at
// a renewal, or at a daemon's start, whose successor adopting the mount holds a lease of its own.
func (r *fsRun) leaseRuns(k int) {
	if l := r.lapses[k]; len(l) > 0 && l[len(l)-1][1] == 0 {
		l[len(l)-1][1] = r.s.Time()
	}
}

func (d *daemon) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	return d.pass(ctx, acts, func() {
		if ev.Kind == core.EvTimer && ev.Timer == leaseTimer {
			d.renewing = false
		}
		d.renew(ev.Kind == core.EvResumed)
		_, _, tok, _ := meta.Peek(&ev.Msg)
		switch {
		case ev.Kind == core.EvTimer && ev.Timer == leaseTimer:
		case ev.Kind == core.EvTimer && ev.Timer == readTimer:
			d.armed = false
			held := d.held
			d.held = nil
			for _, h := range held {
				switch {
				case h.at > d.ctx.Now:
					d.hold(h)
				case h.recv:
					_, _, tok, _ := meta.Peek(&h.ev.Msg)
					d.answer(&h.ev, tok)
				default:
					d.acts = append(d.acts, h.a)
				}
			}
		case ev.Kind == core.EvTimer && ev.Timer == routerTimer, ev.Kind == core.EvNetRecv && ev.Msg.Group() && tok>>32 == d.rootTok>>32:
			d.rout.Reset()
			d.rc.OnEvent(d.ctx, ev, &d.rout)
			d.routedRoot()
		case ev.Kind == core.EvPeerLost:
			d.release(ev.Peer)
			d.rout.Reset()
			d.rc.OnEvent(d.ctx, ev, &d.rout)
			d.routedRoot()
			d.g.OnEvent(d.ctx, ev, &d.out)
		default:
			if ev.Kind == core.EvNetRecv {
				at, held := d.heldFrom(ev.Peer)
				_, kind, _, ok := meta.Peek(&ev.Msg)
				if ok && kind == meta.KindReadAnswer && d.r.rng.Chance(1, answerOdds) {
					at, held = max(at, d.ctx.Now+1+core.Tick(d.r.rng.Below(uint64(answerLatency)))), true
				}
				if ok && kind == meta.KindReadAnswer && d.r.moveEnd != 0 && ev.Peer.Node == d.r.moved && d.askedAt < d.r.movedAt {
					at, held = max(at, d.ctx.Now+d.r.moveEnd-d.r.s.Time()), true
				}
				if ok && kind == meta.KindReclaim {
					d.asked()
				}
				if ok && kind == meta.KindDrain && d.r.truncating && d.r.rng.Chance(1, askAgainOdds) {
					d.askAgain(ev)
				}
				if held {
					d.hold(heldSend{ev: *ev, recv: true, at: at})
					return
				}
			}
			d.answer(ev, tok)
		}
	})
}

// dry hands the mount every request the kernel queued, as the frontend reads the device dry
// at an adoption, before a resume and a meta answer.
func (d *daemon) dry() {
	for fr, ok := d.mount.Read(); ok; fr, ok = d.mount.Read() {
		d.frames = append(d.frames, fr)
	}
	for _, fr := range d.frames {
		d.request(fr)
	}
	d.frames = d.frames[:0]
}

// request hands the mount a request the kernel queued, checking that it waits while the daemon's
// lease has lapsed, unless it is INIT or a frame the codec does not decode, such as a newer
// kernel's COPY_FILE_RANGE_64, which the mount answers from its header alone.
func (d *daemon) request(fr []byte) {
	n := len(d.g.waiting)
	if err := d.g.Request(d.ctx, d.realtime(), fr, &d.out); err != nil {
		panic(err)
	}
	if d.left() == 0 && len(d.g.waiting) == n && fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) != fuseproto.OpInit &&
		fuseproto.Decode(fr, new(fuseproto.Request)) == nil && d.r.servedErr == nil {
		d.r.servedErr = fmt.Errorf("daemon %d served request %d of session %d with no lease left", d.k, binary.LittleEndian.Uint64(fr[8:]), d.g.session)
	}
}

// answer hands the mount ev, the kernel's queue read dry first if it is a meta answer, checking
// that a Read answered with an error that lasts fails its request and one answered with any other
// stays in hand to go again.
func (d *daemon) answer(ev *core.Event, tok uint64) {
	r := d.r
	if ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		d.dry()
	}
	if ev.Kind == core.EvNetRecv && d.takeAt != 0 && ev.Peer.Node >= devAt(0).Node && ev.Peer.Node < firstClient {
		frame, data := chunkstore.Frame(d.ctx.Pool, &ev.Msg)
		if chunkstore.DecodeResponse(frame, data, &d.rp) == nil && d.rp.Kind == chunkstore.KindReply && d.rp.Status == chunkstore.StatusRefused {
			d.refusedIDs[d.rp.ID] = true
			r.refused++
		}
	}
	_, kind, _, _ := meta.Peek(&ev.Msg)
	h, sent := d.g.reads[tok]
	if sent && h.group != 0 {
		reopen := h.rd.Reg == meta.RegReopen
		d.g.OnEvent(d.ctx, ev, &d.out)
		if _, still := d.g.reads[tok]; reopen && !still {
			r.reopens++
		}
		return
	}
	if ev.Kind != core.EvNetRecv || kind != meta.KindReadAnswer || !sent || h.record || meta.DecodeReadAnswer(d.ctx.Pool, &ev.Msg, &d.ans) != nil || d.ans.Err == nil {
		d.g.OnEvent(d.ctx, ev, &d.out)
		return
	}
	mt, err := h.token, d.ans.Err
	d.g.OnEvent(d.ctx, ev, &d.out)
	if _, still := d.g.reads[tok]; still {
		return
	}
	_, waits := d.g.m.waits[mt]
	switch {
	case waits == lasting(err) && r.readErr == nil:
		r.readErr = fmt.Errorf("a Read answered %v left its request waiting: %v", err, waits)
	case waits:
		r.transient++
	default:
		r.lasting++
	}
}

// reply writes a reply to the mount, or takes a setup reply and sends setup's next request.
func (d *daemon) reply(frame []byte) {
	if u := binary.LittleEndian.Uint64(frame[8:]); u < setupUnique || u&fuseproto.UniqueResend != 0 {
		// Setup's requests, which the kernel never sent, open files it may not hold.
		switch err := d.mount.Write(frame); {
		case errors.Is(err, sim.ErrWedged):
			if d.r.wedgedErr == nil {
				d.r.wedgedErr = fmt.Errorf("daemon %d at %d µs: %w", d.k, d.ctx.Now, err)
			}
		case err != nil && !errors.Is(err, sim.ErrNoInode):
			panic(fmt.Sprintf("the mount refused a reply: %v", err))
		}
		// The kernel counts the timeout in jiffies, at CLOCK_BOOTTIME's slewed rate, at its slowest
		// bootSlowest thousandths of the raw clock's, which may be the one that ends the lease.
		if t, left := d.mount.Longest(), d.h.Left(leaseGrantor, lease.Now(d.ctx)); t*1000/bootSlowest > left && d.r.timeoutErr == nil {
			d.r.timeoutErr = fmt.Errorf("daemon %d gave a timeout of %d µs, up to %d µs of its raw clock, with %d µs of its lease left", d.k, t, t*1000/bootSlowest, left)
		}
		return
	}
	h, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		panic(err)
	}
	d.waiting, d.advance = false, true
	rq := d.steps[d.step-1]
	if rq.Opcode == fuseproto.OpRename && h.Error == 0 && rq.NodeID != rq.NewDir {
		d.r.dirMoves++
	}
	if h.Error != 0 && d.ready {
		// A fault failed a churn request, which may still apply.
		if name := d.r.rename(rq.Name); name != "" {
			if len(name) > NameMax {
				panic(fmt.Sprintf("daemon %d's churn failed until its file's name passed NameMax, last with errno %d", d.k, -h.Error))
			}
			d.steps = append(d.steps[:d.step], createStep(name))
		}
		// While a process relies on a lock of a session the mount left, the mount refuses every
		// change at once: the create waits for the next churn rather than failing again in a loop.
		d.parked = len(d.g.m.leftLocks) != 0
		d.advance = !d.parked
		return
	}
	if rq.Opcode == fuseproto.OpCreate || rq.Opcode == fuseproto.OpMknod {
		if h.Error != 0 {
			panic(fmt.Sprintf("setup's create of %q failed with errno %d", rq.Name, -h.Error))
		}
		e, err := fuseproto.DecodeEntry(body[:min(len(body), 128)])
		if err != nil {
			panic(err)
		}
		if g := d.r.gaps[string(rq.Name)]; len(g) > 0 && g[len(g)-1][1] == 0 {
			g[len(g)-1][1] = d.r.s.Time()
		}
		d.r.names[e.NodeID] = string(rq.Name)
		for i := range d.r.files {
			if f := &d.r.files[i]; f.name == string(rq.Name) {
				f.ino = e.NodeID
			}
		}
		if rq.Opcode == fuseproto.OpMknod {
			return
		}
		o, err := fuseproto.DecodeOpen(body[128:])
		if err != nil {
			panic(err)
		}
		d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, Fh: o.Fh})
	}
}

// Ready reports a request the kernel queued, which the daemon reads in order.
func (d *daemon) Ready() bool { return len(d.frames) > 0 }

func (d *daemon) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return d.pass(ctx, acts, func() {
		d.renew(false)
		if len(d.frames) == 0 {
			return
		}
		fr := d.frames[0]
		d.frames = d.frames[1:]
		d.request(fr)
	})
}

// injects reports whether faults that fail system calls are injected on the daemon now: while its
// processes run, before the quiet time.
func (d *daemon) injects() bool { return d.ready && d.r.s.Time() < runFor }

// injects reports whether faults that fail system calls are injected now on node id's daemon, if
// it runs one.
func (r *fsRun) injects(id uint32) bool {
	k := daemonOf(id)
	return k >= 0 && r.ds[k].injects()
}

// fence fences d's session: half the time the daemon takes a new one at once and tend hands the
// devices the table after, half of those times up to fenceLag later, and half the time tend hands
// the devices the table first, and one time in four the replicas too, and the daemon takes a new
// session up to takeLag past ClientRetryAfter, or one time in four past the fence, half of those times at an open's registration
// in flight, or once an owner refuses the old session as fenced, if either comes first.
func (r *fsRun) fence(d *daemon) {
	r.version++
	d.live = 0
	if r.rng.Chance(1, 2) {
		if d.takeAt == 0 {
			r.untaken[d.k] = append(r.untaken[d.k], [2]core.Tick{r.s.Time(), 0})
			wait := chunkstore.ClientRetryAfter
			if r.rng.Chance(1, 4) {
				wait = 0
			}
			d.takeAt = r.s.Time() + 1 + wait + core.Tick(r.rng.Below(uint64(takeLag)))
			d.takeOnOpen, d.ownersFirst = r.rng.Chance(1, 2), r.rng.Chance(1, 4)
		}
		return
	}
	if r.rng.Chance(1, 2) && r.tableAt <= r.s.Time() {
		r.tableAt = r.s.Time() + 1 + core.Tick(r.rng.Below(uint64(fenceLag)))
	}
	r.take(d)
}

// evict fences d's session: at once, or in the truncate run as the control plane does, once the
// daemon, cut off from renewing until past its lease's end, has let its lease run out, since a
// drain that ends at the fence relies on the fenced daemon committing nothing after it.
func (r *fsRun) evict(d *daemon) {
	if !r.truncating {
		r.fence(d)
		return
	}
	d.cutUntil = max(d.cutUntil, r.s.Time()+runLease+1+core.Tick(r.rng.Below(uint64(maxCut-runLease))))
	d.fenceLapse = true
}

// take hands daemon d its node's session, abandoning the old one's chunk client.
func (r *fsRun) take(d *daemon) {
	if u := r.untaken[d.k]; d.takeAt != 0 && len(u) > 0 && u[len(u)-1][1] == 0 {
		u[len(u)-1][1] = r.s.Time()
	}
	r.session++
	if d.lapseFenced {
		r.lapseFences++
	}
	d.takeAt, d.session, d.live, d.lapseFenced, d.inc, r.next = 0, r.session, r.session, false, 0, r.session+1
	r.tape.Record(0, 0, d.k, "daemon %d takes session %d", d.k, d.session)
	clear(d.refusedIDs)
	r.faultAt[d.k] = append(r.faultAt[d.k], r.s.Time())
	r.takes[d.k] = append(r.takes[d.k], r.s.Time())
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			if d.g.cl.Pending() > 0 {
				r.abandons++
			}
			old := d.g.cl.LastID()
			r.heldTaken += len(d.g.writes)
			if d.g.cl.Pending() > 0 && r.s.Time() < r.tableAt {
				r.lateTables++
			}
			d.g.SetSession(d.ctx, d.session, d.left(), &d.out)
			d.crashAtTake()
			if d.leaseEnd == 0 {
				d.renew(false)
			}
			if d.g.cl.LastID() < old && r.idsErr == nil {
				r.idsErr = fmt.Errorf("session %d's chunk client starts at ID %d, below the old one's %d", d.session, d.g.cl.LastID(), old)
			}
		})
	})
}
