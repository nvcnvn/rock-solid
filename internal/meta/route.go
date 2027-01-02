package meta

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

var (
	// ErrCrossShard reports a Txn or Scan whose keys span two Raft groups, refused until phase 13's cross-shard transactions; a *CrossShard names the groups.
	ErrCrossShard = errors.New("meta: keys span Raft groups")
	// ErrReplayTagged reports a client Txn, one with a replay key, that writes or removes a replay-tagged key.
	ErrReplayTagged = errors.New("meta: client txn writes a replay-tagged key")
	// ErrRanges reports a shard map whose ranges a router cannot route by.
	ErrRanges = errors.New("meta: bad shard map ranges")
	// ErrReplicaIDs reports a shard map that reuses a replica ID or plans voters without a fresh one.
	ErrReplicaIDs = errors.New("meta: shard map reuses a replica ID")
	// ErrGroupID reports a shard map naming a new group at or below the highest group ID a committed map held.
	ErrGroupID = errors.New("meta: shard map names a new group at or below the highest group ID a committed map held")
	// ErrTokenInFlight reports a Txn handed a router under the token of one still in flight.
	ErrTokenInFlight = errors.New("meta: token in flight")
	// ErrGroupGone reports a Txn or Read held for an election whose group left the shard map; it was never proposed or served, so it may be routed again.
	ErrGroupGone = errors.New("meta: txn's group left the shard map")
)

// CrossShard is the refusal of a Txn or Scan whose keys span Groups, sorted.
type CrossShard struct {
	Groups []uint64
}

func (e *CrossShard) Error() string { return fmt.Sprintf("meta: keys span Raft groups %v", e.Groups) }

func (e *CrossShard) Unwrap() error { return ErrCrossShard }

// NotLeader is a follower's or candidate's answer to a Txn, which it proposes nowhere: its group,
// its term, and the leader it heard in that term, by replica ID and node, or Leader 0 for none.
type NotLeader struct {
	Group  uint64
	Leader uint64
	Node   uint32
	Term   uint64
}

func (e NotLeader) Error() string {
	if e.Leader == 0 {
		return fmt.Sprintf("meta: not the leader of group %d in term %d; no leader is known", e.Group, e.Term)
	}
	return fmt.Sprintf("meta: not the leader of group %d in term %d; replica %d on node %d leads", e.Group, e.Term, e.Leader, e.Node)
}

// ctlEnd is PrefixEnd(ctl/), where the control-plane group's range ends.
var ctlEnd = []byte{SpaceCtl + 1}

// CheckRanges reports whether a router can route by m: the control-plane group first, from the
// empty key to PrefixEnd(ctl/), each later group from a Start above the one before, and each
// group one range. A split inside the control-plane group's range fails it.
func (m *ShardMap) CheckRanges() error {
	g := m.Groups
	if len(g) < 2 || len(g[0].Start) != 0 || !bytes.Equal(g[1].Start, ctlEnd) {
		return ErrRanges
	}
	seen := map[uint64]bool{g[0].ID: true}
	for i := 1; i < len(g); i++ {
		if seen[g[i].ID] || bytes.Compare(g[i-1].Start, g[i].Start) >= 0 {
			return ErrRanges
		}
		seen[g[i].ID] = true
	}
	return nil
}

// Route is the ID of the one group whose range holds every key t reads or writes, its replay key
// included, or t.Check's error, or a *CrossShard. m must pass CheckRanges.
func (m *ShardMap) Route(t *Txn) (uint64, error) {
	if _, err := t.Check(); err != nil {
		return 0, err
	}
	g, cross := -1, false
	if t.Replay != nil {
		g = m.group(t.Replay)
	}
	for i := range t.Ops {
		op := &t.Ops[i]
		k := m.group(op.Key)
		cross = cross || g >= 0 && k != g || op.End != nil && m.spans(k, op.End)
		g = k
	}
	if cross {
		return 0, m.crossShard(t)
	}
	return m.Groups[g].ID, nil
}

// RouteScan is the ID of the group whose range holds [start, end), a nil end the rest of the key
// space, or a *CrossShard, since one point-in-time view covers one group.
func (m *ShardMap) RouteScan(start, end []byte) (uint64, error) {
	k := m.group(start)
	if m.spans(k, end) {
		ids := m.cover(nil, start, end)
		slices.Sort(ids)
		return 0, &CrossShard{Groups: ids}
	}
	return m.Groups[k].ID, nil
}

// cover appends to ids the IDs of the groups whose ranges [start, end) reaches, a nil end the rest of the key space.
func (m *ShardMap) cover(ids []uint64, start, end []byte) []uint64 {
	for k := m.group(start); ; k++ {
		ids = append(ids, m.Groups[k].ID)
		if !m.spans(k, end) {
			return ids
		}
	}
}

// group is the index of the group whose range holds key.
func (m *ShardMap) group(key []byte) int {
	return sort.Search(len(m.Groups), func(i int) bool { return bytes.Compare(m.Groups[i].Start, key) > 0 }) - 1
}

// spans reports whether a range starting in group k and ending at end, nil for none, reaches the next group.
func (m *ShardMap) spans(k int, end []byte) bool {
	return k+1 < len(m.Groups) && (end == nil || bytes.Compare(m.Groups[k+1].Start, end) < 0)
}

func (m *ShardMap) crossShard(t *Txn) error {
	var ids []uint64
	if t.Replay != nil {
		ids = append(ids, m.Groups[m.group(t.Replay)].ID)
	}
	for i := range t.Ops {
		if op := &t.Ops[i]; op.End != nil {
			ids = m.cover(ids, op.Key, op.End)
		} else {
			ids = append(ids, m.Groups[m.group(op.Key)].ID)
		}
	}
	slices.Sort(ids)
	return &CrossShard{Groups: slices.Compact(ids)}
}

// writesReplayTagged reports whether t puts, deletes or updates a replay-tagged key or removes a range holding one.
func writesReplayTagged(t *Txn) bool {
	for i := range t.Ops {
		switch op := &t.Ops[i]; op.Kind {
		case OpPut, OpDelete, OpUpdate:
			if replayTagged(op.Key) {
				return true
			}
		case OpDeleteRange:
			if replayIn(op.Key, op.End) {
				return true
			}
		}
	}
	return false
}

// replayPrefix is the length of the prefix a replay-tagged key starts with: fs/, a volume, a slot at sequence 0, and the replay tag.
const replayPrefix = 14

// replayTagged reports whether k is an fs/ key at sequence 0 under the replay tag, whether or not the rest of it decodes.
func replayTagged(k []byte) bool {
	return len(k) >= replayPrefix && k[0] == SpaceFS && k[8]|k[9]|k[10]|k[11]|k[12] == 0 && k[13] == SlotReplay
}

// replayIn reports whether [start, end) holds a replay-tagged key: start is one, or the least one above it is below end.
func replayIn(start, end []byte) bool {
	if replayTagged(start) {
		return true
	}
	var p [replayPrefix]byte
	switch {
	case len(start) == 0 || start[0] < SpaceFS:
	case start[0] > SpaceFS:
		return false
	default:
		copy(p[:], start)
		// p[1:8] is the volume and slot; the least replay-tagged key above start is that slot's
		// prefix if start sorts before it, or else the next slot's.
		if p[8]|p[9]|p[10]|p[11]|p[12] != 0 || p[13] > SlotReplay {
			i := 7
			for ; i > 0 && p[i] == 0xff; i-- {
				p[i] = 0
			}
			if i == 0 {
				return false
			}
			p[i]++
		}
	}
	p[0], p[8], p[9], p[10], p[11], p[12], p[13] = SpaceFS, 0, 0, 0, 0, 0, SlotReplay
	return bytes.Compare(p[:], end) < 0
}

// electionWait is how long a router holds a Txn whose group has no known leader before it tries a voter again.
const electionWait = raftshard.ElectionTick * raftshard.TickInterval

// Send is a Txn, or a Read, for its driver to send to Node, which hosts a replica of Group, under Token.
type Send struct {
	Token uint64
	Group uint64
	Node  uint32
	Txn   *Txn
	Read  *Read
}

// RouterOutput is what one call into a Router hands its driver: the Txns and Reads to send, the
// answers final for their callers, and its timer.
type RouterOutput struct {
	Sends   []Send
	Answers []Answer
	Reads   []ReadAnswer
	Actions []core.Action
}

// Reset empties the output for reuse.
func (o *RouterOutput) Reset() {
	o.Sends, o.Answers, o.Reads, o.Actions = o.Sends[:0], o.Answers[:0], o.Reads[:0], o.Actions[:0]
}

// Router is a daemon's side of the sharded API: it routes each Txn and Read through the shard map
// to its group's leader from its route cache, learns the leader from a NotLeader answer and
// resends, and, when no leader is known, tries the group's voters in turn, one per election timeout.
type Router struct {
	m     ShardMap
	timer core.TimerID
	armed bool
	// routes is the route cache, and cached each group's index in it.
	routes  []route
	cached  map[uint64]int
	flights []flight
	at      map[uint64]int
	// greetedAll is set while a Client has greeted every voter's loop of m.
	greetedAll bool
}

// route is the cache's entry for a group: the newest term heard, the leader's node if known in
// it, and how many guesses at a voter it took.
type route struct {
	group   uint64
	term    uint64
	node    uint32
	known   bool
	guesses int
}

// flight is a Txn or Read sent and not yet answered, or parked until the timer.
type flight struct {
	token  uint64
	group  uint64
	node   uint32
	txn    *Txn
	read   *Read
	parked bool
}

// NewRouter is a router over m, arming timer while it holds Txns for an election.
func NewRouter(m *ShardMap, timer core.TimerID) (*Router, error) {
	r := &Router{timer: timer, cached: map[uint64]int{}, at: map[uint64]int{}}
	return r, r.SetMap(m, nil)
}

// SetMap routes later Txns by a copy of m, keeping the route cache, and fails each Txn held for
// an election whose group m no longer holds with ErrGroupGone; none of them was proposed.
func (r *Router) SetMap(m *ShardMap, out *RouterOutput) error {
	if err := m.CheckRanges(); err != nil {
		return err
	}
	r.m.Groups = slices.Clone(m.Groups)
	r.greetedAll = false
	for i := range r.m.Groups {
		g := &r.m.Groups[i]
		g.Start, g.Voters = slices.Clone(g.Start), slices.Clone(g.Voters)
	}
	for i := len(r.flights) - 1; i >= 0; i-- {
		if f := &r.flights[i]; f.parked && r.m.index(f.group) < 0 {
			if f.read != nil {
				r.finishRead(i, &ReadAnswer{Token: f.token, Err: ErrGroupGone}, out)
			} else {
				r.finish(i, &Answer{Token: f.token, Result: Result{FailedCheck: -1}, Err: ErrGroupGone}, out)
			}
		}
	}
	return nil
}

// index is the index of group id in m, or -1.
func (m *ShardMap) index(id uint64) int {
	return slices.IndexFunc(m.Groups, func(g Group) bool { return g.ID == id })
}

// unlisted reports whether the map holds group with no voter, as a mount's does before a membership
// gives any of their disks an address.
func (r *Router) unlisted(group uint64) bool {
	k := r.m.index(group)
	return k >= 0 && len(r.m.Groups[k].Voters) == 0
}

// route is group's entry in the route cache, added if missing; it stays valid until the next one is added.
func (r *Router) route(group uint64) *route {
	k, ok := r.cached[group]
	if !ok {
		k = len(r.routes)
		r.cached[group] = k
		r.routes = append(r.routes, route{group: group})
	}
	return &r.routes[k]
}

// Led takes node as group's leader in term, as an owner's ask to re-register names it: a leader
// that stopped answers no NotLeader to redirect the router, and an owner evicts a session that
// does not re-register within a lease. Unless term is older than the cache's, each of group's
// Reads in flight to another node, or held for an election, goes again to node at once: a stopped
// node keeps its connections and holds what it was sent, and the asker, a leader, may gain its
// lease well before the election wait ends. A Read changes nothing, so its first answer settles it.
func (r *Router) Led(ctx *core.Context, group, term uint64, node uint32, out *RouterOutput) {
	c := r.route(group)
	if term < c.term {
		return
	}
	if term > c.term || !c.known {
		c.term, c.node, c.known = term, node, true
	}
	for i := range r.flights {
		if f := &r.flights[i]; f.read != nil && f.group == group && (f.parked || f.node != c.node) {
			f.parked = false
			r.send(ctx, i, out)
		}
	}
}

// Txn sends t, which stays the caller's and unchanged until an Answer under token settles it, to
// its group's leader, or refuses it with Route's error before sending anything.
func (r *Router) Txn(ctx *core.Context, t *Txn, token uint64, out *RouterOutput) error {
	if _, ok := r.at[token]; ok {
		return ErrTokenInFlight
	}
	g, err := r.m.Route(t)
	if err != nil {
		return err
	}
	r.fly(ctx, flight{token: token, group: g, node: noNode, txn: t}, out)
	return nil
}

// Read sends rd, which stays the caller's and unchanged until a ReadAnswer under token settles
// it, to its group's leader, or refuses it with its Scan error or RouteScan's before sending
// anything.
func (r *Router) Read(ctx *core.Context, rd *Read, token uint64, out *RouterOutput) error {
	return r.read(ctx, rd, token, false, out)
}

// ReadLater is Read, held for an election wait before it is sent, as after a final error.
func (r *Router) ReadLater(ctx *core.Context, rd *Read, token uint64, out *RouterOutput) error {
	return r.read(ctx, rd, token, true, out)
}

func (r *Router) read(ctx *core.Context, rd *Read, token uint64, later bool, out *RouterOutput) error {
	if _, ok := r.at[token]; ok {
		return ErrTokenInFlight
	}
	if err := rd.check(); err != nil {
		return err
	}
	g, err := r.m.RouteScan(rd.Start, rd.End)
	if err != nil {
		return err
	}
	f := flight{token: token, group: g, node: noNode, read: rd}
	if later {
		r.at[token] = len(r.flights)
		r.flights = append(r.flights, f)
		r.park(ctx, &r.flights[len(r.flights)-1], out)
		return nil
	}
	r.fly(ctx, f, out)
	return nil
}

func (r *Router) fly(ctx *core.Context, f flight, out *RouterOutput) {
	r.at[f.token] = len(r.flights)
	r.flights = append(r.flights, f)
	r.send(ctx, len(r.flights)-1, out)
}

// Answer takes a node's answer to a Txn sent: a NotLeader updates the route cache of the Txn's
// group and resends the Txn, which no replica proposed, and any other answer is final. An answer
// to no Txn in flight, or to one held for an election, is dropped.
func (r *Router) Answer(ctx *core.Context, a *Answer, out *RouterOutput) {
	if i, ok := r.answered(ctx, a.Token, a.Err, false, out); ok {
		r.finish(i, a, out)
	}
}

// ReadAnswer takes a node's answer to a Read sent, as Answer takes a Txn's.
func (r *Router) ReadAnswer(ctx *core.Context, a *ReadAnswer, out *RouterOutput) {
	if i, ok := r.answered(ctx, a.Token, a.Err, true, out); ok {
		r.finishRead(i, a, out)
	}
}

// answered resends the flight under token, a Read's if read, after a NotLeader, holds a Read
// refused ErrGrace, or either refused ErrBehind or never sent as this node had no buffer for it, for the timer, or returns its index when err is final; it drops an answer to
// no such flight in flight, but for a held Read's that another copy of it got. A Read's NotLeader of an earlier term than the cached leader it
// went to leads in left its node before that node led, or came from where the Read went before: the route stays, and the Read goes to that leader
// again, as no other copy may be under way. It cannot go round: a node sent a copy as a term's leader answers in no earlier term. Term 0 is a node that hosts no replica.
func (r *Router) answered(ctx *core.Context, token uint64, err error, read bool, out *RouterOutput) (int, bool) {
	i, ok := r.at[token]
	if !ok || (r.flights[i].read != nil) != read || r.flights[i].parked && (!read || err != nil) {
		return 0, false
	}
	nl, ok := err.(NotLeader)
	if read && err == ErrGrace || err == ErrBehind || errors.Is(err, core.ErrPoolExhausted) {
		r.park(ctx, &r.flights[i], out)
		return 0, false
	}
	if !ok {
		return i, true
	}
	f := &r.flights[i]
	c := r.route(f.group)
	if read && c.known && c.node == f.node && nl.Term != 0 && nl.Term < c.term {
		r.send(ctx, i, out)
		return 0, false
	}
	// The cached leader saying it does not lead is newer than the cache, even within its term.
	if c.known && c.node == f.node {
		c.known = false
	}
	if nl.Term > c.term || nl.Term == c.term && !c.known {
		c.term, c.node, c.known = nl.Term, nl.Node, nl.Leader != 0
	}
	r.send(ctx, i, out)
	return 0, false
}

// OnEvent handles the router's timer, which resends the Txns and Reads held for an election, and
// a lost peer, which fails the Txns sent to it as dropped, since each may or may not have
// applied, holds the Reads sent to it for an election, since a Read changes nothing, and is
// forgotten as the leader of every group.
func (r *Router) OnEvent(ctx *core.Context, ev *core.Event, out *RouterOutput) {
	switch {
	case ev.Kind == core.EvTimer && ev.Timer == r.timer:
		r.armed = false
		for i := range r.flights {
			if r.flights[i].parked {
				r.flights[i].parked = false
				r.send(ctx, i, out)
			}
		}
	case ev.Kind == core.EvPeerLost:
		for i := range r.routes {
			if c := &r.routes[i]; c.known && c.node == ev.Peer.Node {
				c.known = false
			}
		}
		for i := len(r.flights) - 1; i >= 0; i-- {
			switch f := &r.flights[i]; {
			case f.parked || f.node != ev.Peer.Node:
			case f.read != nil:
				r.park(ctx, f, out)
			default:
				r.finish(i, &Answer{Token: f.token, Result: Result{FailedCheck: -1}, Err: raft.ErrProposalDropped}, out)
			}
		}
	}
}

// send sends flight i to its group's cached leader, or to its next voter in turn when none is
// known and the Txn has not yet been tried on a guess since the last election wait, or parks it.
func (r *Router) send(ctx *core.Context, i int, out *RouterOutput) {
	f := &r.flights[i]
	c := r.route(f.group)
	switch {
	case c.known:
		f.node = c.node
	case f.node == noNode:
		var voters []Replica
		if k := r.m.index(f.group); k >= 0 {
			voters = r.m.Groups[k].Voters
		}
		if len(voters) == 0 {
			r.park(ctx, f, out)
			return
		}
		f.node = voters[c.guesses%len(voters)].Node
		c.guesses++
	default:
		r.park(ctx, f, out)
		return
	}
	out.Sends = append(out.Sends, Send{Token: f.token, Group: f.group, Node: f.node, Txn: f.txn, Read: f.read})
}

func (r *Router) park(ctx *core.Context, f *flight, out *RouterOutput) {
	f.parked, f.node = true, noNode
	r.arm(ctx.Now+electionWait, out)
}

func (r *Router) arm(at core.Tick, out *RouterOutput) {
	if !r.armed {
		r.armed = true
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: r.timer, At: at})
	}
}

// noNode marks a flight not yet sent since it was routed or parked.
const noNode = ^uint32(0)

// finish hands a's copy out as flight i's final answer and forgets the flight.
func (r *Router) finish(i int, a *Answer, out *RouterOutput) {
	out.Answers = append(out.Answers, *a)
	r.forget(i)
}

// finishRead hands a's copy out as Read flight i's final answer and forgets the flight.
func (r *Router) finishRead(i int, a *ReadAnswer, out *RouterOutput) {
	out.Reads = append(out.Reads, *a)
	r.forget(i)
}

func (r *Router) forget(i int) {
	delete(r.at, r.flights[i].token)
	last := len(r.flights) - 1
	if i != last {
		r.flights[i] = r.flights[last]
		r.at[r.flights[i].token] = i
	}
	r.flights = r.flights[:last]
}
