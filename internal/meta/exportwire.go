package meta

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"go.etcd.io/raft/v3"
)

// An export reads a group as of one applied index in steps: the first step, which only the leader
// answers under its lease read, opens a point-in-time view of the replica's state under the View
// ID the exporter drew, and every step reads the next MaxScanBytes of that view from Start. A view
// closes once a step reads its last key, or once no step read it for ExportIdle; at most
// MaxExportViews are open per replica.
const (
	KindExport       byte = 0x57
	KindExportAnswer byte = 0x58
)

// ExportIdle is how long a view stays open with no step reading it.
const ExportIdle = core.Tick(60_000_000)

// MaxExportViews is how many views a replica holds open at once; an export past it is refused
// ErrOverloaded.
const MaxExportViews = 4

// ExportRead is an export's step: its view and the key to read from.
type ExportRead struct {
	View  uint64
	Start []byte
}

// ExportAnswer is a step's answer: the applied index the view holds, the next pairs, whether more
// follow, and Gone for a view that closed, so the export starts the group again; or Err.
type ExportAnswer struct {
	Token uint64
	Index uint64
	KVs   []KV
	More  bool
	Gone  bool
	Err   error
}

// errNoLease is an export's first step on a replica that may not open its view.
var errNoLease = errors.New("meta: not the leader under its lease")

// exportView is an open view: its ID, the index it holds and when a step last read it.
type exportView struct {
	id, index uint64
	read      core.Tick
	view      *lsm.View
}

// EncodeExportRead writes r, sent to group under token, into msg, or returns ErrTooLarge or the pool's error.
func EncodeExportRead(pool core.BufPool, group, token uint64, r *ExportRead, msg *core.Msg) error {
	if len(r.Start) > MaxKey+1 {
		return ErrTooLarge
	}
	body := appendBytes(binary.AppendUvarint(nil, r.View), r.Start)
	return encodeBody(pool, group, KindExport, token, body, msg)
}

// DecodeExportRead decodes a step into r, its Start aliasing msg's bytes; ErrMalformed for one
// that does not decode.
func DecodeExportRead(pool core.BufPool, msg *core.Msg, r *ExportRead) error {
	b, err := msgBody(pool, KindExport, msg)
	if err != nil {
		return err
	}
	d := decoder{b: b}
	r.View, r.Start = d.uvarint(), d.bytes()
	if d.bad || len(d.b) != 0 || len(r.Start) > MaxKey+1 {
		return ErrMalformed
	}
	return nil
}

// EncodeExportAnswer writes a, about a step of group, into msg, or returns the pool's error.
func EncodeExportAnswer(pool core.BufPool, group uint64, a *ExportAnswer, msg *core.Msg) error {
	code := errCode(a.Err)
	body := []byte{code}
	switch code {
	case codeNotLeader:
		nl := a.Err.(NotLeader)
		body = le.AppendUint64(le.AppendUint32(le.AppendUint64(le.AppendUint64(body, nl.Group), nl.Leader), nl.Node), nl.Term)
	case 0:
		var flags byte
		if a.More {
			flags |= 1
		}
		if a.Gone {
			flags |= 2
		}
		body = binary.AppendUvarint(binary.AppendUvarint(append(body, flags), a.Index), uint64(len(a.KVs)))
		for _, kv := range a.KVs {
			body = appendBytes(appendBytes(body, kv.Key), kv.Value)
		}
	}
	return encodeBody(pool, group, KindExportAnswer, a.Token, body, msg)
}

// DecodeExportAnswer decodes an answer into a, reusing its KVs, whose keys and values alias msg's
// bytes; ErrMalformed for one that does not decode or that no EncodeExportAnswer gives.
func DecodeExportAnswer(pool core.BufPool, msg *core.Msg, a *ExportAnswer) error {
	b, err := msgBody(pool, KindExportAnswer, msg)
	if err != nil {
		return err
	}
	_, _, token, _ := Peek(msg)
	if len(b) == 0 || int(b[0]) >= len(wireErrs) {
		return ErrMalformed
	}
	*a = ExportAnswer{Token: token, KVs: a.KVs[:0], Err: wireErrs[b[0]]}
	switch b[0] {
	case codeNotLeader:
		if len(b) != 1+notLeaderLen {
			return ErrMalformed
		}
		b = b[1:]
		a.Err = NotLeader{Group: le.Uint64(b), Leader: le.Uint64(b[8:]), Node: le.Uint32(b[16:]), Term: le.Uint64(b[20:])}
		return nil
	case 0:
	default:
		if len(b) != 1 {
			return ErrMalformed
		}
		return nil
	}
	d := decoder{b: b[1:]}
	flags := d.byte()
	a.Index = d.uvarint()
	count := d.uvarint()
	if d.bad || flags > 3 || count > uint64(len(d.b))/2 {
		return ErrMalformed
	}
	a.More, a.Gone = flags&1 != 0, flags&2 != 0
	for range count {
		k, v := d.bytes(), d.bytes()
		if d.bad || len(k) == 0 || len(k) > MaxKey || len(v) > MaxValue {
			return ErrMalformed
		}
		a.KVs = append(a.KVs, KV{Key: k, Value: v})
	}
	if len(d.b) != 0 {
		return ErrMalformed
	}
	return nil
}

// ServeExport takes ev, an export's step, and answers it from s, the replica of its group Peek
// names, or nil when the node hosts none; it frees the message's buffer.
func (sv *Server) ServeExport(ctx *core.Context, ev *core.Event, s *Shard, acts []core.Action) []core.Action {
	group, _, token, ok := Peek(&ev.Msg)
	var r ExportRead
	err := DecodeExportRead(ctx.Pool, &ev.Msg, &r)
	a := ExportAnswer{Token: token}
	switch {
	case !ok:
	case err != nil:
	case s == nil:
		err = NotLeader{Group: group}
	case s.halted != 0:
		err = ErrHalted
	default:
		if err = s.state.exportStep(ctx, &r, &a, &sv.scan, func() bool { return sv.serves(ctx, s) }); err == errNoLease {
			err = s.notLeader()
		}
	}
	if ok {
		a.Err = err
		out := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if EncodeExportAnswer(ctx.Pool, group, &a, &out.Msg) != nil {
			a = ExportAnswer{Token: token, Err: raft.ErrProposalDropped}
			_ = EncodeExportAnswer(ctx.Pool, group, &a, &out.Msg)
		}
		acts = append(acts, out)
	}
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	return acts
}

// exportStep answers step r into a, its pairs held in out, from the view it names, opening it at
// the applied index when r starts the export and leads says the replica may; a step for no open
// view past the start is Gone, and an open the replica may not answer errNoLease.
func (s *State) exportStep(ctx *core.Context, r *ExportRead, a *ExportAnswer, out *ScanResult, leads func() bool) error {
	i := -1
	for j := range s.views {
		if s.views[j].id == r.View {
			i = j
		}
	}
	switch {
	case i < 0 && len(r.Start) != 0:
		a.Gone = true
		return nil
	case i < 0 && !leads():
		return errNoLease
	case i < 0 && len(s.views) == MaxExportViews:
		return ErrOverloaded
	case i < 0:
		s.views = append(s.views, exportView{id: r.View, index: s.applied, view: s.tree.View()})
		i = len(s.views) - 1
	}
	v := &s.views[i]
	v.read = ctx.Now
	a.Index = v.index
	start := r.Start
	if bytes.Compare(start, userStart) < 0 {
		start = userStart
	}
	out.KVs, out.buf = out.KVs[:0], out.buf[:0]
	v.view.Iter(&s.it)
	s.it.SetUpperBound(nil)
	for ok := s.it.SeekGE(start); ok; ok = s.it.Next() {
		k, val := s.it.Key(), s.it.Value()
		if len(out.buf)+len(k)+len(val) > MaxScanBytes {
			a.More = true
			break
		}
		off := len(out.buf)
		out.buf = append(append(out.buf, k...), val...)
		kl, n := off+len(k), len(out.buf)
		out.KVs = append(out.KVs, KV{Key: out.buf[off:kl:kl], Value: out.buf[kl:n:n]})
	}
	a.KVs = out.KVs
	if !a.More {
		s.closeView(i)
	}
	return nil
}

// expireViews closes the views no step read for ExportIdle.
func (s *State) expireViews(now core.Tick) {
	for i := len(s.views) - 1; i >= 0; i-- {
		if now-s.views[i].read > ExportIdle {
			s.closeView(i)
		}
	}
}

func (s *State) closeView(i int) {
	s.views[i].view.Close()
	s.views = append(s.views[:i], s.views[i+1:]...)
}

// closeViews closes every view, as the state closes.
func (s *State) closeViews() {
	for len(s.views) > 0 {
		s.closeView(len(s.views) - 1)
	}
}
