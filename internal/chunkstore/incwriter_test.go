package chunkstore

import (
	"maps"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// view is the placement table session's client holds and the floor its writes name. The first
// writer, cut off from the control plane until its lease ended, hears of no table published since
// its fence; the next holder names the version whose acknowledgment freed the lock, since a disk
// marked down then may lead again before its store holds the fence.
func (r *readRun) view(session uint64) (tbl *Table, floor uint64) {
	if session == 1 && r.last != nil {
		return r.last, 0
	}
	return &r.d.table, r.d.sessions.Version
}

// incWriter is one incarnation of a client session, writing blocks and parts of blocks of two
// chunks of every PG with up to 6 writes without a final answer: the first stops at stop, the
// second starts at start with a hello to every node and the first's unanswered writes. A write
// refused, or unanswered for abandonAfter, is sent again under its request ID, and every write
// names the lowest request ID the writer holds no final answer to.
type incWriter struct {
	r       *readRun
	rng     *core.Rand
	session uint64
	inc     uint64
	start   core.Tick
	stop    core.Tick
	at      map[core.RequestID]core.Tick
	ops     map[core.RequestID]faultOp
	reissue []faultOp
	hello   bool
	// idle is when a writer that found its write's PG with no primary tries again.
	idle core.Tick
}

// resendRefusedAfter is how long the writer waits to send a refused write again.
const resendRefusedAfter = 100_000

// due is the lowest request ID to send again now, and outstanding the writes with no final answer.
func (w *incWriter) due(now core.Tick) (id core.RequestID, outstanding int) {
	c := w.r.d.rcluster
	for k, at := range w.at {
		rp, done := c.cl.replies[k]
		if done && final(rp.Status) {
			delete(w.at, k)
			continue
		}
		outstanding++
		if (now-at >= abandonAfter || done && now-at >= resendRefusedAfter) && (id == 0 || k < id) {
			id = k
		}
	}
	return id, outstanding
}

func (w *incWriter) Ready() bool {
	now := w.r.d.rcluster.s.Time()
	if now < w.start || now >= w.stop || now < w.idle {
		return false
	}
	id, out := w.due(now)
	return id != 0 || out < 6
}

func (w *incWriter) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := w.r.d.rcluster
	if !w.hello {
		w.hello = true
		for n := range c.reps {
			c.nextID++
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(n)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendHello(nil, &Hello{ID: c.nextID, Session: w.session, Incarnation: w.inc})))
			acts = append(acts, a)
		}
	}
	id, _ := w.due(c.s.Time())
	if id == 0 && len(w.at) > 0 && c.nextID+1-slices.Min(slices.Collect(maps.Keys(w.at))) > RequestWindow {
		w.idle = c.s.Time() + 1_000
		return acts
	}
	var op faultOp
	switch {
	case id != 0:
		op = w.ops[id]
	case len(w.reissue) > 0:
		op, w.reissue = w.reissue[0], w.reissue[1:]
	default:
		pg := core.PGID{Pool: testPool, Index: uint32(w.rng.Below(4))}
		op = faultOp{c: chunkIn(pg, 4, uint32(w.rng.Below(2))), off: uint32(w.rng.Below(4)) * core.BlockSize, n: core.BlockSize}
		if w.rng.Chance(1, 4) {
			op.off, op.n = uint32(w.rng.Below(4*core.BlockSize-300)), 1+uint32(w.rng.Below(300))
		}
		op.data = make([]byte, op.n)
		for i := range op.data {
			op.data[i] = byte(w.rng.Below(255) + 1)
		}
	}
	pg := core.PGID{Pool: testPool, Index: core.PGIndexOf(op.c.Hash(), 4)}
	tbl, floor := w.r.view(w.session)
	_, e := tbl.entry(pg)
	lead, ok := e.primary()
	if !ok {
		w.idle = c.s.Time() + 1_000
		return acts
	}
	if id == 0 {
		c.nextID++
		id = c.nextID
		w.ops[id] = op
		w.r.writes[id] = incWrite{inc: w.inc, chunk: op.c}
	} else if b, ok := c.cl.sent[id]; ok {
		c.cl.detach(b)
		ctx.Pool.Free(b)
	}
	delete(c.cl.replies, id)
	w.at[id] = c.s.Time()
	oldest := slices.Min(slices.Collect(maps.Keys(w.at)))
	if f := w.r.fill; f != nil && len(f.at) > 0 {
		oldest = min(oldest, f.oldest())
	}
	u := Update{Kind: KindWrite, ID: id, Oldest: uint64(oldest), PG: PGFields{Epoch: tbl.Epoch, PG: pg, Interval: e.Interval}, Session: w.session, Incarnation: w.inc, Floor: floor, Chunk: op.c, Off: op.off, Len: op.n}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	buf, err := ctx.Pool.AllocZeroed(dataBytes(op.off, op.n))
	if err != nil {
		panic(err)
	}
	copy(ctx.Pool.Bytes(buf)[op.off%core.BlockSize:], op.data)
	a.Msg.Buf = buf
	c.cl.sent[id] = buf
	return append(acts, a)
}
