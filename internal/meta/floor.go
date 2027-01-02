package meta

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// ErrBehind answers a Txn or Read a leader has no room to hold until its session table or its
// group's floor reaches the message's; the router sends it again.
var ErrBehind = errors.New("meta: the leader's session table is behind the request's floor")

// Sender is who sent a Txn: the cluster's own, as a purger, the control plane or the CLI, which no
// session's end stops, or a mount under Session, in its start Inc, whose sessions table's floor is
// Floor: the leader takes the Txn only once its own table is as new, and refuses it if that shows
// the session fenced or a newer start. Opens is the open a mount's CREATE asks for with the Txn.
type Sender struct {
	Mount               bool
	Session, Inc, Floor uint64
	Opens               Opens
}

// Opens is the file a Txn makes that its sender's Mount opens with it, or none with no Inode.
type Opens struct {
	Mount, Volume uint32
	Inode         uint64
}

const (
	senderLen = 3 * 8
	opensLen  = 2*4 + 8
)

func (s *Sender) len() int {
	switch {
	case !s.Mount:
		return 1
	case s.Opens.Inode == 0:
		return 1 + senderLen
	}
	return 1 + senderLen + opensLen
}

func appendSender(dst []byte, s *Sender) []byte {
	if !s.Mount {
		return append(dst, 0)
	}
	form := byte(1)
	if s.Opens.Inode != 0 {
		form = 2
	}
	dst = le.AppendUint64(le.AppendUint64(le.AppendUint64(append(dst, form), s.Session), s.Inc), s.Floor)
	if form == 2 {
		dst = le.AppendUint64(le.AppendUint32(le.AppendUint32(dst, s.Opens.Mount), s.Opens.Volume), s.Opens.Inode)
	}
	return dst
}

func decodeSender(b []byte, s *Sender) ([]byte, error) {
	*s = Sender{}
	switch {
	case len(b) > 0 && b[0] == 0:
		return b[1:], nil
	case len(b) <= senderLen || b[0] > 2 || b[0] == 2 && len(b) <= senderLen+opensLen:
		return nil, ErrMalformed
	}
	*s = Sender{Mount: true, Session: le.Uint64(b[1:]), Inc: le.Uint64(b[9:]), Floor: le.Uint64(b[17:])}
	if b[0] == 2 {
		o := b[1+senderLen:]
		if s.Opens = (Opens{Mount: le.Uint32(o), Volume: le.Uint32(o[4:]), Inode: le.Uint64(o[8:])}); s.Opens.Inode == 0 {
			return nil, ErrMalformed
		}
	}
	if s.Session == 0 {
		return nil, ErrMalformed
	}
	return b[s.len():], nil
}

// floorKey is, in each group's state, the version of the session table every leader of the group
// must hold: the newest a leader held as it took a message whose floor was above the last. Only
// the group's leader writes it, so a term's leader knows it once an entry of its term applied.
var floorKey, _ = AppendKey(nil, &Key{Space: SpaceVolume, Tag: VolumeFloor})

// IsGroupKey reports whether key is one of the records a group keeps of itself, its load or its
// floor, which a restore of an export that holds them leaves out: the group is another, and the
// cluster's session table may be younger than the floor.
func IsGroupKey(key []byte) bool { return bytes.Equal(key, loadKey) || bytes.Equal(key, floorKey) }

// maxHeldBytes is how much of the pool the messages a server holds may keep: a block for each of
// ServerHeld small Txns, as routers send a new leader at once what they held through its election.
const maxHeldBytes = ServerHeld * core.BlockSize

// heldMsg is a Txn or Read message a leader holds until its table and its group's floor reach
// floor, and when a call for its group last looked at it.
type heldMsg struct {
	ev    core.Event
	group uint64
	floor uint64
	read  bool
	seen  core.Tick
}

// floorPlants are bugs a test plants: a leader that takes a fenced session's Txn, one that takes a
// message its table is behind, one that logs no floor, and one that answers a Read before the
// floor it logged applied.
type floorPlants struct {
	notRefused, skipped, notLogged, readUnsettled bool
}

// Behind is a leader that waits for a session table: its group, the version it wants, and since when.
type Behind struct {
	Group, Want uint64
	Since       core.Tick
}

// Behind is the groups whose leader here waits for a session table newer than the one it holds.
func (sv *Server) Behind(dst []Behind) []Behind {
	for i := range sv.reg.owners {
		if o := &sv.reg.owners[i]; o.behind.Want != 0 {
			dst = append(dst, o.behind)
		}
	}
	return dst
}

// settle reads the group's floor once an entry of o's term applied, and reports whether it did.
func (o *ownership) settle(s *Shard) bool {
	if !o.settled && s.raft.TermCommitted() {
		if v, ok := s.state.tree.Get(floorKey); ok && len(v) == 8 {
			o.floor = binary.BigEndian.Uint64(v)
		}
		o.settled = true
	}
	return o.settled
}

// takes reports whether o's leader may take a message of floor, or answer it if a read: it asks for
// a table, once per ReclaimGap, while the one it holds is behind.
func (g *registry) takes(o *ownership, floor uint64, read bool, now core.Tick, p *floorPlants) bool {
	want := max(floor, o.floor)
	if want > g.sess.Version && !p.skipped {
		if o.behind.Want == 0 {
			o.behind.Group, o.behind.Since = o.group, now
		}
		o.behind.Want = max(o.behind.Want, want)
		if g.fetch == 0 && (o.fetched == 0 || now-o.fetched >= ReclaimGap) {
			g.asks++
			g.fetch, o.fetched = g.asks, now
		}
		return false
	}
	if o.behind.Want <= g.sess.Version {
		o.behind = Behind{}
	}
	if floor > max(o.floor, o.logging) && !p.notLogged && !p.skipped {
		o.raise = true
	}
	return !read || floor <= o.floor || p.notLogged || p.skipped || p.readUnsettled
}

// raiseFloor proposes the version of the leader's session table as its group's floor, if a message
// it took or holds asked for one: a run of raises that came together makes one entry.
func (sv *Server) raiseFloor(o *ownership, submit func(*Txn, uint64) error) {
	if !o.raise {
		return
	}
	v := sv.reg.sess.Version
	sv.next++
	token := ServerToken | sv.next
	sv.ft.Ops = append(sv.ft.Ops[:0], Put(floorKey, binary.BigEndian.AppendUint64(nil, v)))
	if submit(&sv.ft, token) == nil {
		o.raise, o.logging, o.floorToken = false, v, token
	}
}

// floorAnswered takes a, the answer of a floor's entry, and reports whether it is one.
func (g *registry) floorAnswered(a *Answer) bool {
	for i := range g.owners {
		o := &g.owners[i]
		if o.floorToken != a.Token {
			continue
		}
		if a.Err == nil {
			o.floor = o.logging
		}
		o.logging, o.floorToken = 0, 0
		return true
	}
	return false
}

// refuses is ErrFenced for a Txn of a mount whose session the leader's table shows gone, or whose
// start it shows followed by another.
func (g *registry) refuses(s *Sender, p *floorPlants) error {
	t := chunkstore.SessionTable{Next: g.sess.Next, Live: g.sess.Live, Incs: g.sess.Incs}
	if s.Mount && (t.Fenced(s.Session) || t.Older(s.Session, s.Inc)) && !p.notRefused {
		return ErrFenced
	}
	return nil
}

// bufBytes is how much of pool m holds.
func bufBytes(pool core.BufPool, m *core.Msg) int {
	if m.Buf == core.NoBuf {
		return 0
	}
	return len(pool.Bytes(m.Buf))
}

// hold keeps ev, or reports that it has no room to.
func (sv *Server) hold(ctx *core.Context, ev *core.Event, group, floor uint64, read bool) bool {
	size := bufBytes(ctx.Pool, &ev.Msg)
	if len(sv.behind) >= sv.Held || sv.heldBytes+size > maxHeldBytes {
		return false
	}
	sv.heldBytes += size
	sv.behind = append(sv.behind, heldMsg{ev: *ev, group: group, floor: floor, read: read, seen: ctx.Now})
	return true
}

// admits reports whether sv.t, which ev brought, is held until s's leader may take it, or why it is
// refused. A replica that does not lead says so as it is asked to propose.
func (sv *Server) admits(ctx *core.Context, ev *core.Event, group uint64, s *Shard) (held bool, err error) {
	if s == nil || sv.Ctl {
		return false, nil
	}
	o := sv.reg.own(s)
	switch {
	case o == nil:
		return false, nil
	case o.settle(s) && sv.reg.takes(o, sv.t.From.Floor, false, ctx.Now, &sv.fplant):
		return false, sv.reg.refuses(&sv.t.From, &sv.fplant)
	case sv.hold(ctx, ev, group, sv.t.From.Floor, false):
		return true, nil
	}
	return false, ErrBehind
}

// unhold serves, a Txn by serve, the messages held for group, whose replica here is s, that no longer
// wait, all of them once s does not lead, and refuses those of a group no call came for in an
// election wait, whose replica is gone.
func (sv *Server) unhold(ctx *core.Context, group uint64, s *Shard, acts []core.Action, serve func(*heldMsg, *Shard, []core.Action) []core.Action) []core.Action {
	if len(sv.behind) == 0 {
		return acts
	}
	var o *ownership
	if s != nil {
		o = sv.reg.own(s)
	}
	sv.ready = sv.ready[:0]
	keep := sv.behind[:0]
	for _, h := range sv.behind {
		switch {
		case h.group != group && ctx.Now-h.seen < electionWait:
			keep = append(keep, h)
		case h.group == group && o != nil && (!o.settle(s) || !sv.reg.takes(o, h.floor, h.read, ctx.Now, &sv.fplant)):
			h.seen = ctx.Now
			keep = append(keep, h)
		default:
			sv.ready = append(sv.ready, h)
		}
	}
	sv.behind = keep
	for i := range sv.ready {
		h, at := &sv.ready[i], s
		sv.heldBytes -= bufBytes(ctx.Pool, &h.ev.Msg)
		if h.group != group {
			at = nil
		}
		if h.read {
			acts = sv.ServeRead(ctx, &h.ev, at, acts)
		} else {
			acts = serve(h, at, acts)
		}
	}
	return acts
}
