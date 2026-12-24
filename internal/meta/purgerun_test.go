package meta

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lease/leasetest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const invPurged = "once a purge settles, no chunk of a deleted inode remains and no byte it did not cut is lost"

const (
	// purgeFor is how long the run's operations and faults last, and purgeQuiet the time after
	// them for the purges to settle.
	purgeFor   = core.Tick(16_000_000)
	purgeQuiet = core.Tick(12_000_000)
	// purgeGap is the most time between two of the run's filesystem operations, and purgeWait how
	// long one waits for its answer before its outcome is left to what a later read shows.
	purgeGap  = core.Tick(40_000)
	purgeWait = core.Tick(400_000)
	// purgeMoveAt is when the leader first moves, and purgeMoveGap the most time between moves; a
	// leader cut off from the others stays cut off for purgeCut, past its lease and an election.
	purgeMoveAt  = core.Tick(2_000_000)
	purgeMoveGap = core.Tick(4_000_000)
	purgeCut     = core.Tick(8_000_000)
	// purgeLate is the most time one punch in purgeLateOdds takes to land, past a new leader's
	// wait for its lease; the others take up to purgeHop.
	purgeLate     = core.Tick(8_000_000)
	purgeLateOdds = 32
	purgeHop      = core.Tick(2_000)
	// purgeKeepOdds is the odds a file is not unlinked until purgeLate after its creation, so
	// its bytes outlive the late punches sent while it was written.
	purgeKeepOdds = 4
	// purgeStores are the chunk stores, chunk c of inode i on store (i + c) % purgeStores; a file
	// is written in its first purgeChunks chunks, purgeBytes at each chunk's start, and at most
	// purgeFiles are linked at once, unless each waits on an operation whose outcome the run does
	// not know: one that never took effect keeps its file waiting for good.
	purgeStores = 4
	purgeChunks = 6
	purgeBytes  = 2 * core.BlockSize
	purgeFiles  = 6
)

// purgeRun runs a three-replica shard on nodes 0 to 2, whose servers each run the purger and the
// open registry of the group they lead, and purgeStores chunk stores, each a primary that sees a
// punch's incarnation as it lands. The run is the filesystem's daemons, one operation in flight at
// a time against the leader, every purgeGap: it creates files; writes one chunk of a file as a mount
// does, raising alloc_end in a Txn that also checks the file has no purge pending, then the chunk,
// and commits a size the write passed in the next operation on the file, under the same check;
// truncates a file, half the time inside the bytes written at a chunk's start, and unlinks it,
// which leaves an orphan the registry frees to the purge list. It is also the network between the
// purgers and the stores: a punch lands up to purgeHop after it is sent, or until purgeFor one in
// purgeLateOdds up to purgeLate, and its answer reaches its purger at once unless the purger's
// node restarted since. Faults, up to purgeMoveGap apart: the leader's node crashed,
// cut off from the other replicas for purgeCut, or its leadership handed to another replica, so a
// purger loses its term with punches in flight, or a chunk store restarted, forgetting the purger
// terms it saw, the punches in flight to it failed. One file in purgeKeepOdds outlives the late
// punches sent while it was written. Before an unlink, and at the end after purgeQuiet for the
// purges to settle, the invariant: each file reads back every byte written to it that no truncate
// cut; at the end also the purge list is empty, no chunk of an unlinked file has a live block, and
// an operation started once the faults stopped was answered.
type purgeRun struct {
	t     testing.TB
	s     *sim.Scheduler
	rng   *core.Rand
	plant purgePlants
	over  bool
	reps  [3]*purgeRep
	// checks watches the replica comparison.
	checks compareWatch
	stores [purgeStores]*storetest.Rig
	flight []flightPunch
	files  []*purgeFile
	fs     FS
	root   bool
	op     *purgeOp
	next   uint64
	tok    uint64
	opAt   core.Tick
	moveAt core.Tick
	// cut is the replica cut off from the others until healAt, -1 for none.
	cut    int
	healAt core.Tick
	// lost is the first written byte the run saw lost, before the file's unlink.
	lost error
	// punched counts the purge entries seen removed: a run's removal answered, or at the end, the
	// purge list empty, a file unlinked once a write to it committed, whose unlink put one.
	punched int
	// unlinks is the inode each unlink proposed unlinks, by its Txn's token.
	unlinks map[uint64]uint64
	// calls are the run's operations, each forgotten once it stops waiting for the answer.
	calls sim.Calls
	// conform keeps the steps scripts/conform.sh checks, nil for none.
	conform *purgeTrace
	// patience is how long a purger's host waits for a punch's answer before it gives the punch up, 0 for ever
	// (purgerunleft_test.go), and leaves counts them.
	patience core.Tick
	leaves   int
}

// flightPunch is a punch in the network: the replica and boot it came from, when it was sent and when it lands,
// and whether its host gave it up.
type flightPunch struct {
	p         PurgePunch
	rep, gen  int
	since, at core.Tick
	left      bool
}

// purgeFile is a file of the run: its inode and name, the bytes expected at each chunk's start,
// the end of what was written to it since its last truncate, whether it was unlinked, the operation on it whose outcome is not known, and the time before
// which it is not unlinked.
type purgeFile struct {
	ino     uint64
	name    []byte
	exp     [purgeChunks][]byte
	end     uint64
	created bool
	gone    bool
	pend    *purgeOp
	keep    core.Tick
}

type purgeKind uint8

const (
	opRoot purgeKind = iota
	opCreate
	opWrite
	opCommit
	opTruncate
	opUnlink
)

// purgeOp is an operation in flight: its file, the attributes it commits, and for a write the
// chunk and the bytes it writes there once its Txn commits.
type purgeOp struct {
	kind  purgeKind
	f     *purgeFile
	want  Attr
	chunk uint32
	data  []byte
	token uint64
	at    core.Tick
}

func newPurgeRun(t testing.TB, seed uint64, p purgePlants, over bool, clocks runClocks) *purgeRun {
	set := clocks.settings()
	set.PoolBytes = 16 << 20
	r := &purgeRun{t: t, s: sim.New(seed, set), rng: core.NewRand(seed), plant: p, over: over, next: 2, cut: -1, unlinks: map[uint64]uint64{}, fs: FS{Volume: 1, overwriteEntry: over, truncAtChunk: p.truncAtChunk}}
	r.moveAt = purgeMoveAt + core.Tick(r.rng.Below(uint64(purgeMoveGap)))
	for i := range purgeStores {
		r.stores[i] = storetest.NewRig(t, storetest.NewSimDiskOf(seed+uint64(i), 64<<20), storetest.Config())
		r.hand(i)
		r.stores[i].NoModel = true
	}
	for i := range 3 {
		r.reps[i] = &purgeRep{r: r, i: i}
		r.s.AddNode(storageClock, []sim.DiskSpec{{Blocks: 16, Settings: sim.DefaultDiskSettings()}}, r.reps[i].boot)
	}
	return r
}

func (r *purgeRun) run() error {
	settled, asked := false, false
	for r.s.Time() < purgeFor+purgeQuiet {
		if r.s.Time() < purgeFor {
			r.faults()
		} else {
			r.heal()
			if l := r.leader(); !settled && l >= 0 && (r.op == nil || r.s.Time()-r.op.at >= purgeWait) {
				r.abandon()
				for _, f := range r.files {
					r.attr(l, f)
				}
				settled = true
			}
			if settled && !asked {
				r.act()
				asked = r.op != nil
			}
		}
		r.leaveLate()
		r.land()
		if !r.s.Step() {
			break
		}
	}
	if err := cmp.Or(r.lost, r.check()); err != nil {
		return &sim.Violation{Name: invPurged, Err: err}
	}
	if !asked {
		return errors.New("no operation started once the faults stopped")
	}
	if err := r.calls.Unanswered(purgeFor + purgeQuiet/2); err != nil {
		return err
	}
	if err := r.checks.watch(r.reps[0].s, r.reps[1].s, r.reps[2].s); err != nil {
		return &sim.Violation{Name: invCompareAgrees, Err: err}
	}
	if r.punched == 0 {
		return errors.New("no purge entry was removed")
	}
	return r.checks.ran()
}

func (r *purgeRun) faults() {
	now := r.s.Time()
	if r.cut >= 0 && now >= r.healAt {
		r.heal()
	}
	if now >= r.moveAt {
		r.moveAt = now + core.Tick(r.rng.Below(uint64(purgeMoveGap)))
		r.move()
	}
	if r.op != nil && now-r.op.at >= purgeWait {
		r.abandon()
	}
	if r.op == nil && now >= r.opAt {
		r.opAt = now + core.Tick(r.rng.Below(uint64(purgeGap)))
		r.act()
	}
}

// abandon leaves the operation in flight, if any, to what a later read of its file shows.
func (r *purgeRun) abandon() {
	if r.op != nil {
		r.calls.Forget(r.op.token)
		r.op.f.pend, r.op = r.op, nil
	}
}

func (r *purgeRun) leader() int {
	for i, m := range r.reps {
		if m.s != nil && i != r.cut && r.s.Node(uint32(i)).Up() && m.s.Raft().Leader() == uint64(i)+1 {
			return i
		}
	}
	return -1
}

// move restarts a chunk store, or crashes the leader's node, cuts it off from the other replicas
// unless one is, or has it hand its leadership to another replica.
func (r *purgeRun) move() {
	if r.rng.Chance(1, 4) {
		r.restart(int(r.rng.Below(purgeStores)))
		return
	}
	l := r.leader()
	if l < 0 {
		return
	}
	switch r.rng.Below(3) {
	case 0:
		r.s.Reboot(uint32(l))
		return
	case 1:
		if r.cut >= 0 {
			break
		}
		r.cut, r.healAt = l, r.s.Time()+purgeCut
		for j := range uint32(3) {
			if j != uint32(l) {
				r.s.Partition(uint32(l), j, false)
			}
		}
		return
	}
	m, to := r.reps[l], (l+1+int(r.rng.Below(2)))%3
	msg := groupMsg(r.t, dataGroup, raftpb.Message{Type: raftpb.MsgTransferLeader, From: uint64(to) + 1, To: uint64(l) + 1, Term: m.s.Raft().Term()})
	r.s.Node(uint32(l)).Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		m.out.Reset()
		m.s.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: uint32(to)}, Msg: msg}, &m.out)
		return m.finish(ctx, acts)
	})
}

// heal ends the cut, if any.
func (r *purgeRun) heal() {
	if r.cut < 0 {
		return
	}
	for j := range uint32(3) {
		r.s.Heal(uint32(r.cut), j)
	}
	r.cut = -1
}

// restart restarts chunk store i, which forgets the purger terms it saw: the punches in flight to
// it die with their connections, answered as failed to the purgers that sent them.
func (r *purgeRun) restart(i int) {
	r.stores[i].Restart()
	r.hand(i)
	for _, f := range r.files {
		for c := range uint64(purgeChunks) {
			if (f.ino+c)%purgeStores == uint64(i) {
				r.conform.note(f.ino, trace.PurgeFresh, c, 0, 0)
			}
		}
	}
	for j := 0; j < len(r.flight); j++ {
		if f := r.flight[j]; (f.p.Inode+uint64(f.p.Index))%purgeStores == uint64(i) {
			r.flight = slices.Delete(r.flight, j, j+1)
			j--
			r.answer(f, false)
		}
	}
}

// hand gives store i, just opened, the session table its node would fetch.
func (r *purgeRun) hand(i int) {
	r.stores[i].S.SetSessions(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1})
}

// store is the store chunk index of inode ino is on, and chunk its ID there.
func (r *purgeRun) store(ino uint64, index uint32) (*storetest.Rig, core.ChunkID) {
	return r.stores[(ino+uint64(index))%purgeStores], core.ChunkID{Volume: 1, Inode: core.InodeID(ino), Index: index}
}

// send puts punches a purger on replica i sent in the network.
func (r *purgeRun) send(i int, ps []PurgePunch) {
	for _, p := range ps {
		d := core.Tick(r.rng.Below(uint64(purgeHop)))
		if r.s.Time() < purgeFor && r.rng.Chance(1, purgeLateOdds) {
			d = core.Tick(r.rng.Below(uint64(purgeLate)))
		}
		r.flight = append(r.flight, flightPunch{p: p, rep: i, gen: r.reps[i].gen, since: r.s.Time(), at: r.s.Time() + d})
	}
}

// land lands each punch due, answering its purger if its node has not restarted since it sent it.
func (r *purgeRun) land() {
	now := r.s.Time()
	for i := 0; i < len(r.flight); i++ {
		f := r.flight[i]
		if now < f.at {
			continue
		}
		r.flight = slices.Delete(r.flight, i, i+1)
		i--
		if !f.left && r.outdate(f) {
			i = -1
		}
		st, c := r.store(f.p.Inode, f.p.Index)
		id := st.PunchAs(c, f.p.Off, core.ChunkSize-f.p.Off, f.p.Session, f.p.Incarnation)
		st.Settle()
		rp, _ := st.Reply(id)
		r.conform.note(f.p.Inode, trace.PurgeLanded, uint64(f.p.Index)<<32|uint64(f.p.Off), f.p.Incarnation, bit(rp.Err == nil)*f.p.Token)
		r.answer(f, rp.Err == nil)
	}
}

// answer hands punch f's answer to its purger, if its node has not restarted since it sent it.
func (r *purgeRun) answer(f flightPunch, ok bool) {
	m := r.reps[f.rep]
	if !r.s.Node(uint32(f.rep)).Up() || m.gen != f.gen {
		return
	}
	r.s.Node(uint32(f.rep)).Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		m.out.Reset()
		if f.left {
			m.sv.PurgeAgain(dataGroup)
		} else {
			m.sv.Punched(f.p.Token, ok)
		}
		return m.finish(ctx, acts)
	})
}

// get reads key from replica l's state.
func (r *purgeRun) get(l int, key []byte) ([]byte, bool) {
	var sc ScanResult
	if r.reps[l].s.Scan(key, after(key), 1, &sc) != nil || len(sc.KVs) == 0 {
		return nil, false
	}
	return sc.KVs[0].Value, true
}

// attr reads file f's attributes from replica l's state, first settling the operation on it
// whose outcome was not known: one whose attributes it shows took effect.
func (r *purgeRun) attr(l int, f *purgeFile) (Attr, bool) {
	var a Attr
	v, ok := r.get(l, mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: f.ino, Tag: InodeAttr}))
	if ok && DecodeAttr(v, &a) != nil {
		r.t.Fatalf("inode %d's attributes %x", f.ino, v)
	}
	if o := f.pend; o != nil && (ok && (a == o.want || o.kind == opCreate) || !ok && o.kind == opUnlink) {
		r.took(o, false)
	}
	return a, ok
}

// took applies operation o, which took effect, to the run's files; with answered, its Txn's
// answer said so, and a write's chunk is written.
func (r *purgeRun) took(o *purgeOp, answered bool) {
	f := o.f
	f.pend = nil
	switch o.kind {
	case opRoot:
		r.root = true
	case opCreate:
		f.created = true
	case opWrite:
		if !answered {
			return
		}
		st, c := r.store(f.ino, o.chunk)
		id := st.Write(c, 0, o.data, 0)
		st.Settle()
		if rp, ok := st.Reply(id); !ok || rp.Err != nil {
			r.t.Fatalf("a write of inode %d chunk %d answered %+v", f.ino, o.chunk, rp)
		}
		f.exp[o.chunk] = o.data
		end := uint64(o.chunk)*core.ChunkSize + purgeBytes
		r.conform.note(f.ino, trace.PurgeWrote, end, 0, 0)
		f.end = max(f.end, end)
	case opTruncate:
		f.end = 0
		for c := range f.exp {
			if from := int64(o.want.Size) - int64(c)*core.ChunkSize; f.exp[c] != nil && from < purgeBytes {
				clear(f.exp[c][max(from, 0):])
			}
		}
	case opUnlink:
		f.gone = true
	}
}

// act starts the next operation on the leader.
func (r *purgeRun) act() {
	l := r.leader()
	if l < 0 {
		return
	}
	now := int64(r.s.Time())
	o := &purgeOp{f: &purgeFile{}}
	switch live := r.live(); {
	case !r.root:
		o.kind = opRoot
		r.fs.Root(&Attr{Mode: ModeDir | 0o755, Nlink: 2})
		r.fs.Txn.Ops = append(r.fs.Txn.Ops, putRecord(1, 1))
	case len(live) < purgeFiles && r.rng.Chance(1, 4) || !slices.ContainsFunc(live, func(f *purgeFile) bool { return f.pend == nil }):
		f := &purgeFile{ino: r.next, name: fmt.Appendf(nil, "f%d", r.next)}
		if r.rng.Chance(1, purgeKeepOdds) {
			f.keep = r.s.Time() + purgeLate
		}
		r.next++
		r.files = append(r.files, f)
		o.kind, o.f, o.want = opCreate, f, Attr{Mode: ModeFile | 0o644, Nlink: 1, AllocEnd: 1, Mtime: now, Ctime: now}
		if err := r.fs.Create(RootInode, RootInode, f.name, f.ino, &o.want, nil, now); err != nil {
			r.t.Fatal(err)
		}
	default:
		f := live[r.rng.Below(uint64(len(live)))]
		a, ok := r.attr(l, f)
		if !ok || f.gone || f.pend != nil {
			return
		}
		o.f, o.want = f, a
		o.want.Ctime = now
		switch n := r.rng.Below(8); {
		case f.end > a.Size:
			o.want.Mtime = now
			o.kind, o.want.Size = opCommit, f.end
			if err := r.fs.SetAttr(f.ino, &a, &o.want, nil); err != nil {
				r.t.Fatal(err)
			}
			r.fs.Txn.Ops = append(r.fs.Txn.Ops, CheckAbsent(r.purgeKey(f.ino), false))
		case n < 5:
			o.want.Mtime = now
			o.kind, o.chunk = opWrite, uint32(r.rng.Below(purgeChunks))
			o.data = bytes.Repeat([]byte{byte(1 + r.rng.Below(255))}, purgeBytes)
			if !a.Holds(uint64(o.chunk), uint64(o.chunk)) {
				o.want.Raise(uint64(o.chunk), uint64(o.chunk), 1)
			}
			if err := r.fs.SetAttr(f.ino, &a, &o.want, nil); err != nil {
				r.t.Fatal(err)
			}
			r.fs.Txn.Ops = append(r.fs.Txn.Ops, CheckAbsent(r.purgeKey(f.ino), false))
		case n < 7 && a.Size > 0:
			o.want.Mtime = now
			o.kind = opTruncate
			o.want.Size = r.rng.Below(a.Size)
			if s := o.want.Size; s%2 == 0 {
				o.want.Size = min(s, s/core.ChunkSize*core.ChunkSize+s/2%purgeBytes)
			}
			o.want.cut(Chunks(o.want.Size))
			var pending *Purge
			if v, ok := r.get(l, r.purgeKey(f.ino)); ok {
				e, err := DecodePurge(v)
				if err != nil {
					r.t.Fatal(err)
				}
				pending = &e
			}
			if err := r.fs.SetAttr(f.ino, &a, &o.want, pending); err != nil {
				r.t.Fatal(err)
			}
		case n == 7 && r.s.Time() >= f.keep:
			if f.pend == nil && r.lost == nil {
				r.lost = r.written(f)
			}
			o.kind = opUnlink
			o.want.Nlink = 0
			if err := r.fs.Unlink(RootInode, f.name, f.ino, &a, now); err != nil {
				r.t.Fatal(err)
			}
		default:
			return
		}
	}
	r.tok++
	o.token, o.at = r.tok, r.s.Time()
	m := r.reps[l]
	r.s.Node(uint32(l)).Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		m.out.Reset()
		if err := m.s.Txn(ctx, &r.fs.Txn, o.token, &m.out); err == nil {
			r.op = o
			r.calls.Open(o.token, "operation", o.at)
			if o.kind == opUnlink {
				r.unlinks[o.token] = o.f.ino
			}
		}
		return m.finish(ctx, acts)
	})
}

// written reports the first byte written to file f, whose outcome the run knows, that its chunks
// do not hold: checked before its unlink, as most files do not live to the run's end.
func (r *purgeRun) written(f *purgeFile) error {
	for c, want := range f.exp {
		if want == nil {
			continue
		}
		st, id := r.store(f.ino, uint32(c))
		got, _, err := st.ReadNow(chunkstore.Request{Chunk: id, Len: purgeBytes})
		if err != nil {
			return fmt.Errorf("a read of inode %d chunk %d: %w", f.ino, c, err)
		}
		for b, w := range want {
			if w != 0 && got[b] != w {
				return fmt.Errorf("inode %d chunk %d, before its unlink: byte %d is %#x, want %#x", f.ino, c, b, got[b], w)
			}
		}
	}
	return nil
}

// live is the files created and not unlinked, as far as the run knows.
func (r *purgeRun) live() []*purgeFile {
	var fs []*purgeFile
	for _, f := range r.files {
		if f.created && !f.gone {
			fs = append(fs, f)
		}
	}
	return fs
}

func (r *purgeRun) purgeKey(ino uint64) []byte {
	return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino})
}

// answered takes the answer to the run's operation in flight, from replica m, whose registry
// looks at the file of any answer to an unlink, as its server does at any answer to an unlink it
// serves, even one the run stopped waiting for.
func (r *purgeRun) answered(m *purgeRep, a *Answer) {
	if ino, ok := r.unlinks[a.Token]; ok {
		m.sv.reg.look(inodeAt{dataGroup, 1, ino})
	}
	o := r.op
	if o == nil || a.Token != o.token {
		return
	}
	r.calls.Answer(o.token)
	r.op = nil
	switch {
	case a.Err != nil:
		o.f.pend = o
	case a.Result.FailedCheck < 0 || o.kind == opRoot:
		r.took(o, true)
	}
}

// check is the run's invariant, once its purges settled.
func (r *purgeRun) check() error {
	l := r.leader()
	if l < 0 {
		return errors.New("no leader at the end")
	}
	var sc ScanResult
	lo := mustKey(&Key{Space: SpaceFS, Volume: 1, Tag: SlotPurge})
	if err := r.reps[l].s.Scan(lo, mustKey(&Key{Space: SpaceFS, Volume: 1, Tag: SlotPurge + 1}), 1<<20, &sc); err != nil {
		return err
	}
	if len(sc.KVs) != 0 {
		return fmt.Errorf("%d purge entries are left, the first %x", len(sc.KVs), sc.KVs[0].Key)
	}
	for _, f := range r.files {
		if !f.created {
			continue
		}
		a, ok := r.attr(l, f)
		linked := ok && a.Nlink > 0
		if !linked && slices.ContainsFunc(f.exp[:], func(b []byte) bool { return b != nil }) {
			r.punched++
		}
		for c := range uint32(purgeChunks) {
			st, id := r.store(f.ino, c)
			if !linked {
				if exts := st.S.Index().Extents(nil, storetest.PoolID, id, 0); len(exts) != 0 {
					return fmt.Errorf("chunk %d of deleted inode %d holds %d extents", c, f.ino, len(exts))
				}
				continue
			}
			got, _, err := st.ReadNow(chunkstore.Request{Chunk: id, Len: purgeBytes})
			if err != nil {
				return fmt.Errorf("a read of inode %d chunk %d: %w", f.ino, c, err)
			}
			want := f.exp[c]
			if want == nil {
				want = make([]byte, purgeBytes)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("inode %d chunk %d: %v", f.ino, c, storetest.Diff(got, want))
			}
		}
	}
	return nil
}

// purgeRep is a replica's node: its shard, its server, its node-pair leases, the rounds its disk
// made durable, which a restart replays, and its boots.
type purgeRep struct {
	r       *purgeRun
	i, gen  int
	loop    core.NodeID
	s       *Shard
	sv      *Server
	pair    *leasetest.Pair
	out     Output
	recs    [][]byte
	flight  []byte
	punches []PurgePunch
}

func (m *purgeRep) boot(n *sim.Node) {
	st := bootStorage(m.r.t, raftpb.ConfState{Voters: []uint64{1, 2, 3}})
	for _, rec := range m.recs {
		if err := st.Replay(disklog.BlobRaftState, append([]byte{1}, rec...)); err != nil {
			m.r.t.Fatal(err)
		}
	}
	rng := n.Fork()
	m.gen++
	m.flight, m.sv = nil, NewServer()
	m.sv.SetTrace(m.r.conform.on(uint32(m.i)))
	m.sv.pplant, m.sv.reg.fs.overwriteEntry, m.sv.window, m.sv.every = m.r.plant, m.r.over, 2, 2
	m.loop = n.Start(sim.MachineFunc(m.onEvent), n.Disk(0))
	n.Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		h, g := lease.NewHolder(lease.DefaultConfig), lease.NewGrantor(lease.DefaultConfig, rng.Uint64(), lease.Time{})
		cfg := Config{Raft: raftshard.Config{Group: dataGroup, ID: uint64(m.i) + 1, Storage: st, Seed: rng.Uint64(), Timer: 1, Holder: h, Grantor: g},
			Tree: lsm.Config{MaxPiece: 64 << 10}, CheckEvery: runCheckEvery}
		var peers []core.NodeID
		for j := range 3 {
			cfg.Raft.Peers = append(cfg.Raft.Peers, raftshard.Peer{ID: uint64(j) + 1, Node: core.NodeID{Node: uint32(j)}})
			if j != m.i {
				peers = append(peers, core.NodeID{Node: uint32(j)})
			}
		}
		m.pair = leasetest.New(h, g, peers, rng)
		var err error
		if m.s, err = NewShard(cfg); err != nil {
			m.r.t.Fatal(err)
		}
		m.s.SetTrace(m.r.conform.on(uint32(m.i)))
		m.out.Reset()
		m.s.Start(ctx, &m.out)
		return m.finish(ctx, acts)
	})
}

func (m *purgeRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	acts, isLease := m.pair.OnEvent(ctx, ev, acts)
	switch {
	case isLease:
		return acts
	case ev.Kind == core.EvDiskDone:
		if ev.Err != core.DiskOK {
			panic(ev.Err)
		}
		m.recs, m.flight = append(m.recs, m.flight), nil
		m.s.Durable(ctx, uint64(ev.IO), &m.out)
	default:
		if ev.Kind == core.EvTimer {
			acts = m.pair.Tick(ctx, acts)
		}
		m.s.OnEvent(ctx, ev, &m.out)
	}
	return m.finish(ctx, acts)
}

// finish takes the answers, the server's and the run's, answers the server's ask for a session
// table with one that names no session, then proposes the frees and the purger's Txns, sending
// its punches, and takes the answers again.
func (m *purgeRep) finish(ctx *core.Context, acts []core.Action) []core.Action {
	acts = m.answers(ctx, acts)
	if ask := m.sv.FetchSessions(); ask != 0 {
		m.sv.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1}, ask)
	}
	acts = m.sv.Free(ctx, m.s, &m.out, acts)
	acts, m.punches = m.sv.Purge(ctx, m.s, &m.out, acts, m.punches[:0])
	m.r.send(m.i, m.punches)
	acts = m.answers(ctx, acts)
	acts = append(acts, m.out.Raft.Actions...)
	if f := m.out.Raft.Flush; f != 0 {
		m.flight = raftshard.AppendRound(nil, &m.out.Raft.Round)
		acts = append(acts, core.Action{Kind: core.ActDiskFsync, IO: core.IOID(f)})
	}
	return acts
}

func (m *purgeRep) answers(ctx *core.Context, acts []core.Action) []core.Action {
	for i := range m.out.Answers {
		if a := &m.out.Answers[i]; a.Token&ServerToken == 0 {
			m.r.answered(m, a)
		} else if slices.ContainsFunc(m.sv.pending, func(t purgeTxn) bool { return t.token == a.Token && !t.progress }) &&
			a.Err == nil && a.Result.FailedCheck < 0 {
			m.r.punched++
		}
	}
	acts = m.sv.Reply(ctx, m.out.Answers, acts)
	m.out.Answers = m.out.Answers[:0]
	return acts
}

// The purger frees every chunk of every file unlinked, and of every byte truncated, with the
// leader crashed or handing its leadership over while its punches are in flight, some of which
// land after its term ended, and files written again where an earlier purge ran.
func TestOnceAPurgeSettlesNoChunkOfADeletedInodeRemains(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		if err := newPurgeRun(t, seed, purgePlants{}, false, slewedClocks).run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A file written, then unlinked, whose purge entry the purger removed in a Txn whose answer never
// reached the run (its leader rebooted between the commit and the answer, #95), leaves no entry,
// no inode and no extent: the run counts that entry removed, though no removal was answered.
func TestThePurgeRunCountsARemovalWhoseAnswerWasLost(t *testing.T) {
	r := newPurgeRun(t, 1, purgePlants{}, false, steadyClocks)
	for r.leader() < 0 && r.s.Step() {
	}
	r.files = append(r.files, &purgeFile{ino: r.next, created: true, gone: true, exp: [purgeChunks][]byte{bytes.Repeat([]byte{7}, purgeBytes)}})
	if err := r.check(); err != nil {
		t.Fatal(err)
	}
	if r.punched == 0 {
		t.Fatal("the run counts no purge entry removed, though the unlinked file's entry and chunks are gone")
	}
}

// A new purge range that replaces the pending one (seed 1) leaves a truncated file's chunks past
// the alloc_end its unlink read. Progress recorded while the punches before it are in flight (seed
// 10) leaves the chunk of one that a newer term fenced, which its successor resumed past. A run
// removed without its checks (seed 4), as a blind Delete repeated after an election is, removes an
// entry added inside it. A first punch that leaves the rest of its partial block (seed 2), or a
// truncate's range from the next chunk (seed 1), leaves a byte the truncate cut. Punches that carry
// no term, which the run catches about once in 250 seeds, have TestAPurgersPunchCarriesItsTerm.
func TestPlantedPurgerBugsLeaveChunksOrLoseBytes(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    purgePlants
		over bool
		seed uint64
		n    int
		lost string
	}{
		{purgePlants{}, true, 1, seeds.For(82, 99), "of deleted inode"},
		{purgePlants{progressBeforePunch: true}, false, 10, seeds.For(9, 99), "of deleted inode"},
		{purgePlants{uncheckedRemoval: true}, false, 4, seeds.For(20, 99), "of deleted inode"},
		{purgePlants{skipPartialBlock: true}, false, 2, seeds.For(78, 99), "want 0x0"},
		{purgePlants{truncAtChunk: true}, false, 1, seeds.For(72, 99), "want 0x0"},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			var v *sim.Violation
			err := newPurgeRun(t, seed, c.p, c.over, slewedClocks).run()
			return errors.As(err, &v) && v.Name == invPurged && strings.Contains(err.Error(), c.lost), err
		}) {
			t.Errorf("plant %+v, overwrite %v: the scan from seed %d lost no %q", c.p, c.over, c.seed, c.lost)
		}
	}
}

// A leader cut off from its group still leads in its own view once its lease lapsed, while a
// newer term's purger may run: its purger sends no more punches, so a newer term reads the list
// only after every punch of the older one left. Planted (noLease), it sends the entry's next
// punch (the purge model's neg-purger-no-lease).
func TestAPurgerSendsNoPunchOnceItsLeaseLapsed(t *testing.T) {
	for _, plant := range []bool{false, true} {
		c := newGroup(t, 3, false)
		c.renewLeases()
		l := c.elect()
		c.heartbeat()
		key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
		c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(key, AppendPurge(nil, Purge{Start: 0, End: 2}))}}, 1)
		c.settle()
		sv := NewServer()
		sv.window, sv.pplant.noLease = 1, plant
		ctx := c.ctx(l)
		var out Output
		ps := purgeHeld(&ctx, sv, c.n[l].s, &out)
		if len(ps) != 1 || ps[0].Index != 0 {
			t.Fatalf("plant %v: the purger under its lease sent %+v", plant, ps)
		}
		c.cut[l] = true
		for range 2 * lease.DefaultConfig.Lease / raftshard.TickInterval {
			c.tick()
		}
		ctx = c.ctx(l)
		if c.n[l].s.Raft().Leader() != uint64(l)+1 || c.n[l].s.Raft().LeaseRead(&ctx) {
			t.Fatal("the cut-off leader does not lead without its lease")
		}
		sv.Punched(ps[0].Token, true)
		if _, ps = sv.Purge(&ctx, c.n[l].s, &out, nil, nil); (len(ps) != 0) != plant {
			t.Fatalf("plant %v: the purger past its lease sent %+v", plant, ps)
		}
	}
}

// A purge entry that does not decode, which FS never writes, is passed over, counted and kept:
// the entries after it in its slot are still purged and removed.
func TestAPurgerPassesOverAnEntryThatDoesNotDecode(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	key := func(ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | ino})
	}
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(key(3), []byte("x")), Put(key(4), AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 1)
	c.settle()
	sv := NewServer()
	var ps []PurgePunch
	c.call(l, func(ctx *core.Context, out *Output) { ps = purgeHeld(ctx, sv, c.n[l].s, out) })
	if len(ps) != 1 || ps[0].Inode != 1<<SeqBits|4 || sv.BadPurges != 1 {
		t.Fatalf("the purger sent %+v, counted %d bad entries", ps, sv.BadPurges)
	}
	c.call(l, func(ctx *core.Context, out *Output) {
		sv.Punched(ps[0].Token, true)
		sv.Purge(ctx, c.n[l].s, out, nil, nil)
	})
	c.settle()
	var sc ScanResult
	if err := c.n[l].s.Scan(key(0), key(9), 9, &sc); err != nil || len(sc.KVs) != 1 || !bytes.Equal(sc.KVs[0].Key, key(3)) {
		t.Fatalf("the purge list holds %+v, %v", sc.KVs, err)
	}
}

// PurgerState says whether a group's purger runs, how many entries it last read are pending, and how
// long it has gone without finishing or recording one while some are: a file's entry whose drain
// no mount answers stays pending and its stall grows, and removing it ends both.
func TestAPurgersStateCountsPendingEntriesAndTheTimeSinceItMoved(t *testing.T) {
	o := newOwner(t, regPlants{})
	state := func() (running bool, pending uint32, stalled core.Tick) {
		o.step(func(ctx *core.Context, out *Output) {
			running, pending, stalled = o.sv.PurgerState(ctx, o.c.n[o.l].s.group)
		})
		return
	}
	if running, _, _ := state(); running {
		t.Fatal("a purger runs before the leader's first Purge call")
	}
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v with no entry", ps)
	}
	if running, pending, stalled := state(); !running || pending != 0 || stalled != 0 {
		t.Fatalf("an idle purger is running %v with %d pending, stalled %d", running, pending, stalled)
	}
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v before the drain", ps)
	}
	o.later(PurgeIdle)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v before the drain", ps)
	}
	o.later(RecallTimeout / 2)
	o.purge()
	running, pending, stalled := state()
	if !running || pending != 1 || stalled < RecallTimeout/2 {
		t.Fatalf("with its entry undrained for %d, the purger is running %v with %d pending, stalled %d", RecallTimeout/2, running, pending, stalled)
	}
	o.sv.wake(o.c.n[o.l].s.group)
	o.purge()
	if _, pending, _ := state(); pending != 1 {
		t.Fatalf("a woken purger that read the lists again from their start counts %d pending, want its one entry once", pending)
	}
	o.reg(RegDrained, 1)
	ps := o.purge()
	if len(ps) != 1 {
		t.Fatalf("the purger sent %+v once drained", ps)
	}
	o.sv.Punched(ps[0].Token, true)
	o.step(func(ctx *core.Context, out *Output) { o.sv.Purge(ctx, o.c.n[o.l].s, out, nil, nil) })
	if running, pending, stalled := state(); !running || pending != 0 || stalled != 0 {
		t.Fatalf("after its entry was removed, the purger is running %v with %d pending, stalled %d", running, pending, stalled)
	}
}

func TestADroppedAnswerFailsThePurgeRun(t *testing.T) {
	r := newPurgeRun(t, 1, purgePlants{}, false, slewedClocks)
	r.calls.Drop = 5
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("a run with an answer dropped: %v", err)
	}
}
