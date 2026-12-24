package fsclient

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The points of a resent truncate at which resendOrder has other events happen.
const (
	beforeResend = iota // the successor serves, the call is not sent again yet
	beforeCut           // its Txn is sent and has not landed
	afterCut            // the cut landed, its record has not answered
	betweenReads        // of the two reads after the record's answer one is served
	afterAnswer         // the call returned
	resendPoints
)

type resendEvent struct {
	at   int
	kind byte // W: this node writes past the size, w: inside it, C: another node cuts, M: another node's chmod, P: a drain, and the purge if it ended, G: a stat, S: an fsync
}

// resendOrder is one order of events around a truncate that a record answers.
type resendOrder struct {
	call       byte // t: truncate, o: open(O_TRUNC) of a name the kernel holds, which sets the mtime too, c: open with O_CREAT and O_TRUNC
	size       uint64
	own        bool // the cut that lands is the successor's own, its answer lost, not the dead daemon's
	entryFirst bool // the purge entry is read before the attributes
	writeBack  bool
	events     []resendEvent
	plant      bool
	landed     bool // the dead daemon's cut landed before its successor read the file, not after
}

func (c resendOrder) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "call %c to %d own %v entryFirst %v writeBack %v:", c.call, c.size, c.own, c.entryFirst, c.writeBack)
	for _, e := range c.events {
		fmt.Fprintf(&b, " %c@%d", e.kind, e.at)
	}
	return b.String()
}

// resendEnd is what an order leaves: what a read on the node finds once the call returned, what the store
// holds once all is purged and synced, and the writes acknowledged after the last cut landed.
type resendEnd struct {
	stat, left   uint64
	read, stored string
	sync         int32
	due          []string
	call         int32
}

// smallMount is newMount with a pool of 4 MiB, which a run of thousands of mounts makes in no time.
func smallMount(t *testing.T, cfg Config) *mount {
	s, err := meta.NewState(lsm.Config{MaxPiece: 64 << 10}, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := meta.FS{Volume: vol}
	if err := f.Root(&rootAttr); err != nil {
		t.Fatal(err)
	}
	cfg.Volume, cfg.Session, cfg.Mount, cfg.Exported, cfg.SlotLimit = vol, 7, 1, true, 1<<20
	m := New(cfg)
	m.left = meta.SessionLease
	m.node(meta.RootInode).attr = rootAttr
	h := &mount{t: t, m: m, s: s, call: CallTruncate, ctx: core.Context{Pool: sim.NewPool(4<<20, 1<<16)}, now: 1_000_000_000, data: map[uint64][]byte{}, vers: map[core.ChunkID]uint64{}}
	h.apply(&f.Txn)
	return h
}

func runResendOrder(t *testing.T, c resendOrder) (end resendEnd) {
	cfg := Config{}
	if c.writeBack {
		cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
	}
	h := smallMount(t, cfg)
	h.mkdir(meta.RootInode, "warm")
	maker := otherNode(h)
	ino, _ := maker.create(meta.RootInode, "f")
	maker.appendClose(ino, 0, "123")
	call := truncOpen
	if c.call != 'c' {
		call = fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: c.size}}
		if c.call == 'o' {
			call.Setattr.Valid |= fuseproto.AttrMtime | fuseproto.AttrMtimeNow
		}
	}
	first := h.killedAt(&call, truncates(h, ino))
	clock, lastCut := 0, 0
	if c.landed {
		h.apply(first.Txn)
		clock, lastCut = 1, 1
	}
	h.restart()
	h.m.plant.replayShowsCut = c.plant
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh

	type wr struct {
		u    uint64
		off  uint64
		data string
		acks int
	}
	var writes []wr
	var rest []Read
	var restTx []TxnSend
	var restCh []ChunkCall
	// beside runs f with the call's own answers set aside, then answers what f started, a few polls of the purge entry included.
	beside := func(f func()) {
		reads, sent, chunks := h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks, h.held = rest, restTx, restCh, true
		f()
		for polls := 0; polls < 3; {
			i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll })
			switch {
			case i > 0:
				h.reads[0], h.reads[i] = h.reads[i], h.reads[0]
			case i < 0 && len(h.sent) == 0 && len(h.chunks) > 0:
				ch := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(ch)
				h.serve()
				continue
			case i < 0 && len(h.sent) > 0:
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.answerTxn(s)
				h.serve()
				continue
			case i < 0 && len(h.reads) > 0:
				polls++
			case i < 0:
				polls = 3
				continue
			}
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		rest, restTx, restCh = h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks = reads, sent, chunks
		clock++
		for i := range writes {
			if writes[i].acks == 0 && h.replied(writes[i].u) {
				writes[i].acks = clock
			}
		}
	}
	purge := func() {
		if _, ok := h.purgeOf(ino); !ok {
			beside(func() {})
			return
		}
		p, _ := h.purgeOf(ino)
		beside(func() { h.m.Drain(&h.ctx, h.ask(ino), &h.out); h.serve() })
		for _, o := range h.m.ops {
			if o.req.Opcode == opDrain {
				return
			}
		}
		h.purges(ino, p)
		beside(func() {})
	}
	letter := byte('a')
	at := func(point int) {
		for _, e := range c.events {
			if e.at != point {
				continue
			}
			switch e.kind {
			case 'W', 'w':
				off := uint64(3)
				if e.kind == 'w' {
					off = 0
				}
				data := strings.Repeat(string(letter), 3)
				letter++
				beside(func() { writes = append(writes, wr{u: h.write(ino, fh, off, []byte(data)), off: off, data: data}) })
			case 'C', 'M':
				old := h.attr(ino)
				a := old
				a.Ctime = meta.Ctime(&old, 0)
				f := meta.FS{Volume: vol}
				var err error
				if e.kind == 'M' {
					a.Mode ^= 0o022
					err = f.SetAttr(ino, &old, &a, nil)
				} else {
					if old.Size == 0 {
						continue
					}
					a.Size, a.Mtime = old.Size-1, a.Mtime+1
					var pending *meta.Purge
					if p, ok := h.purgeOf(ino); ok {
						pending = &p
					}
					err = f.Truncate(ino, &old, &a, pending)
				}
				if err != nil {
					t.Fatal(err)
				}
				if r := h.apply(&f.Txn); r.FailedCheck != -1 {
					t.Fatal(r)
				}
				if clock++; e.kind == 'C' {
					lastCut = clock
				}
			case 'P':
				purge()
			case 'G':
				beside(func() { h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
			case 'S':
				beside(func() { h.sync(fuseproto.OpFsync, ino, fh) })
			}
		}
	}
	h.reads, h.sent, h.chunks, h.held = nil, nil, nil, true
	if !c.own && !c.landed {
		if r := h.apply(first.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		clock++
		lastCut = clock
	}
	at(beforeResend)
	h.held = true
	u := h.resend(call)
	next := func() TxnSend { // the call's next cut, all but its polls of the purge entry answered
		is := truncates(h, ino)
		for range 1000 {
			h.serve()
			poll := func(rd Read) bool { return !rd.Poll }
			i := slices.IndexFunc(h.reads, poll)
			switch {
			case len(h.openers) > 0:
				tok := h.openers[0].Token
				h.openers = h.openers[1:]
				h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
			case i >= 0:
				rd := h.reads[i]
				h.reads = slices.Delete(h.reads, i, i+1)
				h.answerRead(rd)
			case len(h.chunks) > 0:
				ch := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(ch)
			case len(h.sent) > 0:
				s := h.sent[0]
				h.sent = h.sent[1:]
				if is(s.Txn) {
					return s
				}
				h.answerTxn(s)
			default:
				return TxnSend{}
			}
		}
		t.Fatalf("%v: the call never rests", c)
		return TxnSend{}
	}
	cut := next()
	at(beforeCut)
	for i := 0; cut.Txn != nil && !h.replied(u); i++ {
		if i > 20 {
			t.Fatalf("%v: the call sends its cut for ever", c)
		}
		if i == 0 && c.own {
			r := h.apply(cut.Txn)
			if r.FailedCheck == -1 && !r.Replayed {
				clock++
				lastCut = clock
				h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
				h.serve()
				at(afterCut)
				h.held = true
				cut = next()
				continue
			}
			h.m.TxnDone(&h.ctx, cut.Token, &r, nil, &h.out)
		} else {
			r := h.apply(cut.Txn)
			if r.FailedCheck == -1 && !r.Replayed && c.size <= h.attr(ino).Size {
				clock++
				lastCut = clock
			}
			if !c.own {
				at(afterCut)
			}
			h.held = true
			h.m.TxnDone(&h.ctx, cut.Token, &r, nil, &h.out)
		}
		h.serve()
		if len(h.reads) == 2 && c.entryFirst {
			h.reads[0], h.reads[1] = h.reads[1], h.reads[0]
		}
		if len(h.reads) == 2 {
			h.step()
		}
		at(betweenReads)
		h.held = true
		cut = next()
	}
	// What waits for a purge gets it.
	for i := 0; !h.replied(u); i++ {
		if i > 40 {
			t.Fatalf("%v: the call never returns", c)
		}
		rest, h.reads = append(rest, h.reads...), nil
		restTx, h.sent = append(restTx, h.sent...), nil
		restCh, h.chunks = append(restCh, h.chunks...), nil
		purge()
	}
	end.call, _ = h.reply(u)
	at(afterAnswer)
	view := func() (uint64, string) {
		var g, r uint64
		beside(func() { g = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
		beside(func() {
			r = h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64})
		})
		if !h.replied(g) || !h.replied(r) {
			return 1 << 60, "waits"
		}
		_, b := h.reply(g)
		_, _, a, err := fuseproto.DecodeAttrOut(b)
		if err != nil {
			t.Fatal(err)
		}
		return a.Size, string(h.ok(r))
	}
	end.stat, end.read = view()
	end.left = h.attr(ino).Size
	for _, w := range writes {
		if w.acks > lastCut {
			end.due = append(end.due, fmt.Sprintf("%d:%s", w.off, w.data))
		}
	}
	for range 4 {
		purge()
	}
	var s uint64
	beside(func() { s = h.sync(fuseproto.OpFsync, ino, fh) })
	for range 4 {
		purge()
	}
	if !h.replied(s) {
		t.Fatalf("%v: the fsync never returns", c)
	}
	end.sync, _ = h.reply(s)
	h.held = false
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	end.stored = string(o.read(ino, o.open(ino).Fh, 0, 64))
	return end
}

func lost(what, base string, off int, data string) string {
	if len(base) >= off+3 && base[off:off+3] == data {
		return "REGRESSION: a write since the last cut is not " + what
	}
	return "a write since the last cut is not " + what + ", nor without the rule"
}

// Each order of up to DEPTH events around the call, run with the rule and without it (replayShowsCut): the rule ends the
// claim of no write acknowledged since the last cut. SHARDOF="i n" runs one order in n.
func TestAResentCutsRuleCostsNoWriteInAnyOrder(t *testing.T) {
	depth := 1
	fmt.Sscan(os.Getenv("DEPTH"), &depth)
	var shard, shards = 0, 1
	fmt.Sscan(os.Getenv("SHARDOF"), &shard, &shards)
	kinds := "WwCMPGS"
	n, bad := 0, map[string]int{}
	var walk func(ev []resendEvent)
	check := func(c resendOrder) {
		n++
		if n%shards != shard {
			return
		}
		c.plant = false
		got := runResendOrder(t, c)
		c.plant = true
		base := runResendOrder(t, c)
		var why string
		switch {
		case got.call != 0:
			why = "call fails"
		case got.stored != base.stored || got.sync != base.sync:
			why = "stored differs"
		case got.stat == 1<<60:
			return
		case len(got.due) == 0 && got.stat > got.left:
			why = fmt.Sprint("a stat shows more than the store holds and nothing is due, base ", base.stat > base.left)
		}
		for k, d := range got.due {
			var off int
			var data string
			fmt.Sscanf(d, "%d:%s", &off, &data)
			if slices.ContainsFunc(got.due[k+1:], func(l string) bool { return l[0] == d[0] }) {
				continue
			}
			if len(got.read) < off+3 || got.read[off:off+3] != data {
				why = lost("read", base.read, off, data)
			}
			if len(got.stored) < off+3 || got.stored[off:off+3] != data {
				why = lost("stored", base.stored, off, data)
			}
		}
		if why != "" {
			if bad[why]++; bad[why] <= 6 {
				t.Logf("%s: %v\n   got %+v\n  base %+v", why, c, got, base)
			}
		}
	}
	walk = func(ev []resendEvent) {
		for _, call := range []byte("toc") {
			for i := range 12 {
				for _, size := range []uint64{0, 2} {
					if call != 't' && size != 0 {
						continue
					}
					check(resendOrder{call: call, size: size, own: i%3 == 1, landed: i%3 == 2, entryFirst: i/3&1 != 0, writeBack: i/3&2 != 0, events: ev})
				}
			}
		}
		if len(ev) == depth {
			return
		}
		from := 0
		if len(ev) > 0 {
			from = ev[len(ev)-1].at
		}
		for at := from; at < resendPoints; at++ {
			for _, k := range []byte(kinds) {
				walk(append(ev[:len(ev):len(ev)], resendEvent{at, k}))
			}
		}
	}
	walk(nil)
	t.Logf("%d orders, %v", n, bad)
	for why, k := range bad {
		if !strings.HasSuffix(why, "nor without the rule") && !strings.HasSuffix(why, "base true") {
			t.Errorf("%d orders: %s", k, why)
		}
	}
}
