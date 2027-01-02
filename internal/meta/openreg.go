package meta

import (
	"bytes"
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
	"go.etcd.io/raft/v3"
)

// The open registry is the inode owner's of docs/design/metastore-keys.md's "Inode owner" and models/purge's
// Open, Close, FreeOrphan, FenceAck, OwnerFailover, Reregister and EndGrace: a Server keeps it for
// the groups whose leader it serves.

// ErrFenced answers an open from a session the owner's session table shows not live: no open is
// registered, so the mount must not hand out a handle.
var ErrFenced = errors.New("meta: the session is fenced")

// ErrGrace answers an open a new owner holds in its grace period, which the router sends again.
var ErrGrace = errors.New("meta: the owner is in its grace period")

// inodeAt names an inode of a volume in a group.
type inodeAt struct {
	group  uint64
	volume uint32
	inode  uint64
}

// opener is a mount that has a file open.
type opener struct {
	session uint64
	mount   uint32
}

// openKey is a mount's open of an inode.
type openKey struct {
	at  inodeAt
	who opener
}

// openRow is an open, and the version of the first table that showed its session not live, which
// its fence is at or below, or 0.
type openRow struct {
	openKey
	fenced uint64
}

// registry is who has each file open: a row per inode and mount, in no order, each row's index by
// its key and the rows of each inode and of each group; the orphans to look at once their last
// opener left, and the set of them and of those whose free is in flight, which a look skips; the
// free Txns proposed, by token; the groups of the DropVolume Txns proposed, by token; the newest
// session table;
// the groups this replica owns, the asks for a table they and the drains made, the drains' ask not
// yet answered, the sessions to evict, and the newest evictions asked, for the node's facts.
type registry struct {
	rows    []openRow
	index   map[openKey]int
	opens   map[inodeAt]int
	groups  map[uint64]int
	frees   []inodeAt
	listed  map[inodeAt]struct{}
	spare   []inodeAt
	freeing map[uint64]inodeAt
	drops   map[uint64]uint64
	sess    chunkstore.SessionTable
	known   bool
	owners  []ownership
	asks    uint64
	fetch   uint64
	evicts  []uint64
	asked   []EvictAsk
	drains  []drain
	// lastDrain is the id of the last drain begun.
	lastDrain uint64
	fs        FS
	key       []byte
	scan      ScanResult
	plant     regPlants
	trace     tracer
}

// ownership is this replica's ownership of a group's inodes: the term it leads in, whether its
// grace period runs, the session table ask whose answer lists the sessions it waits on, 0 once
// taken, those sessions, the version of the table it took them from, which fenced the sessions
// not live in it, those whose re-registration ended before it took them, how long its grace
// period has run since, and when it last asked them to re-register;
// the clocks of its last pass; whether its scan of the orphan list runs, the key the scan's next
// step starts at, and the Now of the pass that took the last step, as a pass delivers many events
// at one Now and takes one step.
type ownership struct {
	group, term uint64
	grace       bool
	ask         uint64
	wait        []waiting
	fenced      uint64
	early       []uint64
	ran         waited
	asked       core.Tick
	last        waited
	scanning    bool
	from        []byte
	stepped     core.Tick
	swept       uint64
	// settled is set once an entry of the term applied, floor the group's floor as applied since,
	// logging one proposed under floorToken, and raise that a message asks for one; behind is the
	// table the leader waits for, and fetched when it last asked for one.
	settled, raise             bool
	floor, logging, floorToken uint64
	behind                     Behind
	fetched                    core.Tick
}

// waiting is a session a new owner waits on to re-register: its ID, its node, the version of
// the first table that showed it not live, or 0, and how long the owner has waited since it took the
// group or last asked to evict it.
type waiting struct {
	id     uint64
	node   uint32
	fenced uint64
	waited waited
}

// drain is the purger's ask, through the owner of term, that every mount that had a file open
// when it began take the attributes of the file's pending purge entry, and answer once each chunk
// write it sent under older ones returned: the entry, the mounts not yet answered, when it began
// and when the owner last asked them. id tells it from the owner's other drains, whose late answers
// count for nothing here, and mark is the highest a mount answered. ctime is the file's as it began.
type drain struct {
	id    uint64
	ctime int64
	mark  uint64
	at    inodeAt
	entry Purge
	term  uint64
	wait  []awaited
	since core.Tick
	asked core.Tick
}

// awaited is a mount a drain waits on, whether the owner has asked it, how long it has waited since
// it first did or saw it fenced, last heard of the mount or asked to evict it, and whether what it heard was that a disk has yet to answer it, for chunk.
type awaited struct {
	opener
	asked    bool
	waited   waited
	flushing bool
	chunk    uint32
}

// waited is how long an owner has waited under its leader lease, on CLOCK_BOOTTIME and on
// CLOCK_MONOTONIC_RAW. Only time under the lease counts, the lease a re-registration or a drain
// answer is served under: an owner stopped past it (SIGSTOP, a VM pause) may have a successor that
// holds the answers, and one with none was asking nobody meanwhile (#127). Nor does time in which its
// loop holds back the mount's connection, as the answer waits there unread (#529).
type waited struct{ now, raw core.Tick }

// past reports whether d ran on both clocks, as a wait that lets another node's session go counts
// on the slower one.
func (w waited) past(d core.Tick) bool { return w.now >= d && w.raw >= d }

func (w *waited) add(d waited) { w.now, w.raw = w.now+d.now, w.raw+d.raw }

// ReclaimGap is how often a new owner asks the sessions it waits on to re-register, and how often
// an owner asks the mounts a drain waits on.
const ReclaimGap = core.Tick(100_000)

// RecallTimeout is recall_timeout: how long an owner waits on a mount that leaves a drain
// without a word before it asks to evict the mount's session, which is fenced once its lease runs out.
const RecallTimeout = core.Tick(30_000_000)

// regPlants are bugs a test plants: an orphan freed while open, as an unlink freeing an open file
// at once; a fenced session's opens closed once its fence commits rather than once it is
// acknowledged; a grace period that ends on time alone; a new owner that takes new opens in its
// grace period; and one that frees orphans in it.
type regPlants struct {
	unlinkOpen, releaseOnCommit, graceByTime, openInGrace, orphanInGrace bool
	drainInGrace, anyDrainAnswer                                         bool
	// forgetsWaiter has the owner stop waiting for a mount that still has the file open
	// (neg-drain-forgets-waiter).
	forgetsWaiter bool
	// reclaimAnyTerm and reclaimNewerTerm are the protocol fuzzer's: a re-registration's end counts
	// in the grace period whatever term it names, or if it names one above the owner's.
	reclaimAnyTerm, reclaimNewerTerm bool
	// wordAnswers takes a mount's word that its drain goes on for the drain's answer
	// (neg-word-answers), and wordForAll restarts the count of every mount the drain waits on
	// (neg-word-for-all).
	wordAnswers, wordForAll bool
	// heldCounts counts the time an owner holds a mount's connection back as the mount's silence
	// (neg-held-counts).
	heldCounts bool
	// anyInc takes an open, a release or a word of a mount's start that another followed for the
	// newer one's (neg-close-late).
	anyInc bool
	// createUnlinked says a CREATE's open is registered though the file has no link
	// (neg-create-open-unlinked), createReplayed registers it again for a copy that the replay record answers
	// (neg-create-open-copy), and createUnchecked for a sender fenced since (neg-create-open-late).
	createUnlinked, createReplayed, createUnchecked bool
}

func newRegistry() registry {
	return registry{index: map[openKey]int{}, opens: map[inodeAt]int{}, groups: map[uint64]int{}, listed: map[inodeAt]struct{}{}, freeing: map[uint64]inodeAt{}, drops: map[uint64]uint64{}}
}

// open reports whether any mount has at open.
func (g *registry) open(at inodeAt) bool { return g.opens[at] > 0 }

func (g *registry) insert(r openRow) {
	g.index[r.openKey] = len(g.rows)
	g.rows = append(g.rows, r)
	g.opens[r.at]++
	g.groups[r.at.group]++
}

// remove deletes row i, moving the last row into its place.
func (g *registry) remove(i int) {
	k := g.rows[i].openKey
	last := len(g.rows) - 1
	g.rows[i] = g.rows[last]
	g.index[g.rows[i].openKey] = i
	g.rows = g.rows[:last]
	delete(g.index, k)
	g.closed(k.at)
}

// closed counts one fewer open of at.
func (g *registry) closed(at inodeAt) {
	if g.opens[at]--; g.opens[at] <= 0 {
		delete(g.opens, at)
	}
	if g.groups[at.group]--; g.groups[at.group] <= 0 {
		delete(g.groups, at.group)
	}
}

// retain keeps the rows keep reports true for and closes the others, looking at an inode it
// leaves no open of when look is set.
func (g *registry) retain(keep func(*openRow) bool, look bool) {
	j := 0
	for _, r := range g.rows {
		if !keep(&r) {
			delete(g.index, r.openKey)
			g.closed(r.at)
			if look && !g.open(r.at) {
				g.look(r.at)
			}
			continue
		}
		g.rows[j] = r
		g.index[r.openKey] = j
		j++
	}
	g.rows = g.rows[:j]
}

// holds reports whether session id may register an open: before any table, while live, and for
// an ID the table has not handed out.
func (g *registry) holds(id uint64) bool {
	_, live := slices.BinarySearch(g.sess.Live, id)
	return !g.known || live || id >= g.sess.Next
}

func (g *registry) look(at inodeAt) {
	if _, ok := g.listed[at]; !ok {
		g.listed[at] = struct{}{}
		g.frees = append(g.frees, at)
	}
}

// own returns s's ownership of its group while s leads it, unless a restore has yet to load it, and nil otherwise. A replica that does
// not lead drops the group's opens, which the next leader serves; one that starts to lead in a
// term drops those of an older one, asks for a session table, and starts its grace period.
func (g *registry) own(s *Shard) *ownership {
	i := slices.IndexFunc(g.owners, func(o ownership) bool { return o.group == s.group })
	leads, term := s.raft.Leader() == s.id && !s.closed, s.raft.Term()
	if i >= 0 && leads && g.owners[i].term == term {
		return &g.owners[i]
	}
	if g.groups[s.group] > 0 {
		g.retain(func(r *openRow) bool { return r.at.group != s.group }, false)
	}
	if !leads {
		if i >= 0 {
			g.owners = slices.Delete(g.owners, i, i+1)
		}
		return nil
	}
	if i < 0 {
		i = len(g.owners)
		g.owners = append(g.owners, ownership{})
	}
	g.asks++
	g.owners[i] = ownership{group: s.group, term: term, grace: true, ask: g.asks, wait: g.owners[i].wait[:0], early: g.owners[i].early[:0],
		scanning: g.plant.orphanInGrace, from: g.owners[i].from[:0]}
	g.trace.note(0, trace.PurgeOwns, term, 0, 0)
	return &g.owners[i]
}

// reclaimed counts session id's re-registration with o as ended.
func (o *ownership) reclaimed(id uint64) {
	if o.ask != 0 {
		o.early = append(o.early, id)
		return
	}
	o.wait = slices.DeleteFunc(o.wait, func(w waiting) bool { return w.id == id })
}

// list takes the sessions o waits on from t, a table read after o's ask: its live sessions, and
// until t's version is acknowledged, those it shows fenced.
func (o *ownership) list(t *chunkstore.SessionTable) {
	o.fenced = t.Version
	for i, id := range t.Live {
		if !slices.Contains(o.early, id) {
			o.wait = append(o.wait, waiting{id: id, node: t.Nodes[i]})
		}
	}
	o.ask, o.early = 0, o.early[:0]
}

// progress runs o's grace period: it ends once every session o waits on has re-registered or
// left the table, when the scan of the orphan list starts; until then o asks each to re-register every
// ReclaimGap, and asks the control plane to evict those still waited on for lease, again each
// lease, as an ask that reached a voter not leading is dropped. ran is the time under its leader
// lease since its last pass, held whether it holds the lease now, and unread whether its loop holds
// back the connection of a node's mount.
func (g *registry) progress(ctx *core.Context, o *ownership, held bool, ran waited, lease core.Tick, unread func(uint32) bool, acts []core.Action) []core.Action {
	if !o.grace || o.ask != 0 {
		return acts
	}
	o.ran.add(ran)
	if (len(o.wait) == 0 && g.sess.Acked >= o.fenced || g.plant.graceByTime && o.ran.now >= 2*ReclaimGap) && held {
		o.grace, o.scanning, o.from = false, true, o.from[:0]
		g.trace.note(0, trace.PurgeGraceEnds, o.term, 0, 0)
		return acts
	}
	for i := range o.wait {
		w := &o.wait[i]
		if unread(w.node) {
			continue
		}
		if w.waited.add(ran); w.waited.past(lease) {
			w.waited = waited{}
			g.evict(EvictAsk{Session: w.id, Group: o.group, At: ctx.Now})
		}
	}
	if o.asked != 0 && ctx.Now-o.asked < ReclaimGap {
		return acts
	}
	o.asked = ctx.Now
	for _, w := range o.wait {
		a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: w.node}}
		if EncodeReclaim(ctx.Pool, o.group, w.id, o.term, &a.Msg) == nil {
			acts = append(acts, a)
		}
	}
	return acts
}

// scanStep takes the next step of o's scan of the orphans s's state lists: one Scan, at most
// MaxScanBytes of keys and values, so a loop pass reads no more of a large group than a client's
// Scan does.
// ponytail: reads every key of the group to find its orphans; seek from slot to slot if a scan
// takes too many events.
func (g *registry) scanStep(s *Shard, o *ownership) {
	if s.Scan(o.from, nil, MaxScanBytes, &g.scan) != nil {
		o.scanning = false
		return
	}
	var k Key
	for _, kv := range g.scan.KVs {
		if DecodeKey(kv.Key, &k) == nil && k.Space == SpaceFS && k.Tag == SlotOrphan {
			g.look(inodeAt{s.group, k.Volume, k.ID})
		}
	}
	if !g.scan.More || len(g.scan.KVs) == 0 {
		o.scanning = false
		return
	}
	o.from = append(append(o.from[:0], g.scan.KVs[len(g.scan.KVs)-1].Key...), 0)
}

// drained reports whether the purger may run e, at's pending purge entry, on s: at once when
// the file is gone or no mount has it open, and otherwise once every mount that had it open when
// its drain began answered, or left the registry, by its last close or as its session's fence was acknowledged. A
// replica that does not own the group, or owns it in its grace period, cannot tell who has the
// file open. A drain begins anew for another entry or term, and ends when it reports true, with the
// highest mark a mount answered: a settle spares the bytes below it.
func (g *registry) drained(s *Shard, at inodeAt, e Purge) (mark uint64, done bool) {
	g.key, _ = AppendKey(g.key[:0], &Key{Space: SpaceFS, Volume: at.volume, Inode: at.inode, Tag: InodeAttr})
	i := slices.IndexFunc(g.drains, func(d drain) bool { return d.at == at })
	v, ok := g.get(s)
	o := g.own(s)
	if ok && (o == nil || o.grace && !g.plant.drainInGrace) {
		return 0, false
	}
	if !ok || !g.open(at) {
		if i >= 0 {
			g.drains = slices.Delete(g.drains, i, i+1)
		}
		return 0, true
	}
	if i < 0 || g.drains[i].entry != e || g.drains[i].term != o.term {
		var a Attr
		if DecodeAttr(v, &a) != nil {
			return 0, false
		}
		if i < 0 {
			i = len(g.drains)
			g.drains = append(g.drains, drain{})
		}
		d := &g.drains[i]
		g.lastDrain++
		*d = drain{id: g.lastDrain, ctime: a.Ctime, at: at, entry: e, term: o.term, wait: d.wait[:0]}
		for _, r := range g.rows {
			if r.at == at {
				d.wait = append(d.wait, awaited{opener: r.who})
			}
		}
		g.trace.note(at.inode, trace.PurgeDrain, d.id, uint64(len(d.wait)), 0)
	}
	d := &g.drains[i]
	d.wait = slices.DeleteFunc(d.wait, func(w awaited) bool {
		_, ok := g.index[openKey{at, w.opener}]
		return !ok || g.plant.forgetsWaiter
	})
	if len(d.wait) > 0 {
		return 0, false
	}
	mark = d.mark
	g.drains = slices.Delete(g.drains, i, i+1)
	return mark, true
}

// drainAsks asks, for the drains of o's group, each mount not yet answered to drain the file
// every ReclaimGap, to loop 0 of its session's node, and asks the control plane to evict a session
// not heard of for recall, again each recall, as for an unanswered recall; ran and unread are as for
// progress. A mount whose session the table does not list yet, and has not fenced, is asked once a
// newer table lists it, and its silence counts from then: the drain asks for one, as a grace period does. An older table
// of the same version may take a listed session back, and the count then stands still too. A drain of another term is
// dropped.
func (g *registry) drainAsks(now core.Tick, o *ownership, ran waited, recall core.Tick, unread func(uint32) bool, acts []core.Action, pool core.BufPool) []core.Action {
	g.drains = slices.DeleteFunc(g.drains, func(d drain) bool { return d.at.group == o.group && d.term != o.term })
	for i := range g.drains {
		d := &g.drains[i]
		if d.at.group != o.group {
			continue
		}
		if d.since == 0 {
			d.since = now
		}
		for j := range d.wait {
			w := &d.wait[j]
			live := slices.Index(g.sess.Live, w.session)
			if g.holds(w.session) && (!w.asked || live < 0) || live >= 0 && unread(g.sess.Nodes[live]) {
				continue
			}
			if w.waited.add(ran); w.waited.past(recall) {
				w.waited, w.flushing = waited{}, false
				g.evict(EvictAsk{Session: w.session, Group: o.group, Volume: d.at.volume, Inode: d.at.inode, At: now})
			}
		}
		if d.asked != 0 && now-d.asked < ReclaimGap {
			continue
		}
		d.asked = now
		for i := range d.wait {
			w := &d.wait[i]
			j := slices.Index(g.sess.Live, w.session)
			if j < 0 {
				if g.fetch == 0 && g.holds(w.session) {
					g.asks++
					g.fetch = g.asks
				}
				continue
			}
			a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: g.sess.Nodes[j]}}
			if EncodeDrain(pool, d.at.group, w.session, &DrainAsk{Term: d.term, ID: d.id, Volume: d.at.volume, Inode: d.at.inode, Cuts: !d.entry.Settles, Ctime: d.ctime}, &a.Msg) == nil {
				acts, w.asked = append(acts, a), true
			}
		}
	}
	return acts
}

// drainHeard takes who's answer to d, or its word that a disk has yet to answer it: no answer, and
// no silence the owner evicts it for.
func (g *registry) drainHeard(d *drain, who opener, rd *Read) {
	for i := range d.wait {
		w := &d.wait[i]
		switch {
		case w.opener == who && (rd.Reg == RegDrained || g.plant.wordAnswers):
			d.mark = max(d.mark, rd.Mark)
			d.wait = slices.Delete(d.wait, i, i+1)
			g.trace.note(d.at.inode, trace.PurgeCounted, rd.Session, rd.Drain, rd.Mark)
			return
		case w.opener == who:
			w.waited, w.flushing, w.chunk = waited{}, true, rd.Chunk
		case g.plant.wordForAll:
			w.waited = waited{}
		}
	}
}

// register serves rd, an open, a release or a re-registration of the file whose attributes Start
// names, to which kvs, from the leader's state, answer, at o, s's ownership of group, nil when s
// does not lead it. An open from a session that may not register is refused ErrFenced, as is anything
// from a start of a mount that another followed, and an open in o's grace period ErrGrace; otherwise it registers its mount while the file has a link. A
// re-registration registers it whatever the links, and a release deregisters it, leaving an
// orphan no mount has open to be freed. The end of a session's re-registration counts it as
// re-registered in o's grace period, if it is the one of rd's term.
func (g *registry) register(group uint64, rd *Read, kvs []KV, o *ownership) error {
	if rd.Reg != RegRelease && !g.holds(rd.Session) || g.sess.Older(rd.Session, rd.Inc) && !g.plant.anyInc {
		return ErrFenced
	}
	if rd.Reg == RegReclaimed {
		counts := o != nil && o.grace && (o.term == rd.Term || g.plant.reclaimAnyTerm || g.plant.reclaimNewerTerm && rd.Term > o.term)
		if counts {
			o.reclaimed(rd.Session)
		}
		g.trace.note(0, trace.PurgeReclaimed, rd.Session, rd.Term, bit(counts))
		return nil
	}
	var k Key
	if DecodeKey(rd.Start, &k) != nil || k.Space != SpaceFS || k.Tag != InodeAttr {
		return ErrMalformed
	}
	var a Attr
	found := len(kvs) > 0 && bytes.Equal(kvs[0].Key, rd.Start) && DecodeAttr(kvs[0].Value, &a) == nil
	key := openKey{inodeAt{group, k.Volume, k.Inode}, opener{rd.Session, rd.Mount}}
	if rd.Reg == RegDrained || rd.Reg == RegDraining {
		for i := range g.drains {
			if d := &g.drains[i]; d.at == key.at && d.term == rd.Term && (d.id == rd.Drain || g.plant.anyDrainAnswer) {
				g.drainHeard(d, key.who, rd)
			}
		}
		return nil
	}
	i, there := g.index[key]
	switch {
	case rd.Reg == RegOpen && o != nil && o.grace && !g.plant.openInGrace:
		return ErrGrace
	case o == nil || there:
	case rd.Reg == RegOpen && found && a.Nlink > 0, rd.Reg == RegReopen && found:
		g.insert(openRow{openKey: key})
	}
	switch _, now := g.index[key]; {
	case rd.Reg == RegOpen:
		g.trace.note(k.Inode, trace.PurgeOpen, rd.Session, uint64(rd.Mount), bit(now))
	case rd.Reg == RegReopen && now:
		g.trace.note(k.Inode, trace.PurgeReopen, rd.Session, uint64(rd.Mount), 0)
	}
	if rd.Reg == RegRelease && there {
		g.remove(i)
		g.trace.note(k.Inode, trace.PurgeClose, rd.Session, uint64(rd.Mount), 0)
		if found && a.Nlink == 0 && !g.open(key.at) {
			g.look(key.at)
		}
	}
	return nil
}

// opens registers the open that the Txn of w asks for, once a, its answer, says it made the file, by the
// rules of an open's Read, and returns the attributes that Read would be answered with, or nil where the
// mount must send one: this replica may not answer it now, the file was unlinked since, or given extended
// attributes, which the Read brings too.
func (sv *Server) opens(ctx *core.Context, w *wait, a *Answer) []byte {
	g, o := &sv.reg, w.from.Opens
	if w.shard == nil || a.Err != nil || a.Result.FailedCheck >= 0 || a.Result.Replayed && !g.plant.createReplayed || !sv.serves(ctx, w.shard) {
		return nil
	}
	start, _ := AppendKey(nil, &Key{Space: SpaceFS, Volume: o.Volume, Inode: o.Inode, Tag: InodeAttr})
	end, _ := AppendKey(nil, &Key{Space: SpaceFS, Volume: o.Volume, Inode: o.Inode, Tag: InodeTarget})
	if w.shard.Scan(start, end, 2, &sv.scan) != nil || len(sv.scan.KVs) != 1 || !bytes.Equal(sv.scan.KVs[0].Key, start) {
		return nil
	}
	at := inodeAt{w.group, o.Volume, o.Inode}
	key := openKey{at, opener{w.from.Session, o.Mount}}
	rd := Read{Start: start, Reg: RegOpen, Session: w.from.Session, Mount: o.Mount, Inc: w.from.Inc}
	g.trace.note(o.Inode, trace.PurgeAsks, w.from.Session, uint64(o.Mount), 0)
	err := g.register(w.group, &rd, sv.scan.KVs, g.own(w.shard))
	_, there := g.index[key]
	if err == ErrFenced && g.plant.createUnchecked && !there {
		g.insert(openRow{openKey: key})
		there = true
	}
	if !there && !g.plant.createUnlinked {
		return nil
	}
	return sv.scan.KVs[0].Value
}

// puts returns the inode of the first slot list entry of tag that t puts, if any.
func puts(group uint64, t *Txn, tag byte) (inodeAt, bool) {
	var k Key
	for i := range t.Ops {
		if op := &t.Ops[i]; op.Kind == OpPut && DecodeKey(op.Key, &k) == nil && k.Space == SpaceFS && k.Tag == tag {
			return inodeAt{group, k.Volume, k.ID}, true
		}
	}
	return inodeAt{}, false
}

// answered takes the answer to a free or DropVolume Txn the registry proposed under token: it
// looks again at an orphan whose free did not apply, and at the table's swept volumes once a drop
// failed with an error rather than its check.
func (g *registry) answered(a *Answer) bool {
	if group, ok := g.drops[a.Token]; ok {
		delete(g.drops, a.Token)
		if a.Err != nil {
			for i := range g.owners {
				if g.owners[i].group == group {
					g.owners[i].swept = 0
				}
			}
		}
		return true
	}
	at, ok := g.freeing[a.Token]
	if !ok {
		return false
	}
	delete(g.freeing, a.Token)
	delete(g.listed, at)
	if a.Err != nil || a.Result.FailedCheck >= 0 {
		g.look(at)
	}
	return true
}

// SetSessions takes t, the committed session table as storage nodes hold it, if no older than the
// last, read after the FetchSessions answers names, or 0 for a table sent unasked: the opens of a
// session no longer live close once t acknowledges a version at or above the one that first showed
// it so, which frees each orphan it was the last to have open, and a grace period stops waiting on
// such a session; one whose ask t answers takes the sessions it waits on.
func (sv *Server) SetSessions(t *chunkstore.SessionTable, answers uint64) {
	g := &sv.reg
	if !g.known || t.Version > g.sess.Version || t.Version == g.sess.Version && t.Acked >= g.sess.Acked {
		g.sess.Version, g.sess.Acked, g.sess.Next = t.Version, t.Acked, t.Next
		g.sess.Live = append(g.sess.Live[:0], t.Live...)
		g.sess.Incs = append(g.sess.Incs[:0], t.Incs...)
		g.sess.Deleting = append(g.sess.Deleting[:0], t.Deleting...)
		g.sess.Nodes = append(g.sess.Nodes[:0], t.Nodes...)
		for len(g.sess.Nodes) < len(g.sess.Live) {
			g.sess.Nodes = append(g.sess.Nodes, 0)
		}
		g.known = true
	}
	if answers >= g.fetch {
		g.fetch = 0
	}
	t = &g.sess
	g.trace.note(0, trace.PurgeTable, t.Version, t.Acked, 0)
	g.retain(func(r *openRow) bool {
		switch {
		case g.holds(r.who.session):
		case r.fenced == 0:
			r.fenced = t.Version
		}
		keep := r.fenced == 0 || r.fenced > t.Acked && !g.plant.releaseOnCommit
		if !keep {
			g.trace.note(r.at.inode, trace.PurgeLeft, r.who.session, uint64(r.who.mount), 0)
		}
		return keep
	}, true)
	for i := range g.owners {
		o := &g.owners[i]
		if o.ask != 0 && answers >= o.ask {
			o.list(t)
		}
		j := 0
		for _, w := range o.wait {
			if w.fenced == 0 && !g.holds(w.id) {
				w.fenced = t.Version
			}
			if w.fenced == 0 || w.fenced > t.Acked {
				o.wait[j] = w
				j++
			}
		}
		o.wait = o.wait[:j]
	}
}

// FetchSessions is the newest ask for a session table not yet answered, or 0: its host fetches one
// from the control plane and hands it to SetSessions as answering every ask made before the fetch
// went out.
func (sv *Server) FetchSessions() uint64 {
	if sv.reg.fetch != 0 {
		return sv.reg.asks
	}
	for _, o := range sv.reg.owners {
		if o.ask != 0 {
			return sv.reg.asks
		}
	}
	return 0
}

// EvictAsk is an eviction a group's owner asked of the control plane, at At: of a session it waited
// on to re-register for a lease after taking the group, or, with Inode set, of one whose mount did
// not answer a drain of that inode, nor say it goes on, for recall_timeout.
type EvictAsk struct {
	Session, Group uint64
	Volume         uint32
	Inode          uint64
	At             core.Tick
}

// maxAsked is how many evictions asked the registry keeps for the node's facts.
const maxAsked = 16

// evict queues an ask to evict a.Session and keeps a as the newest for its session and group, in
// the place of the ask it repeats.
func (g *registry) evict(a EvictAsk) {
	g.evicts = append(g.evicts, a.Session)
	if i := slices.IndexFunc(g.asked, func(b EvictAsk) bool { return b.Session == a.Session && b.Group == a.Group }); i >= 0 {
		g.asked[i] = a
		return
	}
	if len(g.asked) == maxAsked {
		g.asked = slices.Delete(g.asked, 0, 1)
	}
	g.asked = append(g.asked, a)
}

// EvictAsks is the newest evictions this server asked of the control plane, the first asked
// first; the slice is the server's own.
func (sv *Server) EvictAsks() []EvictAsk { return sv.reg.asked }

// Evictions appends to dst, and forgets, the sessions a grace period waited on for a lease, for
// its host to ask the control plane to evict.
func (sv *Server) Evictions(dst []uint64) []uint64 {
	dst = append(dst, sv.reg.evicts...)
	sv.reg.evicts = sv.reg.evicts[:0]
	return dst
}

// Free proposes on s, as Serve does into out, a Txn per orphan of its group that no mount has
// open, moving it to the purge list, and runs s's grace period, appending to acts its asks to
// re-register, and a step of its orphan scan once per pass. Its host calls it after each call into s or the
// server: a frees may be left by a release served, an answer replied or a session table taken,
// and a grace period or a scan by any event.
func (sv *Server) Free(ctx *core.Context, s *Shard, out *Output, acts []core.Action) []core.Action {
	acts = sv.unhold(ctx, s.group, s, acts, func(h *heldMsg, s *Shard, acts []core.Action) []core.Action {
		return sv.Serve(ctx, &h.ev, s, out, acts)
	})
	return sv.free(ctx, s, acts, func(t *Txn, token uint64) error { return s.submit(ctx, t, token, out) })
}

// FreeRound is Free for a, a replica on the round driver, or nil when the node hosts none; one
// not started yet frees nothing.
func (sv *Server) FreeRound(ctx *core.Context, a *RoundShard, acts []core.Action) []core.Action {
	var group uint64
	var s *Shard
	if a != nil {
		group = a.Group()
		if a.Err() == nil {
			s = a.Shard()
		}
	}
	acts = sv.unhold(ctx, group, s, acts, func(h *heldMsg, s *Shard, acts []core.Action) []core.Action {
		if s == nil {
			return sv.ServeRound(ctx, &h.ev, nil, acts)
		}
		return sv.ServeRound(ctx, &h.ev, a, acts)
	})
	if a == nil || a.Err() != nil || a.Shard() == nil {
		return acts
	}
	var out []core.Action
	acts = sv.free(ctx, a.Shard(), acts, func(t *Txn, token uint64) (err error) {
		out, err = a.submit(ctx, t, token, out)
		return err
	})
	return append(acts, out...)
}

// unread reports whether the server's loop holds back the connection of node's mount, which its loop 0 runs.
func (sv *Server) unread(node uint32) bool {
	return sv.Unread != nil && !sv.reg.plant.heldCounts && sv.Unread(core.NodeID{Node: node})
}

// free runs s's ownership and proposes the frees of s's group, keeping to look at again an orphan
// whose proposal was refused for a reason that may pass. A replica that does not own the group, or
// owns it in its grace period, frees none, as its registry may miss the opens an earlier owner
// registered: the orphans stay listed for the scan at the grace period's end.
func (sv *Server) free(ctx *core.Context, s *Shard, acts []core.Action, submit func(*Txn, uint64) error) []core.Action {
	g := &sv.reg
	o := g.own(s)
	if o != nil {
		sv.raiseFloor(o, submit)
		held, t := s.raft.LeaseRead(ctx), waited{ctx.Now, ctx.Raw}
		var ran waited
		if held && o.last != (waited{}) {
			ran = waited{t.now - o.last.now, t.raw - o.last.raw}
		}
		o.last = t
		acts = g.progress(ctx, o, held, ran, sv.Lease, sv.unread, acts)
		if o.scanning && o.stepped != ctx.Now {
			o.stepped = ctx.Now
			g.scanStep(s, o)
		}
		acts = g.drainAsks(ctx.Now, o, ran, sv.Recall, sv.unread, acts, ctx.Pool)
	}
	if o != nil && o.swept != g.sess.Version {
		o.swept = g.sess.Version
		for _, d := range g.sess.Deleting {
			if !d.Swept || !g.dropTxn(s, d) {
				continue
			}
			sv.next++
			token := ServerToken | sv.next
			if submit(&g.fs.Txn, token) != nil {
				o.swept = 0
				continue
			}
			g.drops[token] = s.group
		}
	}
	if len(g.frees) == 0 {
		return acts
	}
	todo := g.frees
	g.frees = g.spare[:0]
	owns := o != nil && (!o.grace || g.plant.orphanInGrace)
	for _, at := range todo {
		if at.group != s.group {
			g.frees = append(g.frees, at)
			continue
		}
		if !owns || !g.freeTxn(s, at) {
			delete(g.listed, at)
			continue
		}
		sv.next++
		token := ServerToken | sv.next
		if err := submit(&g.fs.Txn, token); err != nil {
			delete(g.listed, at)
			if passing(err) {
				g.look(at)
			}
			continue
		}
		g.freeing[token] = at
	}
	g.spare = todo[:0]
	return acts
}

// passing reports a refusal of a proposal that may pass: an overloaded replica, or a leader change.
func passing(err error) bool {
	var nl NotLeader
	return errors.Is(err, ErrOverloaded) || errors.Is(err, raft.ErrProposalDropped) || errors.As(err, &nl)
}

// freeTxn builds in g.fs the Txn that frees at, from s's state, unless a mount has it open or it
// is no orphan.
func (g *registry) freeTxn(s *Shard, at inodeAt) bool {
	if g.open(at) && !g.plant.unlinkOpen {
		return false
	}
	var a Attr
	g.key, _ = AppendKey(g.key[:0], &Key{Space: SpaceFS, Volume: at.volume, Inode: at.inode, Tag: InodeAttr})
	if v, ok := g.get(s); !ok || DecodeAttr(v, &a) != nil || a.Nlink != 0 {
		return false
	}
	g.key = purgeKey(g.key[:0], at.volume, at.inode)
	var pending *Purge
	v, ok := g.get(s)
	p, err := DecodePurge(v)
	if ok && err != nil {
		return false
	}
	if ok {
		pending = &p
	}
	g.fs.Volume, g.fs.Req = at.volume, nil
	return g.fs.Free(at.inode, &a, pending) == nil
}

// dropTxn builds in g.fs the Txn that drops the record of d, a volume the session table marks
// swept, if s's state holds it deleting in d's pool.
func (g *registry) dropTxn(s *Shard, d chunkstore.DeletingVolume) bool {
	g.key, _ = AppendKey(g.key[:0], &Key{Space: SpaceVolume, Volume: uint32(d.Volume), Tag: VolumeRecord})
	v, ok := g.get(s)
	r, err := DecodeVolume(v)
	if !ok || err != nil || !r.Deleting || r.Pool != d.Pool {
		return false
	}
	g.fs.Volume, g.fs.Req = uint32(d.Volume), nil
	return g.fs.DropVolume(&r) == nil
}

// get reads the key in g.key from s's state.
func (g *registry) get(s *Shard) ([]byte, bool) {
	n := len(g.key)
	g.key = append(append(g.key, g.key...), 0)
	if s.Scan(g.key[:n:n], g.key[n:], 1, &g.scan) != nil || len(g.scan.KVs) == 0 || !bytes.Equal(g.scan.KVs[0].Key, g.key[:n]) {
		return nil, false
	}
	return g.scan.KVs[0].Value, true
}

// purgeKey appends the key of inode's purge entry in volume to dst.
func purgeKey(dst []byte, volume uint32, inode uint64) []byte {
	dst, _ = AppendKey(dst, &Key{Space: SpaceFS, Volume: volume, Inode: inode >> SeqBits << SeqBits, Tag: SlotPurge, ID: inode})
	return dst
}

// pending appends to kvs the purge entry of the file whose attributes rd reads, if one is pending
// in s: a mount's drain answer cuts its writes only while it is, as an ask sent again after the
// purge ran must not cut the writes acknowledged since.
func (g *registry) pending(s *Shard, rd *Read, kvs []KV) []KV {
	var k Key
	if DecodeKey(rd.Start, &k) != nil {
		return kvs
	}
	g.key = purgeKey(g.key[:0], k.Volume, k.Inode)
	if v, ok := g.get(s); ok {
		kvs = append(kvs, KV{Key: g.scan.KVs[0].Key, Value: v})
	}
	return kvs
}

// EncodeReclaim writes a new owner's ask to session that it re-register its opens of group, and
// end with a RegReclaimed Read of term, into msg.
func EncodeReclaim(pool core.BufPool, group, session, term uint64, msg *core.Msg) error {
	return encodeBody(pool, group, KindReclaim, session, le.AppendUint64(nil, term), msg)
}

// DecodeReclaim decodes a KindReclaim message into its group, session and term, or ErrMalformed.
func DecodeReclaim(pool core.BufPool, msg *core.Msg) (group, session, term uint64, err error) {
	b, err := msgBody(pool, KindReclaim, msg)
	if err != nil || len(b) != 8 {
		return 0, 0, 0, ErrMalformed
	}
	group, _, session, _ = Peek(msg)
	return group, session, le.Uint64(b), nil
}

// DrainAsk is the ask of the owner of Term that a mount drain Inode of Volume, its drain ID, which
// the mount's answer names. Cuts says that a truncate put the entry it drains, not a settle, and Ctime
// is the file's as the drain began, at least that truncate's: the ask cuts what the mount wrote under
// an earlier one.
type DrainAsk struct {
	Term, ID uint64
	Volume   uint32
	Inode    uint64
	Ctime    int64
	Cuts     bool
}

const drainAskLen = 8 + 8 + 4 + 8 + 8 + 1

// EncodeDrain writes a, an owner's ask to session that each of its mounts with the file open drain
// it, answering with a RegDrained Read of its term, into msg.
func EncodeDrain(pool core.BufPool, group, session uint64, a *DrainAsk, msg *core.Msg) error {
	b := le.AppendUint64(le.AppendUint32(le.AppendUint64(le.AppendUint64(nil, a.Term), a.ID), a.Volume), a.Inode)
	b = append(le.AppendUint64(b, uint64(a.Ctime)), 0)
	if a.Cuts {
		b[drainAskLen-1] = 1
	}
	return encodeBody(pool, group, KindDrain, session, b, msg)
}

// DecodeDrain decodes a KindDrain message into its group, session and ask, or ErrMalformed.
func DecodeDrain(pool core.BufPool, msg *core.Msg) (group, session uint64, a DrainAsk, err error) {
	b, err := msgBody(pool, KindDrain, msg)
	if err != nil || len(b) != drainAskLen || b[drainAskLen-1] > 1 {
		return 0, 0, DrainAsk{}, ErrMalformed
	}
	group, _, session, _ = Peek(msg)
	return group, session, DrainAsk{
		Term: le.Uint64(b), ID: le.Uint64(b[8:]), Volume: le.Uint32(b[16:]), Inode: le.Uint64(b[20:]),
		Ctime: int64(le.Uint64(b[28:])), Cuts: b[drainAskLen-1] == 1,
	}, nil
}
