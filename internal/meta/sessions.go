package meta

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// The sessions protocol is docs/design/sessions.md and models/sessions/sessions.tla.

// SessionLease is session_lease, what a renewal gives a session on the leader's clocks before the
// leader stretches it by its measured rate over the client's.
const SessionLease = core.Tick(10_000_000)

// DeadWait is dead_wait, what the leader waits on a session it has not measured.
const DeadWait = 2 * SessionLease

// stallAfter is the gap between two inputs that shows the leader's loop fell behind by more than a
// heartbeat interval.
const stallAfter = core.Tick(2_000_000)

// maxRestarts is how many restarts in a row keep a daemon from being evicted: an upgrade, its way
// back and one more. A daemon that restarts for ever, which may be sooner than any of its
// incarnations is acknowledged, would else never go.
const maxRestarts = 3

// maxSessionOps is the most session keys one Txn writes; what is left commits in the next.
const maxSessionOps = 8192

// ErrUnknownSession reports an eviction of a session that is not live.
var ErrUnknownSession = errors.New("meta: unknown session")

// ErrBarred reports an eviction of a session the control plane itself kept from serving until less
// than a session_lease ago.
var ErrBarred = errors.New("meta: the control plane kept the session from serving")

// SessionStatus is what the leader answers a session heartbeat.
type SessionStatus uint8

// The answers to a session heartbeat: renewed; answered without a renewal, while the session is
// being evicted; or fenced, also for a session the table does not hold, after which the client
// starts a new session.
const (
	SessionRenewed SessionStatus = iota + 1
	SessionHeld
	SessionFenced
)

// SessionBeat is a client daemon's session heartbeat: its session and incarnation, this heartbeat's
// request ID, above every earlier send of the session's, and its CLOCK_MONOTONIC_RAW when it sent
// this heartbeat; with the request ID of the last answer it got and that answer's arrival on the
// same clock, the issuer of the grants it holds, and what it says of each pool. One that is Leaving
// renews nothing: the daemon ended its lease, stops for good and asks for its session's fence.
type SessionBeat struct {
	Session, Incarnation, Request uint64
	Sent                          core.Tick
	Answered                      uint64
	Arrived                       core.Tick
	Issuer                        Issuer
	Pools                         []PoolBeat
	Leaving                       bool
}

// SessionAnswer is the leader's answer to the heartbeat Request: its CLOCK_MONOTONIC_RAW when it
// processed it, its status, the leader lease that answered, a grant for each pool the heartbeat
// named, and the session's newest incarnation whose table version every storage node acknowledged,
// 0 while that version is not.
type SessionAnswer struct {
	Request     uint64
	Incarnation uint64
	Raw         core.Tick
	Status      SessionStatus
	Issuer      Issuer
	Grants      []PoolGrant
}

// SessionEntry is a session as the table commits it: its node, its newest incarnation and the table
// version that committed it, 0 for the first, the table version that fenced it, 0 while it is live,
// and the client's start request, which a resent start is answered from.
type SessionEntry struct {
	ID          uint64
	Node        uint32
	Incarnation uint64
	Raised      uint64
	Fenced      uint64
	Start       uint64
}

// SessionTable is the committed session table: its version, which counts fence commits and
// changes to the volumes being deleted, the version every storage node acknowledged, the next
// session ID, the sessions in ID order, those fenced at or below Acked having left it, and the
// volumes being deleted in pool and volume order.
type SessionTable struct {
	Version, Acked, Next uint64
	Sessions             []SessionEntry
	Deleting             []chunkstore.DeletingVolume
}

// Storage is t as a storage node holds it: its versions, next session ID, live sessions with
// their nodes and incarnations, and the volumes being deleted. Its next ID is 1 before the first
// session: a store takes 0 for having been sent no table, and then drops every table pushed to it.
func (t *SessionTable) Storage() chunkstore.SessionTable {
	s := chunkstore.SessionTable{Version: t.Version, Acked: t.Acked, Next: max(t.Next, 1), Deleting: slices.Clone(t.Deleting)}
	for i := range s.Deleting {
		s.Deleting[i].Gone = 0
	}
	for _, e := range t.Sessions {
		if e.Fenced == 0 {
			s.Live, s.Nodes, s.Incs = append(s.Live, e.ID), append(s.Nodes, e.Node), append(s.Incs, e.Incarnation)
		}
	}
	return s
}

// storageTable is the committed session table as a storage node holds it, with the lowest data group
// of the committed map: a restore's groups are above every one it dropped.
func (c *Control) storageTable() chunkstore.SessionTable {
	s := c.sess.Storage()
	for i := 1; i < len(c.smap.Groups); i++ {
		if id := c.smap.Groups[i].ID; s.Purgers == 0 || id < s.Purgers {
			s.Purgers = id
		}
	}
	return s
}

// sessionsBehind reports whether node's latest heartbeat shows a session table older than the committed
// one, or none was heard.
func (c *Control) sessionsBehind(node uint32) bool {
	i, ok := slices.BinarySearchFunc(c.nodes, node, func(n nodeState, id uint32) int { return cmp.Compare(n.id, id) })
	return (!ok || c.nodes[i].sessV < c.sess.Version) && !c.plant.tableFirst
}

// SessionStart is a daemon's request to start a session on Node, and the ID it got once committed.
type SessionStart struct {
	Node        uint32
	Request, ID uint64
}

// sessTimer is the leader's count for a live session: when it last renewed it, or started counting
// it; its wait, 0 until measured; the newest incarnation it heard, the highest request of that one it
// answered and the raw time of its first answer to it, 0 once the leader stood still since; whether its daemon left; an eviction, with the
// node that first asked for it and when; the last ask refused, likewise; the table version of its
// incarnation that waits to be acknowledged, 0 while none does; until when such a wait keeps it from
// being evicted; and its restarts in a row.
type sessTimer struct {
	id      uint64
	at      lease.Time
	wait    core.Tick
	inc     uint64
	req     uint64
	aRaw    core.Tick
	left    bool
	evict   bool
	evictBy uint32
	evictAt core.Tick

	refusedBy uint32
	refusedAt core.Tick
	raised    uint64
	excused   core.Tick
	restarts  int
}

// SessionTable is the committed session table.
func (c *Control) SessionTable() *SessionTable { return &c.sess }

// StartSession stages a session for a daemon on node's start request, which the next Step commits
// with a new ID, or answers with the session that request already started; it refuses, reporting
// false, a start from a node out of service or whose fact is staged.
func (c *Control) StartSession(node uint32, request uint64) bool {
	if c.outOf(node) && !c.plant.acceptOutStart {
		return false
	}
	s := SessionStart{Node: node, Request: request}
	if !slices.Contains(c.starts, s) {
		c.starts = append(c.starts, s)
	}
	return true
}

// FetchAnswer is the session table at t as storage nodes hold it, for a node's fetch, or false
// while the leader does not serve.
func (c *Control) FetchAnswer(t lease.Time, leased bool) (chunkstore.SessionTable, bool) {
	if !c.Serves(t, leased) {
		return chunkstore.SessionTable{}, false
	}
	return c.storageTable(), true
}

// Serves reports whether this leader answers a node's session fetch or a client's session start at
// t: not while it does not hold its leader lease, has not yet stepped under it, or has not had a
// session Txn of its own commit, since a new leader's applied table can lag a start the old leader
// committed, and a node would refuse a live session's writes.
func (c *Control) Serves(t lease.Time, leased bool) bool {
	c.sessClock(t, leased)
	return leased && c.grantsFrom.set && c.current
}

// Renew answers a session heartbeat at t into a, unless this leader does not hold its leader lease,
// has not yet stepped under it, has not seen the session start (its table lags), or has proposed a Txn
// that fences the session and may yet commit, and renews a live session not being evicted, granting it space
// in each pool it names. Before that step the leader knows no pool's room, and an answer granting 0
// would replace the grant whose window the daemon's next heartbeat must count. It measures the leader's raw rate over the client's
// from the heartbeat and the answer it names, when that is this leader's first answer to the highest
// request of the session's newest incarnation, as each daemon numbers its own: a later answer to the
// same request would measure the rate too low. A heartbeat below that request came late and renews
// nothing, and that request again leaves the count where its first answer put it, no lease of whose
// starts later. A session heard while its fence is proposed is counted from
// then, so that if the Txn does not commit its next heartbeat comes before the next fence.
func (c *Control) Renew(t lease.Time, leased bool, b *SessionBeat, a *SessionAnswer) bool {
	c.sessClock(t, leased)
	if !c.plant.answerWithoutLease && (!leased || !c.grantsFrom.set) || b.Session >= c.sess.Next {
		return false
	}
	*a = SessionAnswer{Request: b.Request, Raw: t.Raw, Status: SessionFenced, Issuer: c.issuer, Grants: a.Grants[:0]}
	if !c.live(b.Session) {
		if _, inTable := slices.BinarySearchFunc(c.sess.Sessions, b.Session, cmpSession); !inTable || !c.plant.fencedRenews {
			c.grant(t.Boot, b, inTable, c.plant.fencedGrants, false, a)
			return true
		}
	}
	i, _ := slices.BinarySearchFunc(c.sess.Sessions, b.Session, cmpSession)
	if b.Leaving {
		c.farewell(t, b, c.sess.Sessions[i].Incarnation)
		a.Status = SessionHeld
		return true
	}
	if c.fencing(b.Session) && !c.plant.pendingRenews {
		if tm := c.timer(b.Session, t); !tm.evict && !tm.left {
			tm.at = t
			return false
		}
	}
	if e := &c.sess.Sessions[i]; b.Incarnation > e.Incarnation {
		c.raise(SessionEntry{ID: b.Session, Incarnation: b.Incarnation})
	} else if e.Raised <= c.sess.Acked || c.plant.answerOnCommit {
		a.Incarnation = e.Incarnation
	}
	tm := c.timer(b.Session, t)
	wait := core.Tick(0)
	if b.Answered != 0 && b.Answered == tm.req && tm.aRaw != 0 && b.Sent > b.Arrived && t.Raw > tm.aRaw {
		wait = stretch(t.Raw-tm.aRaw, b.Sent-b.Arrived)
	}
	late := b.Incarnation < tm.inc || b.Incarnation == tm.inc && b.Request < tm.req
	newer := b.Incarnation > tm.inc || b.Incarnation == tm.inc && b.Request > tm.req
	if newer {
		tm.inc, tm.req, tm.aRaw = b.Incarnation, b.Request, t.Raw
	}
	a.Status = SessionHeld
	if !late && (!tm.evict && !tm.left || c.plant.evictedRenews) {
		a.Status = SessionRenewed
		if newer {
			tm.at, tm.wait = t, wait
		}
	}
	c.grant(t.Boot, b, true, !tm.evict && !tm.left || c.plant.evictedGrants, b.Incarnation == tm.inc && b.Request == tm.req, a)
	return true
}

// farewell takes b, the goodbye of a daemon that ended its lease, and has the next Step fence its
// session, inc the incarnation the table gives it. It takes none of an older incarnation than the
// newest it heard, whose successor may hold a lease, nor one whose daemon has not heard from this
// leader lease, which may not know yet of a successor an earlier leader renewed. Such a daemon
// learns the lease from the answer and asks again.
func (c *Control) farewell(t lease.Time, b *SessionBeat, inc uint64) {
	if i := slices.IndexFunc(c.raises, func(r SessionEntry) bool { return r.ID == b.Session }); i >= 0 {
		inc = max(inc, c.raises[i].Incarnation)
	}
	if (b.Incarnation >= inc || c.plant.byeAnyInc) && (b.Issuer == c.issuer || c.plant.byeAnyLease) {
		c.timer(b.Session, t).left = true
	}
}

// raise stages r's incarnation of its session for the next Step to commit, the newest staged of each.
func (c *Control) raise(r SessionEntry) {
	if i := slices.IndexFunc(c.raises, func(x SessionEntry) bool { return x.ID == r.ID }); i >= 0 {
		c.raises[i].Incarnation = max(c.raises[i].Incarnation, r.Incarnation)
		return
	}
	c.raises = append(c.raises, r)
}

// stretch is the wait after a renewal on a leader whose raw clock ran dl while the client's ran dc:
// session_lease times the larger of 1 and the bound dl / dc, rounded up. A bound above 2 counts as
// 2, which dead_wait already takes no voter's raw clock to exceed over a client's; only a client
// that stood still between the two can measure more.
func stretch(dl, dc core.Tick) core.Tick {
	hi, lo := bits.Mul64(uint64(SessionLease), uint64(dl))
	if hi >= uint64(dc) {
		return DeadWait
	}
	q, r := bits.Div64(hi, lo, uint64(dc))
	if r != 0 {
		q++
	}
	return core.Tick(min(max(q, uint64(SessionLease)), uint64(DeadWait)))
}

// PlantEvictAtOnce plants neg-evict-at-once, for the runs of other packages that read a leader's facts.
func (c *Control) PlantEvictAtOnce() { c.plant.evictAtOnce = true }

// PlantLostNoReset plants neg-lost-no-reset, for the node run that loses a disk.
func (c *Control) PlantLostNoReset() { c.plant.lostNoReset = true }

// PlantAckReachableOnly plants neg-ack-reachable-only, for the runs of other packages that read a leader's facts.
func (c *Control) PlantAckReachableOnly() { c.plant.ackReachableOnly = true }

// Evict stops renewing session id, as node by asks at now (CLOCK_BOOTTIME), which is fenced once
// its lease runs out on the leader's clocks. It refuses with ErrBarred, and the owner asks again,
// while the session may be silent for a wait of the control plane's own: no session could renew, as
// before this leader's first step under its lease or since its loop fell behind, or
// its incarnation, one of its first maxRestarts in a row, was not acknowledged, until less than a
// session_lease ago. A fence would then wait for the same storage nodes as the incarnation.
func (c *Control) Evict(id uint64, by uint32, now core.Tick) error {
	if !c.live(id) {
		return ErrUnknownSession
	}
	tm := c.timer(id, c.seen)
	few := tm.restarts <= maxRestarts || c.plant.barEachRestart
	behind := !c.leased || now-min(c.seen.Boot, now) > stallAfter
	if (behind || now < c.excused || few && (now < tm.excused || tm.raised != 0)) && !c.plant.evictBarred {
		tm.refusedBy, tm.refusedAt = by, max(now, 1)
		return ErrBarred
	}
	if !tm.evict {
		tm.evict, tm.evictBy, tm.evictAt = true, by, now
	}
	return nil
}

// bar follows at now whether tm's session, e, waits for its raised incarnation to be acknowledged. Its
// restarts are in a row until one comes a RecallTimeout after the last excuse ended, as an owner that
// still waited asked in that time.
func (c *Control) bar(tm *sessTimer, e *SessionEntry, now core.Tick) {
	switch waits := e.Raised > c.sess.Acked; {
	case waits && e.Raised != tm.raised:
		if tm.raised == 0 && now >= tm.excused+RecallTimeout {
			tm.restarts = 0
		}
		tm.raised = e.Raised
		tm.restarts++
	case !waits && tm.raised != 0:
		tm.raised, tm.excused = 0, now+SessionLease
	}
}

func (c *Control) live(id uint64) bool {
	i, ok := slices.BinarySearchFunc(c.sess.Sessions, id, cmpSession)
	return ok && c.sess.Sessions[i].Fenced == 0
}

// fencing reports whether the proposed Txn fences live session id.
func (c *Control) fencing(id uint64) bool {
	if c.pending == nil {
		return false
	}
	n := c.pending.next.sess.Sessions
	i, ok := slices.BinarySearchFunc(n, id, cmpSession)
	return ok && n[i].Fenced != 0
}

func cmpSession(e SessionEntry, id uint64) int { return cmp.Compare(e.ID, id) }

// timer is session id's count, which starts at t if the leader holds none.
func (c *Control) timer(id uint64, t lease.Time) *sessTimer {
	i, ok := slices.BinarySearchFunc(c.timers, id, func(x sessTimer, id uint64) int { return cmp.Compare(x.id, id) })
	if !ok {
		c.timers = slices.Insert(c.timers, i, sessTimer{id: id, at: t})
	}
	return &c.timers[i]
}

// sessClock restarts every count at t after a stall, and at the start of a leader lease: a new
// leader's first, since renewals lived only in the old leader's memory, or one regained, since no
// session could renew in between. A lease's start also forgets every eviction and goodbye, as the
// model's Elect does; owners and daemons ask again. Grants start over at a lease lost or regained, under a new issuer.
func (c *Control) sessClock(t lease.Time, leased bool) {
	c.stall(t)
	if leased != c.leased {
		c.resetGrants(t.Boot)
	}
	if leased && !c.leased {
		if !c.plant.noFullLease {
			c.restart(t)
		}
		for i := range c.timers {
			c.timers[i].evict, c.timers[i].left = false, false
		}
		c.issuer.Start = max(t.Raw, c.issuer.Start+1)
	}
	c.leased = leased
}

// stall restarts every count at t when the last input is more than stallAfter old.
func (c *Control) stall(t lease.Time) {
	if c.seen != (lease.Time{}) && t.Boot-min(c.seen.Boot, t.Boot) > stallAfter {
		c.restart(t)
	}
	c.seen = t
}

// restart starts every session's count over at t, and with it the lease each may serve before an
// owner's ask evicts it.
func (c *Control) restart(t lease.Time) {
	c.excused = t.Boot + SessionLease
	for i := range c.timers {
		c.timers[i].at = t
	}
}

// resume restarts every count at t and forgets when it gave every session's last answer, since a pair across
// the leader's own stop leaves the stop out of its time and measures its rate too low. It keeps each session's
// newest request, as a late heartbeat that passed for the newest would end the grants of the pools it leaves out.
func (c *Control) resume(t lease.Time) {
	c.restart(t)
	for i := range c.timers {
		c.timers[i].aRaw = 0
	}
}

// sessionPlants are bugs a test plants, each the sessions model's counterexample of the same name:
// a session not measured waiting only session_lease, every session waiting session_lease on the
// leader's own clock, renewals answered without the leader lease or the grants step only it starts,
// an eviction fenced at once, a leader lease that starts no count over, so a new leader counts
// from its first step, which can come before the old leader's last renewal, a fenced session's
// locks released at its fence's commit, and an acknowledged version that counts only the nodes
// this leader heard from or waits for nodes whose disks are marked down, and a raised incarnation named once its version commits,
// not once it is acknowledged.
type sessionPlants struct {
	deadWaitLease, countOnOwnClock, answerWithoutLease, evictAtOnce, noFullLease bool
	releaseOnCommit, ackReachableOnly, ackWaitsDown                              bool
	answerOnCommit                                                               bool
	// evictBarred and barEachRestart are the asks model's neg-evict-barred and neg-bar-each-restart: an
	// eviction is taken whatever the control plane made its session wait for, or refused for the wait
	// for an incarnation however many restarts came before it in a row.
	evictBarred, barEachRestart bool
	// lostNoReset is voldel's: a disk declared lost starts no new round of a volume's sweeps.
	lostNoReset bool
	// restoreKeepsListing and oldNames are voldel's neg-restore-keeps-listing and neg-restore-named-again:
	// a metadata restore leaves the volumes listed as being deleted, or a node that holds a replica of a
	// group a restore dropped lists the volumes it names.
	restoreKeepsListing, oldNames bool
	// tableFirst is voldel's neg-restore-table-first: a node behind the session table is sent a placement
	// table without it.
	tableFirst bool
	// noHeadCheck is not the model's: a session Txn without its check of the table's head.
	noHeadCheck bool
	// lateGrace is not the model's: a new leader's failover grace runs 5 s late.
	lateGrace bool
	// acceptOutStart, startNoFactCheck and factNoHeadCheck are the sessions model's
	// neg-start-out-of-service, neg-start-no-fact-check and neg-fact-no-head-check: the leader takes
	// a start from a node out of service, a start's Txn does not check the node's fact, and a
	// fact's Txn does not check the session table's head.
	acceptOutStart, startNoFactCheck, factNoHeadCheck bool
	// bootEveryLeader and finalizeSkipsVoters are the format model's neg-boot-every-leader and
	// neg-finalize-strands-voter: each leader commits its release as the level, or finalize takes
	// a level above a control-plane voter's release.
	bootEveryLeader, finalizeSkipsVoters bool
	// noFence is the voters model's neg-fence-wedge: the leader never fences a voter.
	noFence bool
	// replaceUp is the epoch model's neg-replace-up: a disk no longer of its pool's disk_class
	// leaves the pool's inputs, so refill deletes its members, up, in the table that adds their
	// replacements.
	replaceUp bool
	// fencedRenews, evictedRenews and fencedStarts are the protocol fuzzer's: the leader renews a
	// fenced session still in its table or one it is evicting, or answers a start sent again with
	// the session it started, though fenced.
	fencedRenews, evictedRenews, fencedStarts bool
	// byeAnyInc and byeAnyLease are the sessions model's neg-bye-late and neg-bye-old-lease: the
	// leader takes the goodbye of an incarnation older than the newest it heard, or one that names
	// an earlier leader lease.
	byeAnyInc, byeAnyLease bool
	// fencedGrants and evictedGrants are the protocol fuzzer's: the leader grants space to a fenced
	// session still in its table, or to one it is evicting.
	fencedGrants, evictedGrants bool
	// pendingRenews is the sessions model's neg-fence-answered: the leader renews a session whose fence
	// it has proposed.
	pendingRenews bool
}

// due reports whether the session's wait has passed on both of the leader's clocks at t.
func (c *Control) due(tm *sessTimer, t lease.Time) bool {
	w := c.waitOf(tm)
	return t.Boot-min(tm.at.Boot, t.Boot) >= w && t.Raw-min(tm.at.Raw, t.Raw) >= w
}

// waitOf is the wait after the session's last renewal before it may be fenced.
func (c *Control) waitOf(tm *sessTimer) core.Tick {
	switch {
	case tm.left, c.plant.evictAtOnce && tm.evict:
		return 0
	case c.plant.countOnOwnClock:
		return SessionLease
	case tm.wait == 0 && c.plant.deadWaitLease:
		return SessionLease
	case tm.wait == 0:
		return DeadWait
	}
	return tm.wait
}

// Evicting calls f with each live session this leader is evicting, the node that first asked and
// when (CLOCK_BOOTTIME), and the time left at t, on the slower of its two clocks, before its wait
// passes and it is fenced.
func (c *Control) Evicting(t lease.Time, f func(id uint64, by uint32, since, left core.Tick)) {
	for i := range c.timers {
		tm := &c.timers[i]
		if !tm.evict || !c.live(tm.id) {
			continue
		}
		w := c.waitOf(tm)
		f(tm.id, tm.evictBy, tm.evictAt, max(w-min(t.Boot-min(tm.at.Boot, t.Boot), w), w-min(t.Raw-min(tm.at.Raw, t.Raw), w)))
	}
}

// Refused calls f with each live session whose eviction this leader last refused less than two
// RecallTimeouts before now, in which an owner that still waits asks again: the node that asked, when,
// and whether the session's incarnation is still not acknowledged.
func (c *Control) Refused(now core.Tick, f func(id uint64, by uint32, at core.Tick, waits bool)) {
	for i := range c.timers {
		if tm := &c.timers[i]; tm.refusedAt != 0 && !tm.evict && now-min(tm.refusedAt, now) < 2*RecallTimeout && c.live(tm.id) {
			f(tm.id, tm.refusedBy, tm.refusedAt, tm.raised != 0)
		}
	}
}

// acknowledged reports whether every node with a disk committed up holds session-table version
// v and, given d, acknowledges d's round.
func (c *Control) acknowledged(v uint64, d *chunkstore.DeletingVolume) bool {
	for _, e := range c.disks {
		if !e.Up && (!c.plant.ackWaitsDown || e.Gone) {
			continue
		}
		i := slices.IndexFunc(c.nodes, func(n nodeState) bool { return n.id == e.Node })
		if i < 0 && c.plant.ackReachableOnly {
			continue
		}
		if i < 0 || c.nodes[i].sessV < v || d != nil && slices.ContainsFunc(c.nodes[i].unacked, func(u chunkstore.DeletingVolume) bool { return cmpDeleting(u, *d) == 0 }) {
			return false
		}
	}
	return true
}

// Holding reports whether session id still holds its locks, which is until it leaves the table, once
// every storage node holds its fence; an owner frees a lock key whose session does not. An ID the
// table has not handed out yet holds: a new leader's table can lag a start the old leader committed.
func (c *Control) Holding(id uint64) bool {
	if id >= c.sess.Next {
		return true
	}
	i, ok := slices.BinarySearchFunc(c.sess.Sessions, id, cmpSession)
	return ok && (c.sess.Sessions[i].Fenced == 0 || !c.plant.releaseOnCommit)
}

// sessionStep proposes under token, while this leader holds its lease, one Txn of the session
// table: every session due at t fenced and every staged incarnation of a live one as one new
// version, the version every storage node holds
// committed as acknowledged with the sessions it fenced removed, and the staged starts; or, with
// head and until one of this machine's has committed, a Txn of the head's checks alone.
func (c *Control) sessionStep(t lease.Time, token uint64, head bool, out *ControlOutput) (bool, error) {
	timers := make([]sessTimer, 0, len(c.timers))
	j := 0
	for _, e := range c.sess.Sessions {
		if e.Fenced != 0 {
			continue
		}
		for j < len(c.timers) && c.timers[j].id < e.ID {
			j++
		}
		tm := sessTimer{id: e.ID, at: t}
		if j < len(c.timers) && c.timers[j].id == e.ID {
			tm = c.timers[j]
		}
		c.bar(&tm, &e, t.Boot)
		timers = append(timers, tm)
	}
	c.timers = timers
	if !c.leased {
		return false, nil
	}
	c.starts = slices.DeleteFunc(c.starts, func(s SessionStart) bool {
		i := slices.IndexFunc(c.sess.Sessions, func(e SessionEntry) bool {
			return e.Node == s.Node && e.Start == s.Request && (e.Fenced == 0 || c.plant.fencedStarts)
		})
		if i >= 0 {
			s.ID = c.sess.Sessions[i].ID
			out.Started = append(out.Started, s)
		}
		return i >= 0
	})
	c.raises = slices.DeleteFunc(c.raises, func(r SessionEntry) bool {
		i, ok := slices.BinarySearchFunc(c.sess.Sessions, r.ID, cmpSession)
		return !ok || c.sess.Sessions[i].Fenced != 0 || c.sess.Sessions[i].Incarnation >= r.Incarnation
	})
	p := &commit{token: token, next: c.ctlState, session: true}
	n := &p.next.sess
	n.Sessions = slices.Clone(c.sess.Sessions)
	var ops []Op
	for _, tm := range c.timers {
		if len(ops) < maxSessionOps && c.due(&tm, t) {
			i, _ := slices.BinarySearchFunc(n.Sessions, tm.id, cmpSession)
			n.Sessions[i].Fenced, p.push = c.sess.Version+1, true
			ops = append(ops, Put(sessionKey(tm.id), appendSession(nil, &n.Sessions[i])))
		}
	}
	for _, r := range c.raises {
		i, _ := slices.BinarySearchFunc(n.Sessions, r.ID, cmpSession)
		if e := &n.Sessions[i]; len(ops) < maxSessionOps && e.Fenced == 0 {
			e.Incarnation, e.Raised, p.push = r.Incarnation, c.sess.Version+1, true
			ops = append(ops, Put(sessionKey(r.ID), appendSession(nil, e)))
		}
	}
	c.lists = slices.DeleteFunc(c.lists, func(d chunkstore.DeletingVolume) bool {
		_, ok := slices.BinarySearchFunc(c.sess.Deleting, d, cmpDeleting)
		return ok
	})
	n.Deleting = slices.DeleteFunc(slices.Clone(c.sess.Deleting), func(d chunkstore.DeletingVolume) bool {
		left := d.Swept && len(ops) < maxSessionOps && !c.named(d) && !slices.ContainsFunc(n.Sessions, func(e SessionEntry) bool { return e.ID < d.Next && e.Fenced == 0 })
		if left {
			ops, p.push = append(ops, Delete(deletingKey(&d))), true
		}
		return left
	})
	gone := c.goneDisks()
	for i := range n.Deleting {
		d := &n.Deleting[i]
		if d.Swept || len(ops) >= maxSessionOps {
			continue
		}
		switch {
		case d.Gone != gone && !c.plant.lostNoReset:
			if c.namesGone(d.Pool) {
				continue
			}
			d.Round, d.Acked, d.Gone = c.sess.Version+1, false, gone
		case d.Acked && c.sweptBy(d):
			d.Swept = true
		default:
			continue
		}
		p.push = true
		ops = append(ops, Put(deletingKey(d), appendDeletingRecord(nil, d)))
	}
	for i := range n.Deleting {
		if d := &n.Deleting[i]; !d.Acked && len(ops) < maxSessionOps && c.acknowledged(d.Round, d) {
			d.Acked, p.push = true, true
			ops = append(ops, Put(deletingKey(d), appendDeletingRecord(nil, d)))
		}
	}
	for _, d := range c.lists {
		if len(ops) >= maxSessionOps {
			break
		}
		d.Since, d.Round, d.Next, d.Gone = c.sess.Version+1, c.sess.Version+1, c.sess.Next, gone
		if c.namesGone(d.Pool) {
			// The round that counts starts once no PG names a gone disk, as for a loss after the listing.
			d.Gone--
		}
		i, _ := slices.BinarySearchFunc(n.Deleting, d, cmpDeleting)
		n.Deleting = slices.Insert(n.Deleting, i, d)
		ops, p.push = append(ops, Put(deletingKey(&d), appendDeletingRecord(nil, &d))), true
	}
	if p.push {
		n.Version, n.Next = n.Version+1, max(n.Next, 1)
	}
	if c.sess.Version > c.sess.Acked && c.acknowledged(c.sess.Version, nil) {
		n.Acked, p.push = c.sess.Version, true
	}
	n.Sessions = slices.DeleteFunc(n.Sessions, func(e SessionEntry) bool {
		left := e.Fenced != 0 && e.Fenced <= n.Acked && len(ops) < maxSessionOps
		if left {
			ops = append(ops, Delete(sessionKey(e.ID)))
		}
		return left
	})
	if !c.plant.acceptOutStart {
		c.starts = slices.DeleteFunc(c.starts, func(s SessionStart) bool { return c.outOf(s.Node) })
	}
	for _, s := range c.starts {
		if len(ops) >= maxSessionOps {
			break
		}
		s.ID = max(n.Next, 1)
		n.Next = s.ID + 1
		e := SessionEntry{ID: s.ID, Node: s.Node, Incarnation: 1, Start: s.Request}
		n.Sessions = append(n.Sessions, e)
		p.started = append(p.started, s)
		ops = append(ops, Put(sessionKey(s.ID), appendSession(nil, &e)))
		if !c.plant.startNoFactCheck {
			ops = append(ops, guard(nodeKey(s.Node), slices.Contains(c.out, s.Node), []byte{1}))
		}
	}
	ops = c.auditOps(c.factOps(ops, p), p)
	if len(ops) == 0 && n.Acked == c.sess.Acked && (c.current || !head) {
		return false, nil
	}
	tx := Txn{Ops: append([]Op{
		guard(sessionKey(0), c.sess.Next != 0, appendSessionHead(nil, &c.sess)),
		guard(ctlKey(CtlMembership, nil), c.diskV != 0, bigEndian.AppendUint64(nil, c.diskV)),
	}, ops...)}
	if n.Next != 0 {
		tx.Ops = slices.Insert(tx.Ops, 2, Put(sessionKey(0), appendSessionHead(nil, n)))
	}
	if c.plant.noHeadCheck || c.plant.factNoHeadCheck && len(p.facts) > 0 {
		tx.Ops = tx.Ops[1:]
	}
	if _, err := tx.Check(); err != nil {
		return false, err
	}
	c.pending = p
	out.Propose, out.Txn, out.Token = true, tx, token
	return true, nil
}

func sessionKey(id uint64) []byte { return ctlKey(CtlSession, bigEndian.AppendUint64(nil, id)) }

// list stages volume v of pool, whose deleting record a shard leader named, for the next Step to
// list as being deleted, unless the table lists it or it is staged.
func (c *Control) list(pool core.PoolID, v core.VolumeID) {
	d := chunkstore.DeletingVolume{Pool: pool, Volume: v}
	_, listed := slices.BinarySearchFunc(c.sess.Deleting, d, cmpDeleting)
	if !listed && !slices.ContainsFunc(c.lists, func(x chunkstore.DeletingVolume) bool { return cmpDeleting(x, d) == 0 }) {
		c.lists = append(c.lists, d)
	}
}

// goneDisks counts the disks the committed record holds gone, which only grows: a disk declared
// lost or removed, or one whose device reported another log.
func (c *Control) goneDisks() uint32 {
	n := uint32(0)
	for _, e := range c.disks {
		if e.Gone {
			n++
		}
	}
	return n
}

// namesGone reports whether a PG of pool names a disk gone from the record (PGEntry.Names), so a member may still take a
// copy read from it.
func (c *Control) namesGone(pool core.PoolID) bool {
	i := slices.IndexFunc(c.table.Pools, func(pt chunkstore.PoolTable) bool { return pt.ID == pool })
	if i < 0 {
		return false
	}
	t := chunkstore.Table{Pools: c.table.Pools[i : i+1]}
	return slices.ContainsFunc(c.disks, func(e DiskEntry) bool { return e.Gone && names(&t, e.ID, true) })
}

// named reports whether a node's latest heartbeat names d's record deleting, so its drop has not
// applied on that shard leader.
func (c *Control) named(d chunkstore.DeletingVolume) bool {
	return slices.ContainsFunc(c.nodes, func(n nodeState) bool {
		return slices.ContainsFunc(n.deleting, func(x chunkstore.DeletingVolume) bool { return cmpDeleting(x, d) == 0 })
	})
}

// sweptBy reports whether every disk the committed record holds and has not gone, down ones
// included, reported a pass of d's round in its node's latest heartbeat.
func (c *Control) sweptBy(d *chunkstore.DeletingVolume) bool {
	for _, e := range c.disks {
		if e.Gone {
			continue
		}
		want := SweptVolume{Disk: e.ID, Pool: d.Pool, Volume: d.Volume, Round: d.Round}
		i := slices.IndexFunc(c.nodes, func(n nodeState) bool { return n.id == e.Node })
		if i < 0 || !slices.Contains(c.nodes[i].swept, want) {
			return false
		}
	}
	return true
}

func cmpDeleting(a, b chunkstore.DeletingVolume) int {
	return cmp.Or(cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Volume, b.Volume))
}

// A volume being deleted is keyed by its pool and ID, 32 bits each.
func deletingKey(d *chunkstore.DeletingVolume) []byte {
	return ctlKey(CtlDeleting, bigEndian.AppendUint32(bigEndian.AppendUint32(nil, uint32(d.Pool)), uint32(d.Volume)))
}

// A volume being deleted holds what appendDeleting writes and the count of gone disks its round
// started at, as a uvarint.
func appendDeletingRecord(dst []byte, d *chunkstore.DeletingVolume) []byte {
	return binary.AppendUvarint(appendDeleting(dst, d), uint64(d.Gone))
}

// appendDeleting writes, as a storage node is sent it, the version first listing a volume being
// deleted, the version its round started at, the next session ID when it was listed and its
// flags, 1 once its round is acknowledged and 2 once swept, as uvarints.
func appendDeleting(dst []byte, d *chunkstore.DeletingVolume) []byte {
	var flags uint64
	if d.Acked {
		flags |= 1
	}
	if d.Swept {
		flags |= 2
	}
	for _, v := range [...]uint64{d.Since, d.Round, d.Next, flags} {
		dst = binary.AppendUvarint(dst, v)
	}
	return dst
}

// decodeDeleting decodes the volume being deleted under key name; ErrMalformed for a name not of
// 8 bytes, a round before the version first listing it, or anything appendDeletingRecord would not write.
func decodeDeleting(name, b []byte) (chunkstore.DeletingVolume, error) {
	d := decoder{b: b}
	e := chunkstore.DeletingVolume{Since: d.uvarint(), Round: d.uvarint(), Next: d.uvarint()}
	flags, gone := d.uvarint(), d.uvarint()
	e.Gone = uint32(gone)
	if len(name) != 8 || d.bad || len(d.b) != 0 || flags > 3 || gone > math.MaxUint32 || e.Since == 0 || e.Round < e.Since {
		return chunkstore.DeletingVolume{}, ErrMalformed
	}
	e.Pool, e.Volume, e.Acked, e.Swept = core.PoolID(bigEndian.Uint32(name)), core.VolumeID(bigEndian.Uint32(name[4:])), flags&1 != 0, flags&2 != 0
	if !bytes.Equal(appendDeletingRecord(nil, &e), b) {
		return chunkstore.DeletingVolume{}, ErrMalformed
	}
	return e, nil
}

// The session table's head, under session ID 0: the next ID, the version and the acknowledged
// version, 8 bytes each.
func appendSessionHead(dst []byte, t *SessionTable) []byte {
	return bigEndian.AppendUint64(bigEndian.AppendUint64(bigEndian.AppendUint64(dst, t.Next), t.Version), t.Acked)
}

// A session's entry: its node, its incarnation, the version that fenced it, its start request and
// the version that committed its incarnation, as uvarints.
func appendSession(dst []byte, e *SessionEntry) []byte {
	for _, v := range [...]uint64{uint64(e.Node), e.Incarnation, e.Fenced, e.Start, e.Raised} {
		dst = binary.AppendUvarint(dst, v)
	}
	return dst
}

// decodeSession decodes session id's entry; ErrMalformed for a node over 32 bits, incarnation 0,
// or anything appendSession would not write.
func decodeSession(id uint64, b []byte) (SessionEntry, error) {
	d := decoder{b: b}
	node, inc, fenced, start, raised := d.uvarint(), d.uvarint(), d.uvarint(), d.uvarint(), d.uvarint()
	e := SessionEntry{ID: id, Node: uint32(node), Incarnation: inc, Raised: raised, Fenced: fenced, Start: start}
	if d.bad || len(d.b) != 0 || node > math.MaxUint32 || inc == 0 || !bytes.Equal(appendSession(nil, &e), b) {
		return SessionEntry{}, ErrMalformed
	}
	return e, nil
}
