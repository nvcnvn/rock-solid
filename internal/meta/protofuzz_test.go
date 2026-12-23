package meta

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invIllegal = "an illegal client message never changes committed state or another client's view"
	invLegal   = "a legal sequence never gets an error the spec does not allow"
)

// metaPoison marks the value of every Txn the fuzzer sends malformed.
var metaPoison = []byte("poison!!")

const fuzzTick = core.TimerID(0x667a7a74)

// fuzzKey is the key the fuzzer's legal Txns write, outside the range the run's clients read.
func fuzzKey() []byte { return attr(1, 2, 9) }

// The fuzzer opens files as fuzzSession, live in the session table every replica's Server holds in
// its start fuzzInc, as an earlier start of it, and as fuzzFencedSession, below the table's Next and
// not live.
const (
	fuzzSession       = 1
	fuzzFencedSession = 2
	fuzzInc           = 2
)

// fuzzReplayKey is the replay record's key of request id of fuzzSession's mount.
func fuzzReplayKey(mount uint32, id uint64) []byte {
	return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: ino(2, 0), Tag: SlotReplay, Session: fuzzSession, Mount: mount, ID: id})
}

// metaFuzzer is a client node with none of the Client's discipline: every 2 to 20 ms it sends to
// a random replica, leader or not, a Put of its key with a value above the last, a Read of its key,
// an open as a live or a fenced session, a Txn under a replay key of its own, or one of these
// illegal: a Txn or Read that does not decode, a Txn that decodes but Check refuses, a Txn under
// a replay key that writes another replay key, or a Txn resent under a replay key answered as
// applied with other ops. Every illegal Txn's value is metaPoison. calls are its legal Txns and
// Reads, each answered by the run's end if sent before its faults stopped unless its connection
// was lost, as a Router gives up on a Txn then; to is the replica each was sent to. The illegal
// ones are invIllegal's to judge, whether answered or not.
type metaFuzzer struct {
	r        *readRun
	rng      *core.Rand
	token    uint64
	next     uint64
	acked    uint64
	replayID uint64
	puts     map[uint64]uint64
	reads    map[uint64]uint64
	bad      map[uint64]bool
	replays  map[uint64]uint64
	resent   map[uint64]bool
	opens    map[uint64]bool
	applied  []uint64
	served   int
	calls    sim.Calls
	to       map[uint64]uint32
	illegal  error
	legal    error
}

// newFuzzedReadRun is the read run with a quiet tail of 10 s and the fuzzer on node 5, its
// invariants registered, its drop-th answer, counted from 1, left open among its calls.
func newFuzzedReadRun(t testing.TB, seed uint64, drop int) *readRun {
	r := newReadRun(t, seed, readPlants{})
	r.tail = 10_000_000
	f := &metaFuzzer{r: r, rng: r.rng.Fork(), puts: map[uint64]uint64{}, reads: map[uint64]uint64{}, bad: map[uint64]bool{},
		replays: map[uint64]uint64{}, resent: map[uint64]bool{}, opens: map[uint64]bool{}, to: map[uint64]uint32{}}
	f.calls.Drop = drop
	r.onBoot = func(sv *Server) {
		sv.SetSessions(&chunkstore.SessionTable{Version: 1, Next: fuzzFencedSession + 1, Live: []uint64{fuzzSession}, Incs: []uint64{fuzzInc}}, 0)
	}
	for _, m := range r.reps {
		r.onBoot(m.sv)
	}
	r.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) {
		loop := n.Start(sim.MachineFunc(f.onEvent), nil)
		n.Call(loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			return append(acts, core.Action{Kind: core.ActSetTimer, Timer: fuzzTick, At: ctx.Now + readGap})
		})
	})
	r.inv.Register(invIllegal, func() error { return cmp.Or(f.illegal, f.poisoned()) })
	r.inv.Register(invLegal, func() error {
		if f.legal == nil && r.s.Time() >= readFor && f.served == 0 {
			return errors.New("no Read of the fuzzer was answered")
		}
		if r.quiet != 0 && r.s.Time() >= readFor+r.tail {
			return cmp.Or(f.legal, f.calls.Unanswered(r.quiet))
		}
		return f.legal
	})
	return r
}

// poisoned reports a key any running replica's state holds with a malformed Txn's value.
func (f *metaFuzzer) poisoned() error {
	var scan ScanResult
	for i, m := range f.r.reps {
		if m.s == nil || !f.r.s.Node(uint32(i)).Up() || m.s.Scan(nil, []byte{0xff}, 1<<20, &scan) != nil {
			continue
		}
		for _, kv := range scan.KVs {
			if bytes.Contains(kv.Value, metaPoison) {
				return fmt.Errorf("replica %d holds %x = %q, a malformed Txn's value", i, kv.Key, kv.Value)
			}
		}
	}
	return nil
}

func (f *metaFuzzer) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	switch ev.Kind {
	case core.EvTimer:
		if ev.Timer == fuzzTick {
			acts = f.send(ctx, acts)
			acts = append(acts, core.Action{Kind: core.ActSetTimer, Timer: fuzzTick, At: ctx.Now + 2_000 + core.Tick(f.rng.Below(18_000))})
		}
	case core.EvNetRecv:
		f.answer(ctx, ev)
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
	case core.EvPeerLost:
		for _, token := range slices.Sorted(maps.Keys(f.to)) {
			if f.to[token] == ev.Peer.Node {
				f.calls.Forget(token)
				delete(f.to, token)
			}
		}
	}
	return acts
}

func (f *metaFuzzer) send(ctx *core.Context, acts []core.Action) []core.Action {
	f.token++
	a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: uint32(f.rng.Below(3))}}
	var err error
	switch x := f.rng.Below(20); {
	case x < 4:
		err = f.malformed(ctx, &a.Msg)
	case x < 5:
		err = f.invalid(ctx, &a.Msg)
	case x < 7:
		err = f.replay(ctx, &a.Msg)
	case x < 8:
		s, inc := uint64(fuzzSession), uint64(fuzzInc)
		switch f.rng.Below(3) {
		case 0:
			s = fuzzFencedSession
		case 1:
			inc--
		}
		f.opens[f.token] = s == fuzzSession && inc == fuzzInc
		err = EncodeRead(ctx.Pool, dataGroup, f.token, &Read{Start: fuzzKey(), End: append(fuzzKey(), 0), Limit: 10, Reg: RegOpen, Session: s, Mount: 1, Inc: inc}, &a.Msg)
	case x < 14:
		f.reads[f.token] = f.acked
		err = EncodeRead(ctx.Pool, dataGroup, f.token, &Read{Start: fuzzKey(), End: append(fuzzKey(), 0), Limit: 10}, &a.Msg)
	default:
		if len(f.puts) >= 4 {
			return acts
		}
		f.next++
		f.puts[f.token] = f.next
		err = EncodeTxn(ctx.Pool, dataGroup, f.token, &Txn{Ops: []Op{Put(fuzzKey(), binary.BigEndian.AppendUint64(nil, f.next))}}, &a.Msg)
	}
	if err != nil {
		f.r.t.Fatal(err)
	}
	if !f.bad[f.token] {
		what := "Txn"
		if _, kind, _, _ := Peek(&a.Msg); kind == KindRead {
			what = "Read"
		}
		f.calls.Open(f.token, what, f.r.s.Time())
		f.to[f.token] = a.Peer.Node
	}
	return append(acts, a)
}

// malformed writes into msg a Put of metaPoison or a Read cut short or with up to 8 bytes after
// it, which no decoder may take, or with 1 to 3 bytes past its head changed until it no longer
// decodes.
func (f *metaFuzzer) malformed(ctx *core.Context, msg *core.Msg) error {
	f.bad[f.token] = true
	for {
		var err error
		read := f.rng.Chance(1, 3)
		if read {
			err = EncodeRead(ctx.Pool, dataGroup, f.token, &Read{Start: fuzzKey(), End: append(fuzzKey(), 0), Limit: 10}, msg)
		} else {
			err = EncodeTxn(ctx.Pool, dataGroup, f.token, &Txn{Ops: []Op{Put(attr(1, 2, 10), metaPoison)}}, msg)
		}
		if err != nil {
			return err
		}
		n := uint64(msg.Len) - msgHead
		switch f.rng.Below(4) {
		case 0:
			msg.Len = uint16(msgHead + f.rng.Below(n))
			return nil
		case 1:
			msg.Len += uint16(1 + f.rng.Below(8))
			return nil
		}
		for range 1 + f.rng.Below(3) {
			msg.Body[msgHead+f.rng.Below(n)] = byte(f.rng.Below(256))
		}
		var t Txn
		var rd Read
		if read && DecodeRead(ctx.Pool, msg, &rd) != nil || !read && DecodeTxn(ctx.Pool, msg, &t) != nil {
			return nil
		}
	}
}

// invalid writes into msg a Txn that encodes but that Check refuses: one with no ops, a Put below
// the user key space, a replay key that is no replay record's, or a key past MaxKey.
func (f *metaFuzzer) invalid(ctx *core.Context, msg *core.Msg) error {
	f.bad[f.token] = true
	t := Txn{Ops: []Op{Put(attr(1, 2, 10), metaPoison)}}
	switch f.rng.Below(4) {
	case 0:
		t.Ops = nil
	case 1:
		t.Ops[0].Key = []byte{0, 7}
	case 2:
		t.Replay = attr(1, 2, 12)
	default:
		t.Ops[0].Key = append(attr(1, 2, 10), make([]byte, MaxKey)...)
	}
	body := appendTxn(nil, &t)
	dst, err := frameMsg(ctx.Pool, dataGroup, KindTxn, f.token, len(body), msg)
	_ = append(dst, body...)
	return err
}

// replay writes into msg a Txn under a replay key of mount 1: a Put of a value of its own under a
// new key; the same Put of metaPoison under a key answered as applied, whose record answers it; or
// a Put of metaPoison to mount 2's replay key under a new key, which no client Txn may write.
func (f *metaFuzzer) replay(ctx *core.Context, msg *core.Msg) error {
	t := Txn{Ops: []Op{Put(attr(1, 2, 11), metaPoison)}}
	switch x := f.rng.Below(3); {
	case x == 0 && len(f.applied) > 0:
		t.Replay = fuzzReplayKey(1, f.applied[f.rng.Below(uint64(len(f.applied)))])
		f.resent[f.token] = true
	case x == 1:
		f.replayID++
		t.Replay, t.Ops[0].Key = fuzzReplayKey(1, f.replayID), fuzzReplayKey(2, f.replayID)
		f.bad[f.token] = true
	default:
		f.replayID++
		t.Replay, t.Ops[0].Value = fuzzReplayKey(1, f.replayID), binary.BigEndian.AppendUint64(nil, f.replayID)
		f.replays[f.token] = f.replayID
	}
	return EncodeTxn(ctx.Pool, dataGroup, f.token, &t, msg)
}

// legalErrs are the errors a well-formed Put of the fuzzer's may be answered: one not applied, or
// in doubt.
var legalErrs = []error{nil, ErrHalted, ErrOverloaded, ErrFenced, ErrGrace}

func (f *metaFuzzer) answer(ctx *core.Context, ev *core.Event) {
	_, kind, token, ok := Peek(&ev.Msg)
	if ok {
		f.calls.Answer(token)
		delete(f.to, token)
	}
	var err error
	switch {
	case !ok:
		err = errors.New("its head does not decode")
	case kind == KindAnswer:
		var a Answer
		if err = DecodeAnswer(ctx.Pool, &ev.Msg, &a); err != nil {
			break
		}
		v, put := f.puts[token]
		delete(f.puts, token)
		if id, ok := f.replays[token]; ok && a.Err == nil {
			f.applied = append(f.applied, id)
		}
		delete(f.replays, token)
		var nl NotLeader
		switch {
		case f.bad[token] && a.Err == nil:
			f.illegal = cmp.Or(f.illegal, fmt.Errorf("the fuzzer's illegal Txn %d was answered as applied", token))
		case f.resent[token] && a.Err == nil && !a.Result.Replayed:
			f.illegal = cmp.Or(f.illegal, fmt.Errorf("the fuzzer's Txn %d, under a replay key answered as applied, ran its other ops", token))
		case !put:
		case a.Err == nil:
			f.acked = max(f.acked, v)
		case !errors.As(a.Err, &nl) && !errors.Is(a.Err, raft.ErrProposalDropped) && !slices.Contains(legalErrs, a.Err):
			f.legal = cmp.Or(f.legal, fmt.Errorf("the fuzzer's Put %d was answered %v", token, a.Err))
		}
	case kind == KindReadAnswer:
		var a ReadAnswer
		if err = DecodeReadAnswer(ctx.Pool, &ev.Msg, &a); err != nil {
			break
		}
		need, read := f.reads[token]
		delete(f.reads, token)
		f.opened(token, a.Err)
		if f.bad[token] && a.Err == nil {
			f.illegal = cmp.Or(f.illegal, fmt.Errorf("the fuzzer's malformed Read %d was answered as served", token))
		}
		if !read || a.Err != nil {
			break
		}
		f.served++
		var got uint64
		for _, kv := range a.KVs {
			if bytes.Equal(kv.Key, fuzzKey()) {
				got = binary.BigEndian.Uint64(kv.Value)
			}
		}
		if got < need {
			f.legal = cmp.Or(f.legal, fmt.Errorf("the fuzzer's Read %d returned %d, %d acknowledged before it was sent", token, got, need))
		}
	default:
		err = fmt.Errorf("kind %#x", kind)
	}
	if err != nil {
		f.legal = cmp.Or(f.legal, fmt.Errorf("an answer to the fuzzer that does not decode: %v", err))
	}
}

// opened checks the answer err to the open sent under token, if any: a fenced session's is
// refused ErrFenced unless the replica serves no Read, and a live session's is never ErrFenced
// nor malformed.
func (f *metaFuzzer) opened(token uint64, err error) {
	live, open := f.opens[token]
	delete(f.opens, token)
	var nl NotLeader
	switch {
	case !open:
	case !live && !errors.Is(err, ErrFenced) && !errors.As(err, &nl) && !errors.Is(err, raft.ErrProposalDropped):
		f.illegal = cmp.Or(f.illegal, fmt.Errorf("the fuzzer's open %d as a fenced session or an earlier start was answered %v", token, err))
	case live && (errors.Is(err, ErrFenced) || errors.Is(err, ErrMalformed)):
		f.legal = cmp.Or(f.legal, fmt.Errorf("the fuzzer's open %d as a live session was answered %v", token, err))
	}
}

// The Read run with the protocol fuzzer on a client node of its own: the run's invariants hold, no
// malformed message changes any replica's state, and no well-formed Put of the fuzzer's is answered
// an error that calls it malformed, nor a Read of its key one older than an acknowledged Put.
func TestTheProtocolFuzzerKeepsTheMetadataServersInvariants(t *testing.T) {
	seeds.Run(t, 1, 20, func(seed uint64) {
		if err := newFuzzedReadRun(t, seed, 0).run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A legal call of the fuzzer's whose answer is lost, its third, fails the run, as a server that
// never answers it would.
func TestADroppedAnswerFailsTheMetadataFuzzer(t *testing.T) {
	if err := newFuzzedReadRun(t, 1, 3).run(); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("the run with the fuzzer's third answer dropped ends %v; want an unanswered call", err)
	}
}
