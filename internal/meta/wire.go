package meta

import (
	"bytes"
	"encoding/binary"
	"errors"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A sharded API message is core.ProtoGroup, its group's ID, its kind and its token, little-endian,
// then its body:
// inline when all of it fits in core.MaxInlineMsg bytes, or else the body's length inline and the
// body in a pool buffer. A Txn's body is its entry encoding. An Answer's is its error's code, a
// NotLeader's group, leader, node and term, FailedCheck+1 as a uvarint, Actual as a presence byte
// (2 for none and Replayed, which carries none; 3 for none and Opened, whose bytes follow) and its bytes, and Updated as a count and 8 bytes each. A Read's is its start's bytes, its end as
// a presence byte and its bytes, its limit as a uvarint and, for an open or release, Reg, Session
// and Mount; a ReadAnswer's is its error's code and
// a NotLeader's fields as an Answer's, then, with no error, More as a byte and its KVs as a count
// and each key's and value's bytes.
const (
	// The kinds follow a message's group ID as raftshard's kinds do, above all of them.
	KindTxn        byte = 0x40
	KindAnswer     byte = 0x41
	KindRead       byte = 0x52
	KindReadAnswer byte = 0x53
	KindReclaim    byte = 0x54
	KindDrain      byte = 0x56
	kindAt              = 1 + 8
	msgHead             = kindAt + 1 + 8
	notLeaderLen        = 8 + 8 + 4 + 8
)

var le = binary.LittleEndian

// wireErrs are the errors an Answer carries, by code; code 1 is a NotLeader. Any other error
// travels as raft.ErrProposalDropped, which promises nothing about whether the Txn applied.
var wireErrs = [...]error{nil, nil, raft.ErrProposalDropped, ErrMalformed, ErrHalted, ErrNoOps, ErrTooLarge,
	ErrEmptyRange, ErrBadOp, ErrBadReplay, ErrReplayTagged, ErrOverloaded, ErrFenced, ErrGrace, ErrBehind, ErrForgotten}

const (
	codeNotLeader = 1
	codeDropped   = 2
)

func errCode(err error) byte {
	if _, ok := err.(NotLeader); ok {
		return codeNotLeader
	}
	for i, e := range wireErrs {
		if i != codeNotLeader && e == err {
			return byte(i)
		}
	}
	return codeDropped
}

// frameMsg writes a message's head into msg and returns where its body of n bytes goes, empty
// with room for n: msg's inline bytes, or a pool buffer msg then holds.
func frameMsg(pool core.BufPool, group uint64, kind byte, token uint64, n int, msg *core.Msg) ([]byte, error) {
	b := msg.Body[:]
	b[0] = core.ProtoGroup
	le.PutUint64(b[1:], group)
	b[kindAt] = kind
	le.PutUint64(b[kindAt+1:], token)
	if n > core.MaxMsgData {
		pool.TooLong(n)
		return nil, ErrTooLarge
	}
	if msgHead+n <= core.MaxInlineMsg {
		msg.Len, msg.Buf = uint16(msgHead+n), core.NoBuf
		return b[msgHead:msgHead:core.MaxInlineMsg], nil
	}
	buf, err := pool.Alloc(n)
	if err != nil {
		return nil, err
	}
	le.PutUint32(b[msgHead:], uint32(n))
	msg.Len, msg.Buf = msgHead+4, buf
	return pool.Bytes(buf)[:0:n], nil
}

// Peek is a message's group, kind and token, or false for one too short to hold them or of
// another protocol.
func Peek(msg *core.Msg) (group uint64, kind byte, token uint64, ok bool) {
	in := msg.Inline()
	if len(in) < msgHead || in[0] != core.ProtoGroup {
		return 0, 0, 0, false
	}
	return le.Uint64(in[1:]), in[kindAt], le.Uint64(in[kindAt+1:]), true
}

// msgBody is the body of a message of kind, aliasing msg or its pool buffer, or ErrMalformed.
func msgBody(pool core.BufPool, kind byte, msg *core.Msg) ([]byte, error) {
	in := msg.Inline()
	if _, k, _, ok := Peek(msg); !ok || k != kind {
		return nil, ErrMalformed
	}
	if msg.Buf == core.NoBuf {
		return in[msgHead:], nil
	}
	if len(in) != msgHead+4 {
		return nil, ErrMalformed
	}
	n, b := int(le.Uint32(in[msgHead:])), pool.Bytes(msg.Buf)
	if n > len(b) || msgHead+n <= core.MaxInlineMsg {
		return nil, ErrMalformed
	}
	return b[:n], nil
}

// EncodeTxn writes t, sent to group under token, into msg, or returns Check's error or the pool's.
func EncodeTxn(pool core.BufPool, group, token uint64, t *Txn, msg *core.Msg) error {
	n, err := t.Check()
	if err != nil {
		return err
	}
	n += t.From.len()
	dst, err := frameMsg(pool, group, KindTxn, token, n, msg)
	if err != nil {
		return err
	}
	if len(appendTxn(appendSender(dst, &t.From), t)) != n {
		panic("meta: a Txn's encoding is not the size Check gives")
	}
	return nil
}

// DecodeTxn decodes a Txn message's body into t, reusing its ops, whose keys and values alias
// msg's bytes; one that does not decode is ErrMalformed. Peek gives its group and token.
func DecodeTxn(pool core.BufPool, msg *core.Msg, t *Txn) error {
	b, err := msgBody(pool, KindTxn, msg)
	if err != nil {
		return err
	}
	if b, err = decodeSender(b, &t.From); err != nil {
		return err
	}
	if rest, err := decodeTxn(b, t); err != nil || len(rest) != 0 {
		return ErrMalformed
	}
	return nil
}

// EncodeAnswer writes a, about a Txn of group, into msg, or returns the pool's error.
func EncodeAnswer(pool core.BufPool, group uint64, a *Answer, msg *core.Msg) error {
	code := errCode(a.Err)
	r := &a.Result
	n := 1 + uvarintLen(uint64(r.FailedCheck+1)) + 1 + uvarintLen(uint64(len(r.Updated))) + 8*len(r.Updated)
	if code == codeNotLeader {
		n += notLeaderLen
	}
	switch {
	case r.Actual != nil:
		n += bytesLen(r.Actual)
	case r.Opened != nil:
		n += bytesLen(r.Opened)
	}
	dst, err := frameMsg(pool, group, KindAnswer, a.Token, n, msg)
	if err != nil {
		return err
	}
	dst = append(dst, code)
	if nl, ok := a.Err.(NotLeader); ok {
		dst = le.AppendUint64(le.AppendUint64(dst, nl.Group), nl.Leader)
		dst = le.AppendUint64(le.AppendUint32(dst, nl.Node), nl.Term)
	}
	dst = binary.AppendUvarint(dst, uint64(r.FailedCheck+1))
	switch {
	case r.Actual != nil:
		dst = appendBytes(append(dst, 1), r.Actual)
	case r.Opened != nil:
		dst = appendBytes(append(dst, 3), r.Opened)
	case r.Replayed:
		dst = append(dst, 2)
	default:
		dst = append(dst, 0)
	}
	dst = binary.AppendUvarint(dst, uint64(len(r.Updated)))
	for _, u := range r.Updated {
		dst = le.AppendUint64(dst, u)
	}
	if len(dst) != n {
		panic("meta: an Answer's encoding is not the size counted")
	}
	return nil
}

// DecodeAnswer decodes an Answer message into a, its Actual and Updated fresh copies; one that
// does not decode, or that no EncodeAnswer gives, is ErrMalformed.
func DecodeAnswer(pool core.BufPool, msg *core.Msg, a *Answer) error {
	b, err := msgBody(pool, KindAnswer, msg)
	if err != nil {
		return err
	}
	_, _, a.Token, _ = Peek(msg)
	if len(b) == 0 || int(b[0]) >= len(wireErrs) {
		return ErrMalformed
	}
	code := b[0]
	a.Err, b = wireErrs[code], b[1:]
	if code == codeNotLeader {
		if len(b) < notLeaderLen {
			return ErrMalformed
		}
		a.Err = NotLeader{Group: le.Uint64(b), Leader: le.Uint64(b[8:]), Node: le.Uint32(b[16:]), Term: le.Uint64(b[20:])}
		b = b[notLeaderLen:]
	}
	d := decoder{b: b}
	f := d.uvarint()
	present := d.byte()
	var actual []byte
	if present == 1 || present == 3 {
		actual = d.bytes()
	}
	count := d.uvarint()
	if d.bad || f > MaxCtlTxnBytes || present > 3 || len(actual) > MaxValue || count*8 != uint64(len(d.b)) {
		return ErrMalformed
	}
	r := &a.Result
	r.FailedCheck, r.Actual, r.Updated, r.Opened, r.Replayed = int(f)-1, nil, nil, nil, present == 2
	if present == 3 {
		r.Opened = append([]byte{}, actual...)
	}
	if present == 1 {
		r.Actual = bytes.Clone(actual)
		if r.Actual == nil {
			r.Actual = []byte{}
		}
	}
	for b = d.b; len(b) > 0; b = b[8:] {
		r.Updated = append(r.Updated, le.Uint64(b))
	}
	return nil
}

// Read asks a group's leader for the keys of [Start, End), a nil End the rest of the key space, at
// most Limit of them and MaxScanBytes of keys and values, from its state at one instant.
// Reg makes the Read an open or a release of the file whose attributes Start names, by Session's
// Mount in its start Inc, at the file's owner ("Inode owner" in docs/design/metastore-keys.md), a re-registration
// with the owner of Term, or the answer to that owner's drain of the file, or word that it goes on.
type Read struct {
	Start, End []byte
	Limit      int
	Reg        byte
	Session    uint64
	Mount      uint32
	Inc        uint64
	Term       uint64
	// Drain is the drain a RegDrained or RegDraining is about, by its ask's ID. Mark is a RegDrained's:
	// the end of the writes the mount acknowledged past the size it holds, or that size. Chunk is a
	// RegDraining's: the index of a chunk of the file that a disk has yet to answer the mount for.
	Drain, Mark uint64
	Chunk       uint32
	// Floor is the sender's session table's: the leader answers only once its own is as new, and once
	// every Txn it took under an older one applied.
	Floor uint64
}

// A Read's Reg: none, an open, a release, a re-registration of an open, the end of a session's
// re-registration with the owner of Term, a mount's answer to that owner's drain of a file, and its
// word that the drain still waits for a disk, which an owner of an older release refuses.
const (
	RegNone byte = iota
	RegOpen
	RegRelease
	RegReopen
	RegReclaimed
	RegDrained
	RegDraining
)

const regLen = 1 + 8 + 4 + 8 + 8

// regLen is the bytes r's registration takes past its bounds.
func (r *Read) regLen() int {
	switch r.Reg {
	case RegNone:
		return 0
	case RegDrained:
		return regLen + 16
	case RegDraining:
		return regLen + 12
	}
	return regLen
}

// check reports the Scan error a leader would refuse r with: ErrLimit, or ErrTooLarge for a bound
// longer than MaxKey + 1 bytes.
func (r *Read) check() error {
	if r.Limit < 1 {
		return ErrLimit
	}
	if len(r.Start) > MaxKey+1 || len(r.End) > MaxKey+1 {
		return ErrTooLarge
	}
	if r.Reg > RegDraining {
		return ErrMalformed
	}
	return nil
}

// ReadAnswer is the answer to the Read sent under Token: its keys and values, and whether keys
// were left past them, or Err.
type ReadAnswer struct {
	Token uint64
	KVs   []KV
	More  bool
	Err   error
}

// EncodeRead writes r, sent to group under token, into msg, or returns r's error or the pool's. A
// limit above MaxScanBytes goes as MaxScanBytes, as no scan returns more keys.
func EncodeRead(pool core.BufPool, group, token uint64, r *Read, msg *core.Msg) error {
	if err := r.check(); err != nil {
		return err
	}
	limit := uint64(min(r.Limit, MaxScanBytes))
	n := bytesLen(r.Start) + 1 + uvarintLen(limit) + uvarintLen(r.Floor)
	if r.End != nil {
		n += bytesLen(r.End)
	}
	n += r.regLen()
	dst, err := frameMsg(pool, group, KindRead, token, n, msg)
	if err != nil {
		return err
	}
	dst = appendBytes(dst, r.Start)
	if r.End == nil {
		dst = append(dst, 0)
	} else {
		dst = appendBytes(append(dst, 1), r.End)
	}
	dst = binary.AppendUvarint(binary.AppendUvarint(dst, limit), r.Floor)
	if r.Reg != RegNone {
		dst = le.AppendUint32(le.AppendUint64(append(dst, r.Reg), r.Session), r.Mount)
		dst = le.AppendUint64(le.AppendUint64(dst, r.Inc), r.Term)
	}
	switch r.Reg {
	case RegDrained:
		dst = le.AppendUint64(le.AppendUint64(dst, r.Drain), r.Mark)
	case RegDraining:
		dst = le.AppendUint32(le.AppendUint64(dst, r.Drain), r.Chunk)
	}
	if len(dst) != n {
		panic("meta: a Read's encoding is not the size counted")
	}
	return nil
}

// DecodeRead decodes a Read message into r, its bounds aliasing msg's bytes; one that does not
// decode, or that no EncodeRead gives, is ErrMalformed. Peek gives its group and token.
func DecodeRead(pool core.BufPool, msg *core.Msg, r *Read) error {
	b, err := msgBody(pool, KindRead, msg)
	if err != nil {
		return err
	}
	d := decoder{b: b}
	start := d.bytes()
	present := d.byte()
	var end []byte
	if present == 1 {
		end = d.bytes()
	}
	limit, floor := d.uvarint(), d.uvarint()
	*r = Read{Start: start, End: end, Limit: int(limit), Floor: floor}
	tail := len(d.b) > 0
	if tail {
		if r.Reg = d.b[0]; len(d.b) != r.regLen() {
			return ErrMalformed
		}
		switch r.Reg {
		case RegDrained:
			r.Drain, r.Mark = le.Uint64(d.b[regLen:]), le.Uint64(d.b[regLen+8:])
		case RegDraining:
			r.Drain, r.Chunk = le.Uint64(d.b[regLen:]), le.Uint32(d.b[regLen+8:])
		}
		r.Session, r.Mount, r.Inc, r.Term = le.Uint64(d.b[1:]), le.Uint32(d.b[9:]), le.Uint64(d.b[13:]), le.Uint64(d.b[21:])
		d.b = nil
	}
	if d.bad || len(d.b) != 0 || present > 1 || limit > MaxScanBytes || tail && r.Reg == RegNone {
		return ErrMalformed
	}
	if r.check() != nil {
		return ErrMalformed
	}
	return nil
}

// EncodeReadAnswer writes a, about a Read of group, into msg, or returns the pool's error.
func EncodeReadAnswer(pool core.BufPool, group uint64, a *ReadAnswer, msg *core.Msg) error {
	code := errCode(a.Err)
	n := 1
	switch code {
	case codeNotLeader:
		n += notLeaderLen
	case 0:
		n += 1 + uvarintLen(uint64(len(a.KVs)))
		for _, kv := range a.KVs {
			n += bytesLen(kv.Key) + bytesLen(kv.Value)
		}
	}
	dst, err := frameMsg(pool, group, KindReadAnswer, a.Token, n, msg)
	if err != nil {
		return err
	}
	dst = append(dst, code)
	switch code {
	case codeNotLeader:
		nl := a.Err.(NotLeader)
		dst = le.AppendUint64(le.AppendUint64(dst, nl.Group), nl.Leader)
		dst = le.AppendUint64(le.AppendUint32(dst, nl.Node), nl.Term)
	case 0:
		more := byte(0)
		if a.More {
			more = 1
		}
		dst = binary.AppendUvarint(append(dst, more), uint64(len(a.KVs)))
		for _, kv := range a.KVs {
			dst = appendBytes(appendBytes(dst, kv.Key), kv.Value)
		}
	}
	if len(dst) != n {
		panic("meta: a ReadAnswer's encoding is not the size counted")
	}
	return nil
}

// DecodeReadAnswer decodes a ReadAnswer message into a, reusing its KVs, whose keys and values
// alias msg's bytes; one that does not decode, or that no EncodeReadAnswer gives, is ErrMalformed.
func DecodeReadAnswer(pool core.BufPool, msg *core.Msg, a *ReadAnswer) error {
	b, err := msgBody(pool, KindReadAnswer, msg)
	if err != nil {
		return err
	}
	_, _, token, _ := Peek(msg)
	if len(b) == 0 || int(b[0]) >= len(wireErrs) {
		return ErrMalformed
	}
	*a = ReadAnswer{Token: token, KVs: a.KVs[:0], Err: wireErrs[b[0]]}
	switch code := b[0]; code {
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
	more := d.byte()
	count := d.uvarint()
	if d.bad || more > 1 || count > uint64(len(d.b))/2 {
		return ErrMalformed
	}
	a.More = more == 1
	for range count {
		k, v := d.bytes(), d.bytes()
		if d.bad || len(k) > MaxKey || len(v) > MaxValue {
			return ErrMalformed
		}
		a.KVs = append(a.KVs, KV{Key: k, Value: v})
	}
	if len(d.b) != 0 {
		return ErrMalformed
	}
	return nil
}

// ShardMapOf is the shard map the control-plane group's applied state st commits under ctl/.
func ShardMapOf(st *State) (ShardMap, error) {
	var c Control
	if err := c.load(st); err != nil {
		return ShardMap{}, err
	}
	return c.smap, nil
}

// Client is a node's Router on the network: it gives each Txn and Read a token unique across its
// process's starts, sends each to the loop hosting its replica, and feeds the router the answers,
// its timer and lost peers. Its calls leave every send in out.Actions, as NetSends, and none in
// out.Sends; the KVs of out.Reads alias the client's buffer until its next call.
type Client struct {
	R     *Router
	next  uint64
	loops map[replicaAt]uint32
	// looped names the groups SetLoop named a loop of.
	looped map[uint64]bool
	ans    Answer
	rans   ReadAnswer
	kvs    []KV
	buf    []byte
	// greeted is each peer loop greeted since it was last lost, greetAt when the client greets
	// the lost ones again, and hello the greeting's scratch.
	greeted map[core.NodeID]bool
	greetAt core.Tick
	hello   Read
}

type replicaAt struct {
	node  uint32
	group uint64
}

// NewClient wires r to the network. inc names this start of the process and must differ between
// starts, as the network driver's seed does: it fills bits 32 to 62 of every token, so a server
// that answers a Txn of an earlier start cannot settle one of this start's.
func NewClient(r *Router, inc uint64) *Client {
	return &Client{R: r, next: inc << 32 &^ ServerToken, loops: map[replicaAt]uint32{}, looped: map[uint64]bool{}, greeted: map[core.NodeID]bool{}}
}

// SetLoop names the loop of node hosting group's replica, which is loop 0 until named, unless
// another of the group's is named (send). A loop that no longer hosts it forwards what it gets, so
// this is a hint.
func (c *Client) SetLoop(node uint32, group uint64, loop uint32) {
	c.loops[replicaAt{node, group}] = loop
	c.looped[group] = true
	c.R.greetedAll = false
}

// SetMap routes later Txns by the shard map the control-plane group's applied state st commits.
func (c *Client) SetMap(st *State, out *RouterOutput) error {
	m, err := ShardMapOf(st)
	if err != nil {
		return err
	}
	return c.R.SetMap(&m, out)
}

// SetShardMap routes later Txns by m, as Router.SetMap does, and greets its voters at once.
func (c *Client) SetShardMap(ctx *core.Context, m *ShardMap, out *RouterOutput) error {
	if err := c.R.SetMap(m, out); err != nil {
		return err
	}
	c.send(ctx, out)
	return nil
}

// Txn sends t, which stays the caller's and unchanged until an Answer settles it, and returns the
// token its Answer carries, or Route's error.
func (c *Client) Txn(ctx *core.Context, t *Txn, out *RouterOutput) (uint64, error) {
	c.next++
	if err := c.R.Txn(ctx, t, c.next, out); err != nil {
		return 0, err
	}
	c.send(ctx, out)
	return c.next, nil
}

// Read sends rd, which stays the caller's and unchanged until a ReadAnswer settles it, and returns
// the token its ReadAnswer carries, or Router.Read's error.
func (c *Client) Read(ctx *core.Context, rd *Read, out *RouterOutput) (uint64, error) {
	c.next++
	if err := c.R.Read(ctx, rd, c.next, out); err != nil {
		return 0, err
	}
	c.send(ctx, out)
	return c.next, nil
}

// ReadLater is Read, held for the router's election wait before it is sent.
func (c *Client) ReadLater(ctx *core.Context, rd *Read, out *RouterOutput) (uint64, error) {
	c.next++
	if err := c.R.ReadLater(ctx, rd, c.next, out); err != nil {
		return 0, err
	}
	c.send(ctx, out)
	return c.next, nil
}

// Led takes node as group's leader in term, as Router.Led does, and sends what it sends again.
func (c *Client) Led(ctx *core.Context, group, term uint64, node uint32, out *RouterOutput) {
	c.R.Led(ctx, group, term, node, out)
	c.send(ctx, out)
}

// OnEvent takes an Answer or ReadAnswer message, the router's timer or a lost peer; it frees a
// message's buffer and drops one that is neither. An answer whose body does not decode settles its
// Txn or Read as dropped, since the router has no timeout.
func (c *Client) OnEvent(ctx *core.Context, ev *core.Event, out *RouterOutput) {
	if _, kind, _, _ := Peek(&ev.Msg); ev.Kind == core.EvNetRecv && kind == KindReadAnswer {
		c.readAnswer(ctx, ev, out)
	} else if ev.Kind == core.EvNetRecv {
		err := DecodeAnswer(ctx.Pool, &ev.Msg, &c.ans)
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		if _, kind, token, ok := Peek(&ev.Msg); err != nil && ok && kind == KindAnswer {
			c.ans = Answer{Token: token, Result: Result{FailedCheck: -1}, Err: raft.ErrProposalDropped}
			err = nil
		}
		if err == nil {
			c.R.Answer(ctx, &c.ans, out)
		}
	} else {
		if ev.Kind == core.EvPeerLost && c.greeted[ev.Peer] {
			delete(c.greeted, ev.Peer)
			c.R.greetedAll = false
			if c.greetAt <= ctx.Now {
				c.greetAt = ctx.Now + electionWait
			}
		}
		c.R.OnEvent(ctx, ev, out)
	}
	c.send(ctx, out)
}

// readAnswer copies a ReadAnswer's KVs into the client's buffer, frees the message's and hands
// the answer to the router.
func (c *Client) readAnswer(ctx *core.Context, ev *core.Event, out *RouterOutput) {
	c.rans.KVs = c.kvs[:0]
	if err := DecodeReadAnswer(ctx.Pool, &ev.Msg, &c.rans); err != nil {
		_, _, token, _ := Peek(&ev.Msg)
		c.rans = ReadAnswer{Token: token, KVs: c.rans.KVs[:0], Err: raft.ErrProposalDropped}
	}
	c.buf = c.buf[:0]
	for _, kv := range c.rans.KVs {
		c.buf = append(append(c.buf, kv.Key...), kv.Value...)
	}
	for i, off := 0, 0; i < len(c.rans.KVs); i++ {
		kv := &c.rans.KVs[i]
		kl, n := off+len(kv.Key), off+len(kv.Key)+len(kv.Value)
		kv.Key, kv.Value = c.buf[off:kl:kl], c.buf[kl:n:n]
		off = n
	}
	c.kvs = c.rans.KVs
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	c.R.ReadAnswer(ctx, &c.rans, out)
}

// send turns the router's sends, and its greetings, into NetSends; a Txn or Read the pool has no
// buffer for is answered with the pool's error, sent nowhere. One to a node of no named loop in a
// group that names loops, as a leader a NotLeader named whose disk the membership left out, or whose
// voters the map does not list yet, is answered NotLeader naming none, so the router holds it and
// tries the voters it knows: sent, it would reach the node's loop 0, which hosts no replica, or wait
// on a node that is down.
func (c *Client) send(ctx *core.Context, out *RouterOutput) {
	c.greet(ctx, out)
	for i := 0; i < len(out.Sends); i++ {
		s := out.Sends[i]
		loop, ok := c.loops[replicaAt{s.Node, s.Group}]
		if !ok && (c.looped[s.Group] || c.R.unlisted(s.Group)) {
			if s.Read != nil {
				c.rans = ReadAnswer{Token: s.Token, Err: NotLeader{Group: s.Group}}
				c.R.ReadAnswer(ctx, &c.rans, out)
			} else {
				c.ans = Answer{Token: s.Token, Result: Result{FailedCheck: -1}, Err: NotLeader{Group: s.Group}}
				c.R.Answer(ctx, &c.ans, out)
			}
			continue
		}
		a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: s.Node, Loop: loop}, Reply: true}
		if s.Read != nil {
			if err := EncodeRead(ctx.Pool, s.Group, s.Token, s.Read, &a.Msg); err != nil {
				c.rans = ReadAnswer{Token: s.Token, Err: err}
				c.R.ReadAnswer(ctx, &c.rans, out)
				continue
			}
		} else if err := EncodeTxn(ctx.Pool, s.Group, s.Token, s.Txn, &a.Msg); err != nil {
			c.ans = Answer{Token: s.Token, Result: Result{FailedCheck: -1}, Err: err}
			c.R.Answer(ctx, &c.ans, out)
			continue
		}
		out.Actions = append(out.Actions, a)
	}
	out.Sends = out.Sends[:0]
}

// greet sends each voter's loop not greeted since its connection was lost a Read under token 0,
// whose answer finds no flight: an owner's asks reach the client only on a connection it opened.
// A loss or a failed encoding puts the next greeting an election wait off.
func (c *Client) greet(ctx *core.Context, out *RouterOutput) {
	r := c.R
	if r.greetedAll {
		return
	}
	if ctx.Now < c.greetAt {
		r.arm(c.greetAt, out)
		return
	}
	r.greetedAll = true
	for i := range r.m.Groups {
		g := &r.m.Groups[i]
		for _, v := range g.Voters {
			p := core.NodeID{Node: v.Node, Loop: c.loops[replicaAt{v.Node, g.ID}]}
			if c.greeted[p] {
				continue
			}
			c.hello = Read{Start: g.Start, End: append(append(c.hello.End[:0], g.Start...), 0), Limit: 1}
			a := core.Action{Kind: core.ActNetSend, Peer: p, Reply: true}
			if EncodeRead(ctx.Pool, g.ID, 0, &c.hello, &a.Msg) != nil {
				r.greetedAll, c.greetAt = false, ctx.Now+electionWait
				continue
			}
			c.greeted[p] = true
			out.Actions = append(out.Actions, a)
		}
	}
	if !r.greetedAll {
		r.arm(c.greetAt, out)
	}
}

// ServerToken is set in every token a Server proposes under, and in no other proposer's.
const ServerToken = 1 << 63

// ErrServerToken reports a Txn handed a shard under a token with ServerToken set.
var ErrServerToken = errors.New("meta: token has ServerToken set")

// Server answers the Txns peers' routers send to a node's replicas: it proposes each under a
// token of its own, answers at once with any error Shard.Txn returns, and sends each answer the
// replica gives back to the loop the Txn came from. A replica on the round driver gathers the Txns
// that arrive while backpressure holds its round in flight, which the disk does not bound, so the
// server refuses one with ErrOverloaded while Held of its group's are proposed and unanswered.
// Lease is how long a new owner's grace period waits on a session before asking to evict it, and
// Recall how long a drain does. Unread reports whether the server's loop holds back a peer's
// connection for want of a buffer, reading nothing more of it, nil for never.
type Server struct {
	Held   int
	Lease  core.Tick
	Recall core.Tick
	Unread func(core.NodeID) bool
	// Ctl marks the control plane's own server, whose group no session's Txn reaches: it holds no
	// session table, and keeps no floor.
	Ctl   bool
	next  uint64
	waits map[uint64]wait
	held  map[uint64]int
	t     Txn
	a     Answer
	rd    Read
	ra    ReadAnswer
	scan  ScanResult
	plant readPlants
	reg   registry
	// behind are the messages held for a session table or a floor, and ready unhold's scratch; ft is
	// the Txn that raises a floor.
	behind, ready []heldMsg
	heldBytes     int
	ft            Txn
	fplant        floorPlants
	// purgers are the purgers of the groups whose leader the server serves, pending their Txns
	// awaiting answers, and pt and pbuf the Txn they propose.
	purgers []purger
	pending []purgeTxn
	pt      Txn
	pbuf    []byte
	pplant  purgePlants
	// BadPurges counts the reads of purge entries that do not decode and the passes over a volume
	// with no record in the shard, whose entries name no pool, which the purger passes over.
	BadPurges uint64
	// window, every and remember are PurgeWindow, PurgeProgress and purgeLeft, which a test lowers.
	window, remember int
	every            uint64
}

// readPlants are bugs a test plants: a leader that answers Reads without its lease, and a
// replica that answers them whether or not it leads.
type readPlants struct {
	noLease, anyReplica bool
}

// ServerHeld is a new Server's Held.
const ServerHeld = 1024

// wait is a Txn proposed: its group, the loop and token it came under, the inode it makes an
// orphan, if any, and the first it puts a purge entry of, if any.
type wait struct {
	group    uint64
	peer     core.NodeID
	token    uint64
	orphan   inodeAt
	orphaned bool
	purge    inodeAt
	purges   bool
	// from is who sent it, and shard the replica, where it asks for an open.
	from  Sender
	shard *Shard
}

// NewServer makes a server.
func NewServer() *Server {
	return &Server{Held: ServerHeld, Lease: SessionLease, Recall: RecallTimeout, waits: map[uint64]wait{}, held: map[uint64]int{}, reg: newRegistry(),
		window: PurgeWindow, remember: purgeLeft, every: PurgeProgress}
}

// Serve takes ev, a Txn message, and proposes it on s, the replica of its group Peek names, or
// nil when the node hosts none, which answers NotLeader naming no leader. out is s's output for
// the call, and Serve frees the message's buffer.
func (sv *Server) Serve(ctx *core.Context, ev *core.Event, s *Shard, out *Output, acts []core.Action) []core.Action {
	group, _, token, ok := Peek(&ev.Msg)
	err := DecodeTxn(ctx.Pool, &ev.Msg, &sv.t)
	switch {
	case !ok:
	case err != nil:
	case s == nil:
		err = NotLeader{Group: group}
	default:
		var held bool
		if held, err = sv.admits(ctx, ev, group, s); held {
			return acts
		} else if err != nil {
			break
		}
		if o := sv.reg.own(s); o != nil {
			sv.raiseFloor(o, func(t *Txn, token uint64) error { return s.submit(ctx, t, token, out) })
		}
		sv.next++
		local := ServerToken | sv.next
		if err = s.submit(ctx, &sv.t, local, out); err == nil {
			sv.waits[local] = sv.wait(group, s, ev.Peer, token)
		}
	}
	return sv.refuse(ctx, ev, group, token, ok, err, acts)
}

// ServeRound is Serve for a, a replica on the round driver, or nil when the node hosts none of
// the group. The Txn waits before it is proposed, as the replica may answer it within the call,
// and the frees the server holds go in its entry, as a round of their own would hold it up.
func (sv *Server) ServeRound(ctx *core.Context, ev *core.Event, a *RoundShard, acts []core.Action) []core.Action {
	group, _, token, ok := Peek(&ev.Msg)
	err := DecodeTxn(ctx.Pool, &ev.Msg, &sv.t)
	switch {
	case !ok:
	case err != nil:
	case a == nil || a.Err() != nil:
		err = NotLeader{Group: group}
	case sv.held[group] >= sv.Held:
		err = ErrOverloaded
	default:
		var held bool
		if held, err = sv.admits(ctx, ev, group, a.Shard()); held {
			return acts
		} else if err != nil {
			break
		}
		sv.next++
		local := ServerToken | sv.next
		sv.waits[local] = sv.wait(group, a.Shard(), ev.Peer, token)
		sv.held[group]++
		if a.Shard() != nil {
			acts = sv.free(ctx, a.Shard(), acts, func(t *Txn, token uint64) error { return a.gather(ctx, t, token) })
		}
		if acts, err = a.submit(ctx, &sv.t, local, acts); err != nil {
			sv.release(local)
		}
	}
	return sv.refuse(ctx, ev, group, token, ok, err, acts)
}

// ServeRead takes ev, a Read message, and answers it from s, the replica of its group Peek names,
// or nil when the node hosts none: from s's applied state while its lease read holds, which is
// the leader's state at an instant within the Read's round trip, and otherwise NotLeader, naming
// the leader a follower heard, or none from a leader without its lease, so the router tries again.
// It frees the message's buffer.
func (sv *Server) ServeRead(ctx *core.Context, ev *core.Event, s *Shard, acts []core.Action) []core.Action {
	group, _, token, ok := Peek(&ev.Msg)
	err := DecodeRead(ctx.Pool, &ev.Msg, &sv.rd)
	sv.ra = ReadAnswer{Token: token}
	switch {
	case !ok:
	case err != nil:
	case s == nil:
		err = NotLeader{Group: group}
	case !sv.serves(ctx, s):
		err = s.notLeader()
	case sv.waitsToRead(ctx, s):
		if sv.hold(ctx, ev, group, sv.rd.Floor, true) {
			return acts
		}
		err = ErrBehind
	default:
		if err = s.Scan(sv.rd.Start, sv.rd.End, sv.rd.Limit, &sv.scan); err == nil {
			sv.ra.KVs, sv.ra.More = sv.scan.KVs, sv.scan.More
		}
		if err == nil && sv.rd.Reg != RegNone {
			err = sv.reg.register(group, &sv.rd, sv.scan.KVs, sv.reg.own(s))
		}
		if err == nil && sv.rd.Reg == RegDrained {
			sv.ra.KVs = sv.reg.pending(s, &sv.rd, sv.ra.KVs)
			var k Key
			if DecodeKey(sv.rd.Start, &k) == nil {
				sv.hint(inodeAt{group, k.Volume, k.Inode})
			} else {
				sv.wake(group)
			}
		}
	}
	if ok {
		sv.ra.Err = err
		a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if EncodeReadAnswer(ctx.Pool, group, &sv.ra, &a.Msg) != nil {
			sv.ra = ReadAnswer{Token: token, Err: raft.ErrProposalDropped}
			_ = EncodeReadAnswer(ctx.Pool, group, &sv.ra, &a.Msg)
		}
		acts = append(acts, a)
	}
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	return acts
}

// waitsToRead reports whether s's leader must hold sv.rd.
func (sv *Server) waitsToRead(ctx *core.Context, s *Shard) bool {
	if sv.Ctl {
		return false
	}
	o := sv.reg.own(s)
	return o != nil && (!o.settle(s) || !sv.reg.takes(o, sv.rd.Floor, true, ctx.Now, &sv.fplant))
}

func (sv *Server) serves(ctx *core.Context, s *Shard) bool {
	switch {
	case s.closed:
		return false
	case sv.plant.anyReplica:
		return true
	case sv.plant.noLease:
		return s.raft.Leader() == s.id
	}
	return s.raft.LeaseRead(ctx)
}

// refuse frees ev's buffer and answers err, if any, to a Txn that Peek could read.
func (sv *Server) refuse(ctx *core.Context, ev *core.Event, group, token uint64, ok bool, err error, acts []core.Action) []core.Action {
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	if !ok || err == nil {
		return acts
	}
	sv.a = Answer{Token: token, Result: Result{FailedCheck: -1}, Err: err}
	return sv.answer(ctx, group, ev.Peer, acts)
}

// Reply sends each of answers, a replica's, under a token Serve proposed under to the loop the
// Txn came from, and leaves the others, which are their proposers'.
func (sv *Server) Reply(ctx *core.Context, answers []Answer, acts []core.Action) []core.Action {
	for i := range answers {
		if sv.reg.answered(&answers[i]) || sv.reg.floorAnswered(&answers[i]) || sv.purgeAnswered(&answers[i]) {
			continue
		}
		w, ok := sv.release(answers[i].Token)
		if !ok {
			continue
		}
		if w.orphaned {
			sv.reg.look(w.orphan)
		}
		if w.purges && answers[i].Err == nil && answers[i].Result.FailedCheck < 0 {
			sv.hint(w.purge)
		}
		sv.a = answers[i]
		sv.a.Token, sv.a.Result.Opened = w.token, sv.opens(ctx, &w, &answers[i])
		acts = sv.answer(ctx, w.group, w.peer, acts)
	}
	return acts
}

// wait is the wait of sv.t, sent to s of group under token from peer.
func (sv *Server) wait(group uint64, s *Shard, peer core.NodeID, token uint64) wait {
	at, ok := puts(group, &sv.t, SlotOrphan)
	purge, purges := puts(group, &sv.t, SlotPurge)
	w := wait{group: group, peer: peer, token: token, orphan: at, orphaned: ok, purge: purge, purges: purges}
	if sv.t.From.Opens.Inode != 0 {
		w.from, w.shard = sv.t.From, s
	}
	return w
}

// release forgets the Txn proposed under token, if it waits, and returns its wait.
func (sv *Server) release(token uint64) (wait, bool) {
	w, ok := sv.waits[token]
	if !ok {
		return w, false
	}
	delete(sv.waits, token)
	if sv.held[w.group]--; sv.held[w.group] <= 0 {
		delete(sv.held, w.group)
	}
	return w, true
}

// answer sends sv.a to peer. An answer the pool has no buffer for goes inline as dropped, which
// promises nothing about the Txn, as the router has no timeout and must hear one.
func (sv *Server) answer(ctx *core.Context, group uint64, peer core.NodeID, acts []core.Action) []core.Action {
	a := core.Action{Kind: core.ActNetSend, Peer: peer, Reply: true}
	if EncodeAnswer(ctx.Pool, group, &sv.a, &a.Msg) != nil {
		sv.a = Answer{Token: sv.a.Token, Result: Result{FailedCheck: -1}, Err: raft.ErrProposalDropped}
		_ = EncodeAnswer(ctx.Pool, group, &sv.a, &a.Msg)
	}
	return append(acts, a)
}
