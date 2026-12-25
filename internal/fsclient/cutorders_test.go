package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// cutOrder has a node write past the end of a file, uncommitted, and then change its size by a call. While the call is on
// its way its answers come in any order, a Txn's may be lost, once applied or not, the node's session may end, its daemon
// may die, and another node truncates the file or extends it over chunks it allocates. Once the call returned, the node
// writes "new" and syncs it, and any purge runs once the node drained. It returns what the run did and what is wrong:
// bytes of the synced write another node does not read, or bytes a truncate cut that it does.
func cutOrder(t *testing.T, seed uint64, p plants) (log []string, bad string) {
	r := rand.New(rand.NewPCG(seed, 556))
	say := func(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) }
	h := newMount(t, Config{})
	h.m.plant = p
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	sizes := []uint64{0, 1, 3, 6, 9, core.ChunkSize - 2, core.ChunkSize, core.ChunkSize + 5}
	pick := func() uint64 { return sizes[r.IntN(len(sizes))] }
	a := h.attr(ino)
	a.Size, a.AllocEnd = pick(), 2
	h.setAttr(ino, a)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	off := pick()
	h.ok(h.write(ino, fh, off, []byte("oldoldold")))
	say("size %d, \"oldoldold\" written at %d", a.Size, off)

	call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: pick()}}
	cutTo := call.Setattr.Size
	switch r.IntN(6) {
	case 0:
		call, cutTo = truncOpen, 0
	case 1:
		call.Setattr.Valid |= fuseproto.AttrMtime | fuseproto.AttrMtimeNow
	case 2:
		call.Setattr.Valid, call.Setattr.Fh = call.Setattr.Valid|fuseproto.AttrFh, fh
	case 3:
		call = fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: ino, Fh: fh, Length: max(pick(), 1)}
		cutTo = 1 << 40
	}
	say("%v size %d length %d valid %#x", call.Opcode, call.Setattr.Size, call.Length, call.Setattr.Valid)
	h.held = true
	call.Unique = h.send(call)

	drained, open := int64(0), true
	answered := func() bool {
		return slices.ContainsFunc(h.replies, func(b []byte) bool { return bytes.Equal(b[8:16], le64(call.Unique)) })
	}
	ended, others := false, 0
	one := func(faults bool) bool {
		n := len(h.reads) + len(h.sent) + len(h.chunks) + len(h.openers)
		if _, pending := h.purgeOf(ino); pending && r.IntN(4) == 0 {
			if at := h.attr(ino).Ctime; drained == at || !open {
				say("the purge runs")
				h.purgeNow(ino)
			} else {
				say("the node is asked to drain")
				h.m.Drain(&h.ctx, h.ask(ino), &h.out)
				h.serve()
			}
			return true
		}
		if faults && others < 2 && r.IntN(12) == 0 {
			others++
			o, was, b := meta.FS{Volume: vol}, h.attr(ino), h.attr(ino)
			b.Ctime, b.Mtime = b.Ctime+1, b.Mtime+1
			pg, pending := h.purgeOf(ino)
			var err error
			if to := pick(); to < was.Size {
				say("another node cuts the file to %d", to)
				b.Size = to
				pp := &pg
				if !pending {
					pp = nil
				}
				err = o.Truncate(ino, &was, &b, pp)
			} else if !pending {
				say("another node extends the file to %d", to)
				b.Size, b.AllocEnd = to, 2
				err = o.Extend(ino, &was, &b)
			} else {
				return true
			}
			if err != nil {
				t.Fatal(err)
			}
			if res := h.apply(&o.Txn); res.FailedCheck != -1 {
				t.Fatal(res)
			}
			return true
		}
		if faults && !ended && r.IntN(12) == 0 {
			ended, open = true, false
			if r.IntN(2) == 0 {
				say("the session ends")
				h.m.SetSession(h.m.cfg.Session+1, &h.out)
				h.serve()
				return true
			}
			say("the daemon dies and its session")
			h.reads, h.sent, h.openers, h.chunks = nil, nil, nil, nil
			h.restartLost(call.Unique)
			h.m.plant = p
			call.Unique = h.resend(call)
			return true
		}
		if n == 0 {
			return false
		}
		i := r.IntN(n)
		if i < len(h.reads) {
			rd := h.reads[i]
			h.reads = slices.Delete(h.reads, i, i+1)
			if rd.Reg == meta.RegDrained {
				say("the node drained")
				drained = h.attr(ino).Ctime
			}
			if rd.Reg == meta.RegOpen {
				open = true
			}
			h.answerRead(rd)
		} else if i -= len(h.reads); i < len(h.sent) {
			s := h.sent[i]
			h.sent = slices.Delete(h.sent, i, i+1)
			lost := faults && r.IntN(4) == 0
			if lost && r.IntN(2) == 0 {
				say("a Txn is lost")
				h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
				h.serve()
				return true
			}
			var res meta.Result
			if err := h.s.Apply(s.Txn, &res); err != nil {
				say("a Txn meets %v", err)
				h.m.TxnDone(&h.ctx, s.Token, nil, err, &h.out)
				h.serve()
				return true
			}
			say("a Txn lands: failed check %d, replayed %t; size %d", res.FailedCheck, res.Replayed, h.attr(ino).Size)
			if lost {
				say("its answer is lost")
				h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
			} else {
				h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
			}
		} else if i -= len(h.sent); i < len(h.chunks) {
			c := h.chunks[i]
			h.chunks = slices.Delete(h.chunks, i, i+1)
			h.answerChunk(c)
		} else {
			tok := h.openers[0].Token
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true, Call: CallTruncate}, &h.out)
		}
		h.serve()
		return true
	}
	for i := 0; !answered(); i++ {
		if i > 5000 {
			return log, "the call never returns"
		}
		one(i < 200)
	}
	errno, _ := h.reply(call.Unique)
	say("the call returns %d", errno)
	if errno != 0 {
		cutTo = 1 << 40
	}
	finish := func(u uint64) int32 {
		t.Helper()
		for range 5000 {
			if slices.ContainsFunc(h.replies, func(b []byte) bool { return bytes.Equal(b[8:16], le64(u)) }) {
				e, _ := h.reply(u)
				return e
			}
			one(false)
		}
		return -1
	}
	if e := finish(h.lookup(meta.RootInode, "f")); e != 0 {
		return log, fmt.Sprintf("a lookup failed with %d", e)
	}
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
	if e := finish(u); e != 0 {
		return log, fmt.Sprintf("an open failed with %d", e)
	}
	_, body := h.reply(u)
	op, err := fuseproto.DecodeOpen(body)
	if err != nil {
		t.Fatal(err)
	}
	fh = op.Fh
	finish(h.sync(fuseproto.OpFsync, ino, fh)) // Hears of a loss.
	at := pick()
	say("\"new\" is written at %d", at)
	if e := finish(h.write(ino, fh, at, []byte("new"))); e != 0 {
		return log, fmt.Sprintf("the write failed with %d", e)
	}
	early := r.IntN(2) == 0
	if early {
		if e := finish(h.sync(fuseproto.OpFsync, ino, fh)); e != 0 {
			return log, fmt.Sprintf("the fsync failed with %d", e)
		}
		say("synced")
	}
	for range 400 {
		one(false)
	}
	if e := finish(h.sync(fuseproto.OpFsync, ino, fh)); e != 0 {
		return log, fmt.Sprintf("the fsync failed with %d", e)
	}
	if _, pending := h.purgeOf(ino); pending {
		return log, "a purge never ends"
	}
	h.held = false
	o := otherNode(h)
	o.m.plant = plants{}
	o.held = false
	o.reads, o.sent, o.chunks, o.openers = nil, nil, nil, nil
	o.entry(o.lookup(meta.RootInode, "f"))
	ofh := o.open(ino).Fh
	if got := string(o.read(ino, ofh, at, 3)); got != "new" {
		return log, fmt.Sprintf("another node reads %q at %d of the \"new\" that was synced", got, at)
	}
	for q := uint64(0); q < 2*core.ChunkSize; q += core.ChunkSize {
		for _, from := range []uint64{q, q + core.ChunkSize - 64} {
			for i, c := range o.read(ino, ofh, from, 64) {
				if at0 := from + uint64(i); at0 >= cutTo && (at0 < at || at0 >= at+3) && c != 0 {
					return log, fmt.Sprintf("byte %d reads %q after a truncate to %d", at0, c, cutTo)
				}
			}
		}
	}
	return log, ""
}

const cutOrders = 300

func le64(u uint64) []byte {
	b := make([]byte, 8)
	for i := range b {
		b[i] = byte(u >> (8 * i))
	}
	return b
}

// See cutOrder. The review of #556 ran it over 12,000 seeds.
func TestACallThatSetsTheSizeLosesNoLaterSyncedWriteInAnyOrder(t *testing.T) {
	bads := 0
	for seed := range uint64(cutOrders) {
		if log, bad := cutOrder(t, seed, plants{}); bad != "" {
			t.Errorf("seed %d: %s\n%q", seed, bad, log)
			if bads++; bads == 5 {
				return
			}
		}
	}
}
