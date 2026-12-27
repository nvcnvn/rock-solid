package node

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The purge run: the nodes run's cluster with its filesystem group, fsGroup, whose voters the
// control plane places on the storage nodes' devices, and a mount on a node of its own. The mount
// creates each volume, volume v in pool v, with purgeFiles files of fileChunks chunks, and writes
// a block into each chunk under node 4's session. Then, under faults (a storage node crashed and restarted, the filesystem group's
// leader's among them, and links between storage nodes cut), it unlinks some files and
// truncates the others, sending each change to the group's leader until the leader's state shows
// it. Once every link heals and every node is back, every purge entry must be gone within
// purgeWithin, and no store may hold a chunk of an unlinked file or one wholly past a truncated
// file's size. Throughout, a purger's punch leaves a device only while the device's replica leads
// the punch's term under its lease.
const (
	fsGroup    = runGroup + 1
	purgeFiles = 8
	fileChunks = 4
	invPunch   = "a purger's punch leaves a device only under its term's lease, naming the acknowledged session-table version it was made under"
	invLeft    = "a purger that sent a punch of a chunk sends no older one of its term again"
	invPurged  = "every purge entry is consumed and its chunks freed"
)

// purgeWithin covers the grace period of a new owner in the worst case: a lease until it asks to evict a session that does not
// re-register, another until a control-plane leader that just took over hears it, and the session's own wait.
const purgeWithin = 2*meta.SessionLease + meta.DeadWait + 20*Interval

type purgeRun struct {
	*nodesRun
	// vols is how many volumes the run makes, each in a pool of its own.
	vols int
	// files is how many files each volume gets.
	files int
	// group is the filesystem group, fsGroup until a restore replaces it.
	group   uint64
	mount   core.NodeID
	cl      *chunkstore.Client
	cout    chunkstore.ClientOutput
	written int
	// wants is the newest epoch the mount's client asked a placement table for.
	wants   uint64
	token   uint64
	sentAt  core.Tick
	punches int
	// floored counts the punches that named a session-table floor above 0.
	floored int
	// failovers counts the filesystem group's leaders seen after the first.
	failovers int
	lastLead  *meta.RoundShard
	// underCut counts the punches of term cutTerm sent once its leader was cut off at cutAt.
	cutAt                        core.Tick
	cutTerm, underCut            uint64
	punchErr, purgeErr, storeErr error
	// newest is the last request ID of a punch sent for each chunk by a term's purger, and leftErr an older one sent after it.
	newest  map[chunkPunch]core.RequestID
	leftErr error
	// made is each device's acknowledged session-table version and its purge clients' last
	// request IDs as its loop's step began: a punch with a higher ID was made in the step.
	made map[*devMachine]*punchMark
}

type punchMark struct {
	acked uint64
	last  []purgeLast
}

type chunkPunch struct {
	shard, term uint64
	pool        core.PoolID
	chunk       core.ChunkID
}

type purgeLast struct {
	group, term uint64
	id          core.RequestID
}

func newPurgeRun(t testing.TB, seed uint64, p purgePlants) *purgeRun {
	return newPurgeRunOf(t, seed, p, runDisk{})
}

func newPurgeRunOf(t testing.TB, seed uint64, p purgePlants, d runDisk) *purgeRun {
	r := &purgeRun{nodesRun: newNodesRunOf(t, seed, loopPlants{purge: p}, d), vols: 1, files: purgeFiles, group: fsGroup}
	r.inv.Record(invPunch, &r.punchErr)
	r.inv.Record(invLeft, &r.leftErr)
	r.inv.Record(invPurged, &r.purgeErr)
	r.newest = map[chunkPunch]core.RequestID{}
	r.sent, r.begin, r.made = r.checkPunch, r.mark, map[*devMachine]*punchMark{}
	n := r.s.AddNode(runClock, nil, func(n *sim.Node) {
		r.mount = n.Start(sim.MachineFunc(r.onMount), nil)
	})
	r.mount.Node = n.ID()
	return r
}

// mark records dm's acknowledged version and its purge clients' last request IDs.
func (r *purgeRun) mark(dm *devMachine) {
	m := r.made[dm]
	if m == nil {
		m = &punchMark{}
		r.made[dm] = m
	}
	m.acked, m.last = 0, m.last[:0]
	if d := dm.dl.D; d != nil {
		m.acked = d.sess.Acked
		for _, c := range d.ph.clients {
			m.last = append(m.last, purgeLast{c.group, c.term, c.cl.LastID()})
		}
	}
}

// checkPunch records a purger's punch sent while its device's replica of the shard does not lead
// the punch's term under its lease, or one made in this step naming a floor below the
// acknowledged version its device held as the step began. A resend names the floor its punch was
// made under, as the purge model's punch keeps the acknowledgments it was sent under.
func (r *purgeRun) checkPunch(dm *devMachine, a *core.Action) {
	var u chunkstore.Update
	if k, err := chunkstore.Peek(a.Msg.Inline()); err != nil || k != chunkstore.KindPunch || chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) != nil ||
		u.Session&chunkstore.PurgerSession(0) == 0 || u.Session == chunkstore.SweeperSession(uint32(u.Session)) {
		return
	}
	r.punches++
	if r.cutAt != 0 && u.Term == r.cutTerm {
		r.underCut++
	}
	var sh *meta.RoundShard
	if dm.dl.D != nil {
		sh = dm.dl.D.Meta(u.Shard)
	}
	ok := sh != nil && sh.Shard() != nil && sh.Shard().Raft().Leader() == sh.ReplicaID() && sh.Shard().Raft().Term() == u.Term &&
		sh.Shard().Raft().LeaseRead(dm.l.Context())
	if !ok && r.punchErr == nil {
		r.punchErr = fmt.Errorf("at %d device %#x sent a punch of shard %d's term %d to %+v without that term's lease", r.s.Time(), dm.dl.Cfg.Device, u.Shard, u.Term, a.Peer)
	}
	if u.Floor > 0 {
		r.floored++
	}
	at := chunkPunch{u.Shard, u.Term, u.PG.PG.Pool, u.Chunk}
	if u.ID < r.newest[at] && r.leftErr == nil {
		r.leftErr = fmt.Errorf("at %d device %#x sent punch %d of %+v again after punch %d", r.s.Time(), dm.dl.Cfg.Device, u.ID, u.Chunk, r.newest[at])
	}
	r.newest[at] = max(r.newest[at], u.ID)
	m := r.made[dm]
	i := slices.IndexFunc(m.last, func(l purgeLast) bool { return l.group == u.Shard && l.term == u.Term })
	if (i < 0 || u.ID > m.last[i].id) && u.Floor < m.acked && r.punchErr == nil {
		r.punchErr = fmt.Errorf("at %d device %#x made a punch naming floor %d below its acknowledged version %d", r.s.Time(), dm.dl.Cfg.Device, u.Floor, m.acked)
	}
}

// onMount hands the mount's client what reaches it; the Txns' answers are dropped, as the run
// reads the leader's state instead.
func (r *purgeRun) onMount(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if r.cl == nil || ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		free(ctx, &ev.Msg)
		return acts
	}
	r.cout.Reset()
	r.cl.OnEvent(ctx, ev, &r.cout)
	return r.took(acts)
}

// took counts the mount's writes the client's output answers and returns its sends.
func (r *purgeRun) took(acts []core.Action) []core.Action {
	r.wants = max(r.wants, r.cout.Fetch)
	for _, d := range r.cout.Done {
		if d.Status != chunkstore.StatusOK && r.purgeErr == nil {
			r.purgeErr = fmt.Errorf("a write of the mount's was answered %v", d.Status)
		}
		r.written++
	}
	return append(acts, r.cout.Actions...)
}

// hadThreeVoters reports whether a replica of the filesystem group applied a configuration of three
// voters: a new group starts with fewer and takes the others once they caught up, and until then a
// wiped disk may take its majority, which waits for an operator.
func (r *purgeRun) hadThreeVoters() bool {
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil {
				if a := d.Meta(r.group); a != nil && a.Shard() != nil {
					if _, conf := a.Shard().Raft().Applied(); len(conf.Voters) == meta.Voters {
						return true
					}
				}
			}
		}
	}
	return false
}

// unheard reports whether a storage node counts a mount its leader has not heard from, as its last answer from the leader
// says: at a whole write-back buffer, more than the run's disks may hold, so a write that adds data waits until its node's
// next answer counts none.
func (r *purgeRun) unheard() bool {
	return slices.ContainsFunc(r.ns, func(sr *storeRep) bool {
		return sr.nl.N != nil && slices.ContainsFunc(sr.nl.N.disks.Grants, func(g meta.PoolGrant) bool { return g.Unheard != 0 })
	})
}

// leader is the device hosting the filesystem group's leader with its lease, and that replica.
func (r *purgeRun) leader() (*devMachine, *meta.RoundShard) {
	for _, sr := range r.ns {
		if !r.s.Node(sr.id).Up() {
			continue
		}
		ctx := r.s.Node(sr.id).Context()
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				continue
			}
			a := dm.dl.D.Meta(r.group)
			if a != nil && a.Err() == nil && a.Shard() != nil && a.Shard().Raft().Leader() == a.ReplicaID() && a.Shard().Raft().LeaseRead(&ctx) {
				if a != r.lastLead && r.lastLead != nil {
					r.failovers++
				}
				r.lastLead = a
				return dm, a
			}
		}
	}
	return nil, nil
}

// leads is the device leader names, once there is one: a lease may lapse for a moment on any schedule.
func (r *purgeRun) leads() (dm *devMachine) {
	r.t.Helper()
	if !r.until(faultFor, func() bool { dm, _ = r.leader(); return dm != nil }) {
		r.t.Fatalf("at %d nobody leads the filesystem group", r.s.Time())
	}
	return dm
}

// fsKey is k in volume v's fs/ space.
func fsKey(v uint32, k meta.Key) []byte {
	k.Space, k.Volume = meta.SpaceFS, v
	b, err := meta.AppendKey(nil, &k)
	if err != nil {
		panic(err)
	}
	return b
}

// get reads key from a's state.
func get(a *meta.RoundShard, key []byte) ([]byte, bool) { return a.Shard().State().Tree().Get(key) }

func attrOf(a *meta.RoundShard, vol uint32, ino uint64) (meta.Attr, bool) {
	var at meta.Attr
	v, ok := get(a, fsKey(vol, meta.Key{Inode: ino, Tag: meta.InodeAttr}))
	return at, ok && meta.DecodeAttr(v, &at) == nil
}

func pendingOf(a *meta.RoundShard, vol uint32, ino uint64) *meta.Purge {
	v, ok := get(a, fsKey(vol, meta.Key{Tag: meta.SlotPurge, ID: ino}))
	if !ok {
		return nil
	}
	p, err := meta.DecodePurge(v)
	if err != nil {
		panic(err)
	}
	return &p
}

// commit sends the Txn build makes in volume vol from the leader's state until done holds of that
// state, again every 10 heartbeats while it does not.
func (r *purgeRun) commit(what string, vol uint32, done func(a *meta.RoundShard) bool, build func(fs *meta.FS, a *meta.RoundShard) error) error {
	r.sentAt = 0
	ok := r.until(60*Interval, func() bool {
		dm, a := r.leader()
		if a == nil {
			return false
		}
		if done(a) {
			return true
		}
		if r.sentAt != 0 && r.s.Time() < r.sentAt+10*Interval {
			return false
		}
		fs := meta.FS{Volume: vol}
		if err := build(&fs, a); err != nil {
			r.t.Fatalf("%s: %v", what, err)
		}
		r.sentAt, r.token = r.s.Time(), r.token+1
		to := core.NodeID{Node: dm.sr.id, Loop: dm.dl.Cfg.Loop}
		r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
			s := core.Action{Kind: core.ActNetSend, Peer: to}
			if err := meta.EncodeTxn(ctx.Pool, r.group, r.token, &fs.Txn, &s.Msg); err != nil {
				r.t.Fatal(err)
			}
			return append(acts, s)
		})
		return false
	})
	if !ok {
		return fmt.Errorf("at %d %s never committed", r.s.Time(), what)
	}
	return nil
}

func fileIno(i int) uint64             { return uint64(i) + 2 }
func fileName(i int) []byte            { return []byte(fmt.Sprintf("f%d", i)) }
func (r *purgeRun) unlinks(i int) bool { return i%2 == 0 }

// cut is the size file i is truncated to, drawn from its index: in its first chunk, in a middle
// one, or on a chunk's boundary.
func cutOf(i int) uint64 {
	return [...]uint64{core.ChunkSize / 3, 2*core.ChunkSize + 5*core.BlockSize + 17, core.ChunkSize, 0}[i/2%4]
}

// prepare places the filesystem group, commits each volume and its files, and writes every chunk.
func (r *purgeRun) prepare() error {
	if err := r.volumes(); err != nil {
		return err
	}
	for vol := range uint32(r.vols) {
		vol++
		for i := range r.files {
			if err := r.commit(fmt.Sprintf("volume %d's file %d's create", vol, i), vol, func(a *meta.RoundShard) bool { _, ok := attrOf(a, vol, fileIno(i)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
				at := meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: fileChunks * core.ChunkSize, AllocEnd: fileChunks}
				return fs.Create(meta.RootInode, meta.RootInode, fileName(i), fileIno(i), &at, nil, 1)
			}); err != nil {
				return err
			}
		}
	}
	if err := r.write(); err != nil {
		return err
	}
	r.t.Logf("files written at %d", r.s.Time())
	return nil
}

// volumes places the pools and commits each volume.
func (r *purgeRun) volumes() error {
	if err := r.setup(); err != nil {
		return err
	}
	for vol := range uint32(r.vols) {
		vol++
		if err := r.commit(fmt.Sprintf("volume %d", vol), vol, func(a *meta.RoundShard) bool { _, ok := attrOf(a, vol, meta.RootInode); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.CreateVolume(&meta.Volume{Pool: core.PoolID(vol)}, nil, 0, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})
		}); err != nil {
			return err
		}
	}
	return nil
}

// change commits file i's unlink, or its truncate to cutOf(i), in every volume.
func (r *purgeRun) change(i int) error {
	for vol := range uint32(r.vols) {
		vol++
		var err error
		if r.unlinks(i) {
			err = r.commit(fmt.Sprintf("volume %d's file %d's unlink", vol, i), vol, func(a *meta.RoundShard) bool { at, ok := attrOf(a, vol, fileIno(i)); return !ok || at.Nlink == 0 }, func(fs *meta.FS, a *meta.RoundShard) error {
				at, _ := attrOf(a, vol, fileIno(i))
				return fs.Unlink(meta.RootInode, fileName(i), fileIno(i), &at, 2)
			})
		} else {
			err = r.commit(fmt.Sprintf("volume %d's file %d's truncate", vol, i), vol, func(a *meta.RoundShard) bool { at, ok := attrOf(a, vol, fileIno(i)); return ok && at.Size == cutOf(i) }, func(fs *meta.FS, a *meta.RoundShard) error {
				at, _ := attrOf(a, vol, fileIno(i))
				b := at
				b.Size = cutOf(i)
				return fs.Truncate(fileIno(i), &at, &b, pendingOf(a, vol, fileIno(i)))
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// finish heals every link and runs until no purge entry is left and the stores hold no chunk of
// the first n files past its change, then checks every invariant.
func (r *purgeRun) finish(n int) error {
	for i := range r.cuts {
		r.cuts[i].healAt = 0
	}
	if !r.until(purgeWithin+settleWithin, func() bool { return r.settled() && r.purged() && r.checkStores(n) }) {
		r.purgeErr = fmt.Errorf("at %d purge entries left %v, stores %v, unsettled %q", r.s.Time(), !r.purged(), r.storeErr, r.unsettled())
		return r.inv.Check()
	}
	r.t.Logf("purged at %d after %d failovers, %d punches over the network, %d naming a floor", r.s.Time(), r.failovers, r.punches, r.floored)
	if r.punches > 0 && r.floored == 0 && r.punchErr == nil {
		r.punchErr = fmt.Errorf("none of %d punches named a session-table floor", r.punches)
	}
	return r.inv.Check()
}

func (r *purgeRun) run() error {
	if err := r.prepare(); err != nil {
		return err
	}
	for i := range purgeFiles {
		if err := r.change(i); err != nil {
			return err
		}
		r.until(purgeWithin, func() bool { return r.purging(i) || r.held(i) == 0 })
		r.fault(r.rng.Below(5))
		r.until(core.Tick(r.rng.Below(uint64(2*Interval))), func() bool { return false })
	}
	r.until(faultFor, func() bool { return false })
	return r.finish(purgeFiles)
}

// addrs is the longest list of the disks' loops a device was told.
func (r *purgeRun) addrs() []meta.DiskAddr {
	var addrs []meta.DiskAddr
	for _, s := range r.ns {
		for _, dm := range s.dms {
			if dm.dl.D != nil && len(dm.dl.D.ph.addrs) > len(addrs) {
				addrs = dm.dl.D.ph.addrs
			}
		}
	}
	return addrs
}

// handAddrs hands the mount's client the disks' loops. A disk that just joined may be in the table
// before a heartbeat's answer brings its loop, so the run hands them again while writes wait, as a node does its mount.
func (r *purgeRun) handAddrs() {
	for _, a := range r.addrs() {
		r.cl.SetAddr(a.Disk, a.At)
	}
}

// handTable hands the mount's client the leader's placement table once the client asked for one
// newer than its own and the leader holds one, as a node's table fetch would: a write refused for
// an older epoch waits for that table.
func (r *purgeRun) handTable() {
	l := r.nodesRun.leader()
	if r.wants <= r.cl.Epoch() || l < 0 {
		return
	}
	table := *r.vs[l].h.Control().Table()
	if table.Epoch <= r.cl.Epoch() {
		return
	}
	r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.cout.Reset()
		r.cl.SetTable(ctx, table, &r.cout)
		return r.took(acts)
	})
}

// write writes a block of ones at the start of every chunk of every file of every volume, under
// node 4's session.
func (r *purgeRun) write() error {
	sr := r.ns[0]
	ctx4 := r.s.Node(sr.id).Context()
	session, _ := sr.nl.N.Session(&ctx4)
	if session == 0 || len(r.addrs()) == 0 {
		return errors.New("no session or disk addresses for the mount")
	}
	table := *r.vs[r.nodesRun.leader()].h.Control().Table()
	block := make([]byte, core.BlockSize)
	for i := range block {
		block[i] = 1
	}
	r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: session, Incarnation: 1})
		r.handAddrs()
		r.cout.Reset()
		r.cl.SetTable(ctx, table, &r.cout)
		for token := range uint64(r.vols * r.files * fileChunks) {
			r.put(ctx, token, block)
		}
		return append(acts, r.cout.Actions...)
	})
	if !r.until(setupWithin, func() bool {
		r.handAddrs()
		r.handTable()
		return r.written == r.vols*r.files*fileChunks
	}) {
		return fmt.Errorf("at %d %d of the mount's writes were answered", r.s.Time(), r.written)
	}
	return nil
}

// put writes block at the start of the chunk token names, by volume, file and chunk.
func (r *purgeRun) put(ctx *core.Context, token uint64, block []byte) {
	file, c := token/fileChunks, token%fileChunks
	vol, i := int(file)/r.files, int(file)%r.files
	f := chunkstore.File{Pool: core.PoolID(vol + 1), Volume: core.VolumeID(vol + 1), Inode: core.InodeID(fileIno(i))}
	if err := r.cl.Write(ctx, token+1, f, c*core.ChunkSize, block, false, &r.cout); err != nil {
		r.t.Fatal(err)
	}
}

// fault, run as a change's purge starts, may crash the filesystem leader's node
// or cut it from both other storage nodes, so its lease lapses with punches in flight, or crash
// another storage node, whose stores' primaries then move, or crash one of the others and cut it
// from the third for longer than a lease, so its lease lapses and may come back in its term.
func (r *purgeRun) fault(kind uint64) {
	dm, _ := r.leader()
	if dm == nil {
		return
	}
	d := 300_000 + core.Tick(r.rng.Below(uint64(3*Interval)))
	lapse := lease.DefaultConfig.Lease + d
	switch kind {
	case 0:
		r.s.CrashFor(dm.sr.id, d)
	case 1:
		for _, sr := range r.ns {
			if sr.id != dm.sr.id {
				r.s.Partition(dm.sr.id, sr.id, false)
				r.cuts = append(r.cuts, cut{dm.sr.id, sr.id, r.s.Time() + d})
			}
		}
	case 2:
		if id := uint32(firstStore + r.rng.Below(uint64(len(devicesOn)))); id != dm.sr.id && r.s.Node(id).Up() {
			r.s.CrashFor(id, d)
		}
	case 3:
		down := true
		for _, sr := range r.ns {
			if sr.id == dm.sr.id {
				continue
			}
			if down {
				if r.s.Node(sr.id).Up() {
					r.s.CrashFor(sr.id, d+lapse)
				}
				down = false
				continue
			}
			r.s.Partition(dm.sr.id, sr.id, false)
			r.cuts = append(r.cuts, cut{dm.sr.id, sr.id, r.s.Time() + lapse})
		}
	}
}

// purged reports whether the filesystem group's leader holds no purge entry.
func (r *purgeRun) purged() bool {
	_, a := r.leader()
	if a == nil {
		return false
	}
	var sc meta.ScanResult
	for vol := range uint32(r.vols) {
		if err := a.Shard().Scan(fsKey(vol+1, meta.Key{Tag: meta.SlotPurge}), fsKey(vol+1, meta.Key{Tag: meta.SlotPurge + 1}), 1, &sc); err != nil || len(sc.KVs) != 0 {
			return false
		}
	}
	return true
}

// purging reports whether the filesystem group's leader holds file i's purge entry in volume 1.
func (r *purgeRun) purging(i int) bool {
	_, a := r.leader()
	return a != nil && pendingOf(a, 1, fileIno(i)) != nil
}

// held is how many chunks of file i past its change, in every volume, the stores of their PGs'
// members hold in the volume's pool, a chunk counted once per member that holds it. A disk a PG
// left keeps its copies, which no purge reaches.
func (r *purgeRun) held(i int) int {
	n, from := 0, uint64(0)
	if !r.unlinks(i) {
		from = meta.Chunks(cutOf(i))
	}
	for vol := range r.vols {
		pool := core.PoolID(vol + 1)
		for c := from; c < fileChunks; c++ {
			id := core.ChunkID{Volume: core.VolumeID(vol + 1), Inode: core.InodeID(fileIno(i)), Index: uint32(c)}
			r.stores(func(d *Device) {
				if member(d.Replica(), pool, id) && len(d.Store().Index().Extents(nil, pool, id, 0)) != 0 {
					n++
				}
			})
		}
	}
	return n
}

// stores calls f with every device running a store and a replica.
func (r *purgeRun) stores(f func(d *Device)) {
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Store() != nil && d.Store().Index() != nil && d.Replica() != nil {
				f(d)
			}
		}
	}
}

// member reports whether rep's disk is a member of chunk c's PG of pool in its table.
func member(rep *chunkstore.Replica, pool core.PoolID, c core.ChunkID) bool {
	t := rep.Table()
	i := slices.IndexFunc(t.Pools, func(p chunkstore.PoolTable) bool { return p.ID == pool })
	if i < 0 {
		return false
	}
	pgs := t.Pools[i].PGs
	return slices.ContainsFunc(pgs[core.PGIndexOf(c.Hash(), uint32(len(pgs)))].Members, func(m chunkstore.Member) bool { return m.Disk == rep.Disk() })
}

// checkStores reports whether the stores hold no chunk of the first n files past its change, and
// records one that does.
func (r *purgeRun) checkStores(n int) bool {
	for i := range n {
		if h := r.held(i); h != 0 {
			r.storeErr = fmt.Errorf("the stores hold %d chunks of file %d, unlinked %v, after its purge", h, i, r.unlinks(i))
			return false
		}
	}
	r.storeErr = nil
	return true
}

func runPurge(t *testing.T, seed uint64, p purgePlants) error {
	r := newPurgeRun(t, seed, p)
	err := r.run()
	t.Logf("seed %d: %d steps, %d s simulated", seed, r.s.Steps(), r.s.Time()/1_000_000)
	return err
}

// Purgers on storage nodes free unlinked and truncated files' chunks through real devices, under
// failovers, restarts and cut links, and send each punch only under its term's lease.
func TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		if err := runPurge(t, seed, purgePlants{}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Each planted bug of the purge host fails the purge run at a seed from its first.
func TestPlantedPurgeHostBugsFailThePurgeRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name  string
		seed  uint64
		n     int
		plant purgePlants
		inv   string
	}{
		{"a term's client kept past its lease", 0, seeds.For(18, 60), purgePlants{keepClient: true}, invPunch},
		{"a dropped punch answered OK, and none given up before", 0, seeds.For(34, 60), purgePlants{droppedOK: true, waitsAlways: true}, invPurged},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(runPurge(t, seed, p.plant), p.inv) }) {
			t.Errorf("%s: the scan from seed %d broke no %q", p.name, p.seed, p.inv)
		}
	}
}

// An unlinked file's chunks are freed from every store of the storage nodes.
func TestAnUnlinkedFilesChunksAreFreedOnAStorageNode(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	if r.held(0) == 0 {
		t.Fatal("no store holds file 0's chunks before its unlink")
	}
	if err := r.change(0); err != nil {
		t.Fatal(err)
	}
	if err := r.finish(1); err != nil {
		t.Fatal(err)
	}
}

// A truncate in each of two pools on the same disks frees its chunks in its own pool: each punch
// names its volume's pool.
func TestATruncateInEachOfTwoPoolsFreesItsChunksInItsOwnPool(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	r.pools, r.vols = 2, 2
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	const file = 1
	if r.unlinks(file) || r.held(file) == 0 {
		t.Fatalf("file %d is unlinked, or no store holds its chunks before its truncate", file)
	}
	if err := r.change(file); err != nil {
		t.Fatal(err)
	}
	if !r.until(purgeWithin, func() bool { return r.purged() && r.held(file) == 0 }) {
		t.Fatalf("at %d purge entries left %v, the stores hold %d chunks past the cuts", r.s.Time(), !r.purged(), r.held(file))
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}

// A new leader's purger finishes a run its predecessor left: the leader's node crashes once its
// purger freed some of an unlinked file's chunks, and the next leader frees the rest.
func TestANewLeadersPurgerFinishesARunItsPredecessorLeft(t *testing.T) {
	seeds.Find(t, 0, 20, "a leader seen part way through file 0's chunks", func(seed uint64) bool { return leaderCrashesMidPurge(t, seed) })
}

func leaderCrashesMidPurge(t *testing.T, seed uint64) bool {
	r := newPurgeRun(t, seed, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	before := r.held(0)
	if err := r.change(0); err != nil {
		t.Fatal(err)
	}
	if !r.until(purgeWithin, func() bool { return r.purging(0) && r.held(0) < before }) {
		return false
	}
	_, first := r.leader()
	r.fault(0)
	if !r.until(faultFor, func() bool { _, a := r.leader(); return a != nil && a != first }) || !r.purging(0) {
		t.Fatal("no new leader took over file 0's purge entry")
	}
	if err := r.finish(1); err != nil {
		t.Fatal(err)
	}
	return true
}

// A purger term's punch to a primary its leader can no longer reach is never sent again once the
// term's lease lapsed, to its old primary or a new one: as file 0's purge starts, the leader's
// node is cut from one storage node while the other is down, for longer than a lease.
func TestAPurgerTermsPunchIsNeverSentAgainOnceItsLeaseLapsed(t *testing.T) {
	seeds.Find(t, 0, 20, "a purge seen as it starts", func(seed uint64) bool {
		err := lapseRun(t, seed, purgePlants{})
		if err != nil && !errors.Is(err, errNoPurge) {
			t.Fatal(err)
		}
		return err == nil
	})
}

var errNoPurge = errors.New("file 0's purge was over before the run saw it")

func lapseRun(t *testing.T, seed uint64, p purgePlants) error {
	r := newPurgeRun(t, seed, p)
	if err := r.prepare(); err != nil {
		return err
	}
	if err := r.change(0); err != nil {
		return err
	}
	if !r.until(purgeWithin, func() bool { return r.purging(0) }) {
		return errNoPurge
	}
	_, a := r.leader()
	r.cutAt, r.cutTerm = r.s.Time(), a.Shard().Raft().Term()
	r.fault(3)
	r.until(faultFor, func() bool { return false })
	if r.underCut == 0 {
		return errors.New("the cut leader sent no punch of its term")
	}
	return r.finish(1)
}

// A storage node's facts say, for the filesystem group it leads, that its purger runs and holds nothing
// once the entries are purged; a replica that does not lead reports none. Every replica reports its
// disk's slowest round lately and its hang threshold.
func TestTheLeadersFactsSayItsPurgerRuns(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	if err := r.change(0); err != nil {
		t.Fatal(err)
	}
	if err := r.finish(1); err != nil {
		t.Fatal(err)
	}
	lead := r.leads()
	var leaders, others int
	for _, sr := range r.ns {
		ctx := r.s.Node(sr.id).Context()
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				continue
			}
			var f ops.Facts
			dm.dl.D.Facts(&ctx, &f)
			for _, rep := range f.Replicas {
				if rep.Group == fsGroup && (rep.SlowestRoundUs == 0 || rep.HungAfterUs < 1_000_000) {
					t.Errorf("replica %d of group %d reports no round time or hang threshold: slowest %d us, hung after %d us", rep.ID, rep.Group, rep.SlowestRoundUs, rep.HungAfterUs)
				}
				switch {
				case rep.Group != fsGroup:
				case rep.Leader == rep.ID && dm == lead:
					leaders++
					if p := rep.Purge; p == nil || !p.Running || !p.HasTable || p.NoTableUs != 0 || p.Pending != 0 {
						t.Errorf("the leader of group %d reports its purger as %+v", rep.Group, p)
					}
				case rep.Purge != nil:
					t.Errorf("replica %d of group %d, which does not lead, reports a purger: %+v", rep.ID, rep.Group, *rep.Purge)
				default:
					others++
				}
			}
		}
	}
	if leaders != 1 || others == 0 {
		t.Fatalf("%d leaders and %d other replicas of group %d reported", leaders, others, fsGroup)
	}
}

// Seed 4: a punch made under acknowledged version 1 is resent after the device holds version 2,
// still naming 1, the floor its purger gave it.
func TestAPurgersResentPunchKeepsTheFloorItWasMadeUnder(t *testing.T) {
	if err := runPurge(t, 4, purgePlants{}); err != nil {
		t.Fatal(err)
	}
}

// At seed 249 a primary refuses a write of the mount's for a newer epoch than the client's
// table, and the client asks for that table: the run hands it the leader's, as a node's fetch would.
func TestThePurgeRunsClientGetsTheTableItAsksFor(t *testing.T) {
	if err := runPurge(t, 249, purgePlants{}); err != nil {
		t.Fatal(err)
	}
}
