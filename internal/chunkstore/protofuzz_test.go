package chunkstore

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invIllegal = "an illegal client message never changes committed state or another client's view"
	invLegal   = "a legal sequence never gets an error the spec does not allow"
)

// The fuzzer's sessions: fuzzLive lives all run, fuzzFenced is fenced with session 1, and fuzzOld
// says hello as incarnation 2 and writes as 1. Only its writes illegal wherever they arrive carry
// poison bytes.
const (
	fuzzLive   = 3
	fuzzFenced = 4
	fuzzOld    = 5
	poison     = 0xee
	// fuzzIDs is the fuzzer's first request ID, past the run's other clients', since the run's
	// checks know a request by its ID alone.
	fuzzIDs = 7 * clientIDSpan
)

// fuzzKind is what a fuzzer's request is: a legal write or read, an illegal write, or a write
// illegal only where its primary's state says so: one of an older incarnation than the newest its
// primary's store has seen, or one tagged with an interval before its primary's term.
type fuzzKind uint8

const (
	fuzzWrite fuzzKind = iota + 1
	fuzzRead
	fuzzWrongPG
	fuzzForgedEpoch
	fuzzAltered
	fuzzMalformed
	fuzzForged
	fuzzOldInc
	fuzzStale
)

func (k fuzzKind) poison() bool { return k >= fuzzWrongPG && k <= fuzzForged }

// fuzzReq is a request the fuzzer sent, with its answer so far.
type fuzzReq struct {
	kind  fuzzKind
	note  string
	u     Update
	data  []byte
	at    core.Tick
	done  bool
	final bool
	seen  bool
	ok    uint64
}

// fuzzer is a chunk client with none of the chunk client's discipline: on a client node of its own,
// it says hello, writes and reads chunks 2 and 3 of every PG as its sessions fuzzLive and
// fuzzFenced, legally as its table (the authority's newest) gives, and sends what no legal client
// sends: a chunk under a PG its hash does not map to, a write tagged with an epoch and interval
// the authority never issued, a write resent under its ID with other bytes after its OK, write
// frames cut short, with bytes after them or with a data buffer a block short, writes naming an
// Oldest above their ID or past RequestWindow, a session the table never issued, a Floor above
// the table, an incarnation older than its hello's or an older table's interval, and client
// frames of the wire decoder's corpus mutated until they no longer decode. It sends a legal write
// or read unanswered for abandonAfter again, and stops mid-protocol, its requests unanswered, 8 s
// after its faults end: quiet, when the run stops drawing faults, or until, when the last fault
// drawn before quiet ends after it; so a run whose faults left no lease or interval standing long
// enough to serve a read still meets a settled cluster. calls
// are its legal writes and reads, each answered by the run's end if sent before its faults
// stopped; the others are illegal, judged by invIllegal whether answered or not.
type fuzzer struct {
	t       *testing.T
	r       *readRun
	rng     *core.Rand
	node    core.NodeID
	next    core.Tick
	quiet   core.Tick
	calls   sim.Calls
	id      core.RequestID
	hello   bool
	reqs    map[core.RequestID]*fuzzReq
	corpus  [][]byte
	sent    []core.IOBuf
	illegal error
	legal   error
}

// newFuzzer adds the fuzzer to r, a fenced read run, giving it its sessions and registering its
// invariants.
func newFuzzer(t *testing.T, r *readRun) *fuzzer {
	c := r.d.rcluster
	quiet := c.s.Time() + 30_000_000
	fz := &fuzzer{t: t, r: r, rng: r.rng.Fork(), reqs: map[core.RequestID]*fuzzReq{}, quiet: quiet, id: fuzzIDs}
	for _, w := range wireCases() {
		if b := encodeMsg(w.msg); len(b) <= core.MaxInlineMsg && slices.Contains([]Kind{KindHello, KindWrite, KindPunch, KindRead}, Kind(b[1])) {
			fz.corpus = append(fz.corpus, b)
		}
	}
	c.sessions = SessionTable{Next: fuzzOld + 1, Live: []uint64{1, 2, fuzzLive, fuzzFenced, fuzzOld}}
	for n := range c.reps {
		c.reps[n].Store().SetSessions(c.sessions)
	}
	c.s.AddNode(sim.DefaultClock, nil, func(sn *sim.Node) { fz.node = sn.Start(fz, nil) })
	c.s.Node(fz.node.Node).AddActor(fz.node, fz)
	pass := c.onPass
	c.onPass = func(d int, acts []core.Action) {
		pass(d, acts)
		fz.ordered(d)
	}
	c.inv.Record(invIllegal, &fz.illegal)
	c.inv.Register(invLegal, func() error {
		if !r.ended {
			return fz.legal
		}
		// A fault drawn before quiet ends at until.
		return cmp.Or(fz.legal, fz.atEnd(), fz.calls.Unanswered(max(fz.quiet, r.until)))
	})
	return fz
}

// ordered reports an illegal write node d's primary ordered, judged when it first sees it ordered:
// an older incarnation's against its store's newest, and an older table's against its term.
func (fz *fuzzer) ordered(d int) {
	rep := fz.r.d.reps[d]
	for _, v := range rep.vers {
		q := fz.reqs[v.u.ID]
		if v.recover || !v.ordered || q == nil || q.seen || v.u.Session != q.u.Session || v.u.Chunk != q.u.Chunk {
			continue
		}
		q.seen = true
		l := rep.lead(v.u.PG.PG)
		switch {
		case q.kind == fuzzWrite, q.kind == fuzzOldInc && v.u.Incarnation >= rep.st.sessions[fuzzOld], q.kind == fuzzStale && (l < 0 || v.u.PG.Interval >= rep.leads[l].since):
		default:
			fz.illegal = cmp.Or(fz.illegal, fmt.Errorf("node %d ordered the fuzzer's %s write %d of %v as %#x", d, q, v.u.ID, v.u.Chunk, v.u.Version))
		}
	}
}

// atEnd reports, once the run ended, a message a running replica has kept parked for a table past
// parkFor and the retry that refuses or drops it, a legal write still parked, or a run in which no
// legal write was answered OK or no read served.
func (fz *fuzzer) atEnd() error {
	ok, read := false, false
	for _, q := range fz.reqs {
		ok = ok || q.kind == fuzzWrite && q.ok != 0
		read = read || q.kind == fuzzRead && q.final
	}
	for d, rep := range fz.r.d.reps {
		nd := fz.r.d.s.Node(uint32(d))
		for _, p := range rep.parked {
			switch q, now := fz.reqs[p.id], nd.Context().Now; {
			case p.ask == 0 && now-p.at > parkFor+2*RetryAfter && nd.Up():
				return fmt.Errorf("node %d keeps kind %d request %d from %v parked for epoch %d since %d, at %d", d, p.kind, p.id, p.peer, p.epoch, p.at, now)
			case p.peer.Node == fz.node.Node && q != nil && q.kind == fuzzWrite:
				return fmt.Errorf("node %d holds the fuzzer's legal write %d parked for epoch %d at the end", d, p.id, p.epoch)
			}
		}
	}
	switch {
	case !ok:
		return errors.New("no legal write of the fuzzer was answered OK")
	case !read:
		return errors.New("no read of the fuzzer was served")
	}
	return nil
}

func (q *fuzzReq) String() string {
	return [...]string{"", "legal", "read", "wrong-PG", "forged-epoch", "altered", "malformed", "forged", "older-incarnation", "older-table"}[q.kind] + q.note
}

func (fz *fuzzer) Ready() bool {
	now := fz.r.d.s.Time()
	return now >= fz.next && now < max(fz.quiet, fz.r.until)+8_000_000
}

func (fz *fuzzer) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := fz.r.d.rcluster
	now := c.s.Time()
	fz.next = now + 2_000 + core.Tick(fz.rng.Below(18_000))
	for _, b := range fz.sent {
		c.s.Detach(fz.node.Node, b)
		ctx.Pool.Free(b)
	}
	fz.sent = fz.sent[:0]
	if !fz.hello {
		fz.hello = true
		for n := range c.reps {
			for _, s := range []uint64{fuzzLive, fuzzFenced, fuzzOld} {
				fz.id++
				a := core.Action{Kind: core.ActNetSend, Peer: c.at(n)}
				a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendHello(nil, &Hello{ID: fz.id, Session: s, Incarnation: 1 + uint64(b2i(s == fuzzOld))})))
				acts = append(acts, a)
			}
		}
	}
	if q := fz.due(now); q != nil && q.kind == fuzzRead {
		return fz.read(acts, q)
	} else if q != nil {
		return fz.send(ctx, acts, q)
	}
	pg := core.PGID{Pool: testPool, Index: uint32(fz.rng.Below(4))}
	ch := chunkIn(pg, 4, 2+uint32(fz.rng.Below(2)))
	switch x := fz.rng.Below(100); {
	case x < 6:
		return fz.malformed(acts, c)
	case x < 12:
		return fz.cut(ctx, acts, ch, c.pgFields(pg))
	case x < 18:
		other := core.PGID{Pool: testPool, Index: (pg.Index + 1 + uint32(fz.rng.Below(3))) % 4}
		return fz.write(ctx, acts, fuzzWrongPG, fuzzLive, ch, c.pgFields(other))
	case x < 22:
		f := c.pgFields(pg)
		f.Epoch, f.Interval = f.Epoch+1000, f.Interval+1000
		return fz.write(ctx, acts, fuzzForgedEpoch, fuzzLive, ch, f)
	case x < 28:
		return fz.forged(ctx, acts, ch, c.pgFields(pg))
	case x < 32:
		return fz.write(ctx, acts, fuzzOldInc, fuzzOld, ch, c.pgFields(pg))
	case x < 36:
		if f, ok := fz.older(pg); ok {
			return fz.write(ctx, acts, fuzzStale, fuzzLive, ch, f)
		}
	case x < 44:
		if q := fz.answered(); q != nil {
			alt := &fuzzReq{kind: fuzzAltered, u: q.u, data: bytes.Repeat([]byte{poison}, len(q.data)), ok: q.ok, final: true}
			alt.u.PG = c.pgFields(q.u.PG.PG)
			return fz.send(ctx, acts, alt)
		}
	case x < 60:
		fz.id++
		q := &fuzzReq{kind: fuzzRead, u: Update{ID: fz.id, PG: c.pgFields(pg), Chunk: ch}}
		if f, ok := fz.older(pg); ok && fz.rng.Chance(1, 3) {
			q.u.PG = f
		}
		return fz.read(acts, q)
	}
	s := uint64(fuzzLive)
	if fz.rng.Chance(1, 4) {
		s = fuzzFenced
	}
	if fz.outstanding(s) >= 6 {
		return acts
	}
	return fz.write(ctx, acts, fuzzWrite, s, ch, c.pgFields(pg))
}

// malformed sends a client frame of the corpus with up to 3 bytes past its kind changed, so that
// it no longer decodes, to a random node.
func (fz *fuzzer) malformed(acts []core.Action, c *rcluster) []core.Action {
	for range 8 {
		b := slices.Clone(fz.corpus[fz.rng.Below(uint64(len(fz.corpus)))])
		for range 1 + fz.rng.Below(3) {
			b[2+fz.rng.Below(uint64(len(b)-2))] = byte(fz.rng.Below(256))
		}
		if fz.rng.Chance(1, 4) {
			b = b[:2+fz.rng.Below(uint64(len(b)-2))]
		}
		if _, err := decodeMsg(b, 0); err == nil {
			continue
		}
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(int(fz.rng.Below(uint64(len(c.reps)))))}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], b))
		return append(acts, a)
	}
	return acts
}

// newWrite is a new write of kind k as session s to chunk ch under f, its bytes poison for a kind
// illegal wherever it arrives.
func (fz *fuzzer) newWrite(k fuzzKind, s uint64, ch core.ChunkID, f PGFields) *fuzzReq {
	q := &fuzzReq{kind: k}
	off, n := uint32(fz.rng.Below(4))*core.BlockSize, uint32(core.BlockSize)
	if fz.rng.Chance(1, 4) {
		off, n = uint32(fz.rng.Below(4*core.BlockSize-300)), 1+uint32(fz.rng.Below(300))
	}
	q.data = make([]byte, n)
	for i := range q.data {
		q.data[i] = byte(1 + fz.rng.Below(poison-1))
		if k.poison() {
			q.data[i] = poison
		}
	}
	fz.id++
	q.u = Update{Kind: KindWrite, ID: fz.id, PG: f, Session: s, Incarnation: 1, Chunk: ch, Off: off, Len: n}
	return q
}

func (fz *fuzzer) write(ctx *core.Context, acts []core.Action, k fuzzKind, s uint64, ch core.ChunkID, f PGFields) []core.Action {
	return fz.send(ctx, acts, fz.newWrite(k, s, ch, f))
}

// forged sends a write that still decodes but names a session the table never issued or a Floor
// above the table, or one that does not, naming an Oldest above its ID or past RequestWindow.
func (fz *fuzzer) forged(ctx *core.Context, acts []core.Action, ch core.ChunkID, f PGFields) []core.Action {
	q := fz.newWrite(fuzzForged, fuzzLive, ch, f)
	fz.track(q)
	switch fz.rng.Below(4) {
	case 0:
		q.note, q.u.Session = " (unissued session)", fuzzOld+1+fz.rng.Below(100)
	case 1:
		q.note, q.u.Floor = " (Floor above every table)", fz.r.d.rcluster.sessions.Version+1000+fz.rng.Below(100)
	case 2:
		q.note, q.u.Oldest = " (Oldest above its ID)", uint64(q.u.ID)+1+fz.rng.Below(100)
	default:
		q.note, q.u.Oldest = " (Oldest past RequestWindow)", uint64(q.u.ID)-RequestWindow-1-fz.rng.Below(100)
	}
	return fz.sendFrame(ctx, acts, q, AppendUpdate(nil, &q.u), dataBytes(q.u.Off, q.u.Len))
}

// cut sends a write frame no decoder may take, which the primary must not answer, as it cannot
// know what was asked: cut short, with bytes after it, or with a data buffer a block short of the
// blocks its range touches.
func (fz *fuzzer) cut(ctx *core.Context, acts []core.Action, ch core.ChunkID, f PGFields) []core.Action {
	q := fz.newWrite(fuzzMalformed, fuzzLive, ch, f)
	fz.track(q)
	frame, n := AppendUpdate(nil, &q.u), dataBytes(q.u.Off, q.u.Len)
	switch fz.rng.Below(3) {
	case 0:
		q.note, frame = " (cut short)", frame[:10+fz.rng.Below(uint64(len(frame)-10))]
	case 1:
		q.note = " (bytes after it)"
		for range 1 + fz.rng.Below(8) {
			frame = append(frame, byte(1+fz.rng.Below(255)))
		}
	default:
		q.u.Off, q.u.Len = 0, uint32(2+fz.rng.Below(3))*core.BlockSize
		q.data = bytes.Repeat([]byte{poison}, int(q.u.Len))
		q.note, frame, n = " (data a block short)", AppendUpdate(nil, &q.u), int(q.u.Len)-core.BlockSize
	}
	return fz.sendFrame(ctx, acts, q, frame, n)
}

// older is pg's fields in an older table the run saw, of an interval before the newest's, if any.
func (fz *fuzzer) older(pg core.PGID) (PGFields, bool) {
	ts := fz.r.tables
	if len(ts) < 2 {
		return PGFields{}, false
	}
	t := ts[fz.rng.Below(uint64(len(ts)-1))]
	_, e := t.entry(pg)
	f := fz.r.d.rcluster.pgFields(pg)
	if e == nil || e.Interval >= f.Interval {
		return PGFields{}, false
	}
	return PGFields{Epoch: t.Epoch, PG: pg, Interval: e.Interval}, true
}

// read sends q, a read of its chunk's first 4 blocks, to its PG's primary, keeping it for its answer.
func (fz *fuzzer) read(acts []core.Action, q *fuzzReq) []core.Action {
	fz.track(q)
	a := core.Action{Kind: core.ActNetSend, Peer: fz.primary(q.u.PG.PG)}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &Read{ID: q.u.ID, PG: q.u.PG, Chunk: q.u.Chunk, Len: 4 * core.BlockSize})))
	return append(acts, a)
}

// track keeps q for its answer, as sent now under the oldest request ID its session holds no final
// answer to, and opens it among the calls if legal.
func (fz *fuzzer) track(q *fuzzReq) {
	q.at = fz.r.d.s.Time()
	if q.kind != fuzzAltered {
		fz.reqs[q.u.ID] = q
	}
	if q.kind == fuzzWrite || q.kind == fuzzRead {
		fz.calls.Open(uint64(q.u.ID), q.String(), q.at)
	}
	q.u.Oldest = uint64(q.u.ID)
	for id, o := range fz.reqs {
		if o.kind == fuzzWrite && o.u.Session == q.u.Session && !o.final && uint64(id) < q.u.Oldest {
			q.u.Oldest = uint64(id)
		}
	}
}

// send sends q to its PG's primary, keeping it for its answer.
func (fz *fuzzer) send(ctx *core.Context, acts []core.Action, q *fuzzReq) []core.Action {
	fz.track(q)
	return fz.sendFrame(ctx, acts, q, AppendUpdate(nil, &q.u), dataBytes(q.u.Off, q.u.Len))
}

// sendFrame sends frame to q's PG's primary with q's bytes in a data buffer of n bytes.
func (fz *fuzzer) sendFrame(ctx *core.Context, acts []core.Action, q *fuzzReq, frame []byte, n int) []core.Action {
	a := core.Action{Kind: core.ActNetSend, Peer: fz.primary(q.u.PG.PG)}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], frame))
	buf, err := ctx.Pool.AllocZeroed(n)
	if err != nil {
		panic(err)
	}
	copy(ctx.Pool.Bytes(buf)[q.u.Off%core.BlockSize:], q.data)
	a.Msg.Buf = buf
	fz.sent = append(fz.sent, buf)
	return append(acts, a)
}

// primary is the address of pg's primary in the newest table, or of the first node when it has none.
func (fz *fuzzer) primary(pg core.PGID) core.NodeID {
	c := fz.r.d.rcluster
	_, e := c.table.entry(pg)
	if lead, ok := e.primary(); ok {
		return c.at(c.node(lead))
	}
	return c.at(0)
}

// due is the legal write or read to send again now, under the newest table's fields.
func (fz *fuzzer) due(now core.Tick) *fuzzReq {
	due := dueIn(fz.reqs, now)
	if due != nil {
		due.done = false
		due.u.PG = fz.r.d.rcluster.pgFields(due.u.PG.PG)
	}
	return due
}

// dueIn is the legal write or read of reqs to send again now that was sent longest ago, the lowest
// ID among ties: a write refused, or either unanswered for abandonAfter. Not the lowest ID first:
// writes refused faster than the fuzzer steps would starve a read of a higher ID.
func dueIn(reqs map[core.RequestID]*fuzzReq, now core.Tick) *fuzzReq {
	var due *fuzzReq
	for _, q := range reqs {
		write, read := q.kind == fuzzWrite && !q.final, q.kind == fuzzRead && !q.done
		if (write || read) && (now-q.at >= abandonAfter || write && q.done && now-q.at >= resendRefusedAfter) && (due == nil || q.at < due.at || q.at == due.at && q.u.ID < due.u.ID) {
			due = q
		}
	}
	return due
}

// answered is a legal write answered OK, the lowest ID first, nil for none.
func (fz *fuzzer) answered() *fuzzReq {
	var ok *fuzzReq
	for _, q := range fz.reqs {
		if q.kind == fuzzWrite && q.ok != 0 && (ok == nil || q.u.ID < ok.u.ID) {
			ok = q
		}
	}
	return ok
}

func (fz *fuzzer) outstanding(s uint64) int {
	n := 0
	for _, q := range fz.reqs {
		if q.kind == fuzzWrite && q.u.Session == s && !q.final {
			n++
		}
	}
	return n
}

// OnEvent takes the fuzzer's answers, checking each against what its request may be answered.
func (fz *fuzzer) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	if ev.Kind != core.EvNetRecv {
		return out
	}
	defer freeBuf(ctx, ev.Msg.Buf)
	frame, n := Frame(ctx.Pool, &ev.Msg)
	var rp Response
	if err := DecodeResponse(frame, n, &rp); err != nil {
		fz.legal = cmp.Or(fz.legal, fmt.Errorf("an answer the fuzzer cannot decode: %v", err))
		return out
	}
	fz.calls.Answer(uint64(rp.ID))
	q := fz.reqs[rp.ID]
	if q == nil {
		return out
	}
	if q.kind == fuzzRead {
		q.done, q.final = true, rp.Status == StatusOK
		if rp.Status == StatusOK && ev.Msg.Buf != core.NoBuf && bytes.IndexByte(ctx.Pool.Bytes(ev.Msg.Buf), poison) >= 0 {
			fz.illegal = cmp.Or(fz.illegal, fmt.Errorf("read %d of %v at %#x returned an illegal write's bytes", rp.ID, q.u.Chunk, rp.Version))
		}
		return out
	}
	switch {
	case q.kind == fuzzMalformed:
		fz.illegal = cmp.Or(fz.illegal, fmt.Errorf("the fuzzer's %s write %d of %v, which no decoder may take, was answered %v", q, rp.ID, q.u.Chunk, rp.Status))
	case rp.Status == StatusOK && q.ok != 0 && rp.Version != q.ok:
		fz.illegal = cmp.Or(fz.illegal, fmt.Errorf("write %d answered OK as %#x and, sent again with other bytes, as %#x", rp.ID, q.ok, rp.Version))
	case rp.Status == StatusOK && q.kind.poison() && q.ok == 0:
		fz.illegal = cmp.Or(fz.illegal, fmt.Errorf("the fuzzer's %s write %d of %v answered OK as %#x", q, rp.ID, q.u.Chunk, rp.Version))
	case q.kind == fuzzWrite && !legalAnswer(rp.Status, q.final):
		fz.legal = cmp.Or(fz.legal, fmt.Errorf("legal write %d of %v as session %d answered %v", rp.ID, q.u.Chunk, q.u.Session, rp.Status))
	}
	q.done = true
	if final(rp.Status) {
		q.final = true
		if rp.Status == StatusOK && q.ok == 0 {
			q.ok = rp.Version
		}
	}
	return out
}

// legalAnswer reports whether a legal write without an expected version may be answered st:
// stale only once its client heard a final answer to it.
func legalAnswer(st Status, heard bool) bool {
	switch st {
	case StatusOK, StatusRefused, StatusNoSpace, StatusUnfound:
		return true
	case StatusStale:
		return heard
	}
	return false
}

// runReadRun is runFuzzedReadRun without the fuzzer.
func runReadRun(t *testing.T, seed uint64, fence, clients bool, plant *readPlant) error {
	return runFuzzedReadRun(t, seed, fence, clients, nil, plant)
}

// The fenced read run with the protocol fuzzer beside its writers: the run's invariants hold, no
// illegal message of the fuzzer's is ordered or read back, and no legal one gets an answer the
// epoch and request-ID rules do not allow.
func TestTheProtocolFuzzerKeepsTheChunkServersInvariants(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runFuzzedReadRun(t, seed, true, false, newFuzzer, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A server without its resend table orders the fuzzer's write that is sent again with other bytes after its OK.
func TestAServerWithNoResendTableFailsTheProtocolFuzzer(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 0, seeds.For(100, 100), func(seed uint64) (bool, error) {
		return breaks(runFuzzedReadRun(t, seed, true, false, newFuzzer, &readPlant{inv: invIllegal, set: func(r *readRun) { r.d.replicaPlants.noResendTable = true }}), invIllegal)
	}) {
		t.Errorf("no seed broke %q", invIllegal)
	}
}

// A write that names a chunk under a PG its hash does not map to is ordered by none. No client but the fuzzer sends one, and in its run a
// server that trusts the name (the trustPG plant) orders one chunk in two PGs, which now and then panics its store before the
// run's check sees it.
func TestAChunkUnderAPGItsHashDoesNotMapToIsRefused(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		c := newRCluster(t, rtable(4, 2))
		for _, r := range c.reps {
			r.plant.trustPG = plant
		}
		other := core.PGID{Pool: testPool, Index: 1}
		id := c.write(pg0, chunkIn(other, 4, 0), 0, []byte{1})
		c.settle()
		rp, answered := c.cl.replies[id]
		if ordered := answered && rp.Status == StatusOK; ordered != plant {
			t.Errorf("planted %v: a write of a chunk of PG 1 under PG 0 is ordered: %v, %+v", plant, ordered, rp)
		}
	}
}

// A legal call of the fuzzer's whose answer is lost, its third, fails the run, as a server that
// never answers it would.
func TestADroppedAnswerFailsTheProtocolFuzzer(t *testing.T) {
	t.Parallel()
	drop := func(t *testing.T, r *readRun) *fuzzer {
		fz := newFuzzer(t, r)
		fz.calls.Drop = 3
		return fz
	}
	if err := runFuzzedReadRun(t, 1, true, false, drop, &readPlant{inv: invLegal}); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("the run with the fuzzer's third answer dropped ends %v; want an unanswered call", err)
	}
}

// Regression (#186): a fault drawn just before quiet lasts up to 9 s past it, and the cluster then
// needs a restarted node's wait and the old primary's lease before a PG peers again. The fuzzer
// sends its legal calls until 8 s after the last fault ends, and the run goes on 10 s past that.
func TestTheFuzzedRunSettlesPastItsLastFault(t *testing.T) {
	t.Parallel()
	late := 0
	for seed := range uint64(10) {
		var fz *fuzzer
		keep := func(t *testing.T, r *readRun) *fuzzer {
			fz = newFuzzer(t, r)
			return fz
		}
		if err := runFuzzedReadRun(t, seed, true, false, keep, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		settled := max(fz.quiet, fz.r.until)
		late += b2i(fz.r.until > fz.quiet)
		if now := fz.r.d.s.Time(); now < settled+10_000_000 {
			t.Fatalf("seed %d: the run ended at %d, %d after its last fault ended at %d", seed, now, now-settled, settled)
		}
	}
	if late == 0 {
		t.Fatal("no seed drew a fault lasting past quiet")
	}
}

// Seed 539365599473: the fuzzer's read sent to a node standing still with its messages lost is
// never answered, while its fenced session's six writes and its live session's six, all of lower
// IDs, are refused at once each time they are sent again. The fuzzer, which sends one request per
// step and steps at least every 20 ms, must still send the read again within a second of it
// falling due, or the run ends with it unanswered.
func TestTheFuzzerSendsAnUnansweredReadAgainBesideRefusedWrites(t *testing.T) {
	t.Parallel()
	reqs := map[core.RequestID]*fuzzReq{}
	for id := range core.RequestID(12) {
		reqs[id+1] = &fuzzReq{kind: fuzzWrite, u: Update{ID: id + 1, Session: fuzzLive + uint64(id%2)}, done: true}
	}
	read := &fuzzReq{kind: fuzzRead, u: Update{ID: 13}}
	reqs[13] = read
	for now := core.Tick(abandonAfter); now < abandonAfter+1_000_000; now += 20_000 {
		q := dueIn(reqs, now)
		if q == read {
			return
		}
		if q != nil {
			q.at = now
		}
	}
	t.Fatalf("the read unanswered since 0 was not sent again by %d beside 12 writes refused each time", abandonAfter+1_000_000)
}
