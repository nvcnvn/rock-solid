package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A read called after the node's lease ran out sees another node's close before it, though the
// daemon has in hand an attribute request whose fetch was served before that close:
//   - a process reads f, 4096 bytes, and keeps it open; once the kernel's timeout ran out another
//     process opens or stats f, and the fetch reads the size, 4096;
//   - the node's lease runs out, and another node writes 8192 bytes over f and closes it;
//   - the first process reads f again: the kernel sends a GETATTR, which the mount holds;
//   - the fetch's answer comes, then the lease runs again and the mount serves the GETATTR.
//
// An answer of size 4096 written meanwhile would land after the GETATTR was sent, so the kernel
// would drop the GETATTR's answer and end the read at the old size.
func TestAReadAfterALapseSeesACloseThoughAnOlderFetchIsAnsweredInIt(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(k *sim.Mount, q *sim.Process)
	}{
		{"an open's LOOKUP", func(k *sim.Mount, _ *sim.Process) { k.Process(2).Open("f", 0) }},
		{"a stat's GETATTR", func(_ *sim.Mount, q *sim.Process) { q.Stat() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, 2*sim.PageSize)
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, old))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
			h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
			var now core.Tick
			k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
			k.NoGap = true
			h.m.left = meta.SessionLease
			h.kernel(k, -1)
			p, q := k.Process(0), k.Process(1)
			for _, pr := range []*sim.Process{p, q} {
				pr.Open("f", 0)
				h.kernel(k, -1)
			}
			p.Read(0, len(fresh))
			h.kernel(k, -1)
			if p.Busy() || !bytes.Equal(p.Data, old) {
				t.Fatalf("the first read gave %d bytes, busy %v", len(p.Data), p.Busy())
			}

			now = 2 * cacheTime
			h.held = true
			c.ask(k, q)
			h.kernel(k, 1)
			for waits, _ := attrWait(h.m.ops[0]); waits == 0; waits, _ = attrWait(h.m.ops[0]) {
				for _, rd := range h.take() {
					h.answerRead(rd)
				}
				h.serve()
			}
			rds := h.take()
			served := make([][]meta.KV, len(rds))
			for i, rd := range rds {
				served[i] = h.scanNow(rd)
			}

			h.m.left = 0
			h.data[ino] = fresh
			a := h.attr(ino)
			a.Size, a.Mtime = uint64(len(fresh)), a.Mtime+1e9
			h.setAttr(ino, a)
			p.Read(0, len(fresh))
			getattr, ok := k.Read()
			if !ok {
				t.Fatal("the read after the timeout sent no GETATTR")
			}
			h.held = false
			for i, rd := range rds {
				h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
			}
			h.serve()
			h.deliver(k)

			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			h.deliver(k)
			h.frame(k, getattr)
			h.kernel(k, -1)
			if p.Busy() || p.Errno != 0 || !bytes.Equal(p.Data, fresh) {
				t.Fatalf("the read returned %d bytes, errno %d, busy %v, not the %d the other node closed before it", len(p.Data), p.Errno, p.Busy(), len(fresh))
			}
		})
	}
}

// An answer held in a lapse waits for the lease alone. Its mount answers a drain meanwhile, and when
// its session was fenced the next one ends each: an open's LOOKUP and a stat's GETATTR with the
// attributes of now, and a GETATTR through a handle of the fenced session with EIO.
func TestAnAttributeAnswerHeldInALapseEndsWithTheNextSession(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	look := h.lookup(meta.RootInode, "f")
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	read := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
	h.replies = nil
	h.m.left = 0
	h.settle()
	if len(h.replies) != 0 || h.m.Pending() != 3 {
		t.Fatalf("in the lapse the mount answered %d requests, %d left in hand", len(h.replies), h.m.Pending())
	}
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.settle()
	h.wantRegs(meta.RegDrained)

	a := h.attr(ino)
	a.Size, a.Mtime = 8192, a.Mtime+1e9
	h.setAttr(ino, a)
	h.m.SetSession(8, &h.out)
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.held = false
	h.settle()
	if e := h.entry(look); e.Attr.Size != 8192 {
		t.Errorf("the open's LOOKUP gave size %d, want 8192", e.Attr.Size)
	}
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(stat)); err != nil || a.Size != 8192 {
		t.Errorf("the stat gave size %d, %v, want 8192", a.Size, err)
	}
	h.errno(read, EIO)
	if h.m.Pending() != 0 {
		t.Errorf("%d requests still in hand", h.m.Pending())
	}
}

// closedSize is the size of f once another node closed it (closes).
const closedSize = 8192

func (h *mount) answered(u uint64) bool {
	return slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u })
}

// closedFile is a mount whose root holds f, 4096 bytes, closed, and which answers only what the test does.
func closedFile(t *testing.T) (*mount, uint64) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.regs, h.held = nil, true
	return h, ino
}

// closes stores another node's close of closedSize bytes.
func (h *mount) closes(ino uint64) {
	a := h.attr(ino)
	a.Size, a.Mtime, a.Ctime = closedSize, a.Mtime+1e9, a.Ctime+1e9
	h.setAttr(ino, a)
}

// answerNext answers the machine's oldest question to its opener, the store or the owner.
func (h *mount) answerNext() {
	h.t.Helper()
	switch {
	case len(h.openers) > 0:
		tok := h.openers[0].Token
		h.openers = h.openers[1:]
		h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
	case len(h.sent) > 0:
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
	case len(h.reads) > 0:
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
	default:
		h.t.Fatal("the machine waits for no answer")
	}
	h.serve()
}

// openThere sends an open(2) with O_CREAT and flags of f, which the kernel holds as absent.
func (h *mount) openThere(flags uint32) (fuseproto.Request, uint64) {
	r := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: flags | 1}
	return r, h.send(r)
}

// servedThen has the owner serve reads, then another node close f, then between run, before the machine
// hears what was served.
func (h *mount) servedThen(ino uint64, reads []Read, between func()) {
	served := make([][]meta.KV, len(reads))
	for i, rd := range reads {
		served[i] = h.scanNow(rd)
	}
	h.closes(ino)
	between()
	for i, rd := range reads {
		h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
	}
	h.serve()
}

// The same for a read called beside an open(2) with O_CREAT of f, which the kernel held as absent: the lapse
// comes while its registration, which reads the attributes, or the question for its opener is out.
func TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse(t *testing.T) {
	for _, asking := range []bool{false, true} {
		t.Run(fmt.Sprintf("its opener asked for %v", asking), func(t *testing.T) {
			h, ino := closedFile(t)
			_, u := h.openThere(0)
			for len(h.regs) == 0 && !slices.ContainsFunc(h.reads, func(rd Read) bool { return rd.Reg == meta.RegOpen }) {
				h.answerNext()
			}
			for asking && len(h.openers) == 0 {
				h.answerNext()
			}
			h.servedThen(ino, h.take(), func() { h.m.left = 0 })
			if len(h.openers) > 0 {
				h.answerNext()
			}
			if h.answered(u) {
				t.Fatalf("answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, closedSize)
			}
			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			h.held = false
			for len(h.openers) > 0 {
				h.answerNext()
			}
			h.settle()
			if e := h.entry(u); e.Attr.Size != closedSize {
				t.Errorf("answered size %d once the lease ran again, after a close of %d", e.Attr.Size, closedSize)
			}
		})
	}
}

// A read called after another node's close sees it though a SETATTR of the file on the reader's node is
// answered only then, with the lease running and with it out:
//   - a process keeps f, 4096 bytes, open; another sets its times, or its size to 4096, and the Txn lands;
//   - another node writes 8192 bytes over f and closes it;
//   - the first process reads f, and the kernel sends a GETATTR;
//   - the Txn's answer comes, then the GETATTR is served.
//
// The kernel takes a SETATTR's attributes unchecked and then drops the GETATTR's answer. One of the size has it
// drop every other answer until its own, so its own comes first.
func TestAReadSeesACloseThoughASetattrIsAnsweredAfterIt(t *testing.T) {
	const set = 5e18
	for _, c := range []struct {
		name  string
		call  func(q *sim.Process)
		lapse bool
		// rides has the GETATTR's own fetch answered first, so that it waits for the SETATTR's.
		rides bool
	}{
		{"utimes", func(q *sim.Process) { q.Utimes(set) }, false, false},
		{"utimes, the lease out", func(q *sim.Process) { q.Utimes(set) }, true, false},
		{"utimes, one fetch for both", func(q *sim.Process) { q.Utimes(set) }, false, true},
		{"truncate", func(q *sim.Process) { q.Truncate(sim.PageSize) }, false, false},
		{"truncate, one fetch for both", func(q *sim.Process) { q.Truncate(sim.PageSize) }, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, 2*sim.PageSize)
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, old))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
			var now core.Tick
			k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
			h.kernel(k, -1)
			p, q := k.Process(0), k.Process(1)
			for _, pr := range []*sim.Process{p, q} {
				pr.Open("f", 0)
				h.kernel(k, -1)
			}
			p.Read(0, len(fresh))
			h.kernel(k, -1)

			now = 2 * cacheTime
			h.held = true
			c.call(q)
			h.kernel(k, 1)
			h.settleToTxn()
			if len(h.openers) > 0 {
				h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Call: CallTruncate}, &h.out)
				h.openers = h.openers[1:]
				h.serve()
				h.settleToTxn()
			}
			txn := h.takeSent()[0]
			landed := h.apply(txn.Txn)
			h.data[ino] = fresh
			a := h.attr(ino)
			a.Size, a.Mtime, a.Ctime = uint64(len(fresh)), a.Mtime+1e9, a.Ctime+1
			h.setAttr(ino, a)
			p.Read(0, len(fresh))
			getattr, ok := k.Read()
			if !ok {
				t.Fatal("the read after the timeout sent no GETATTR")
			}
			if c.lapse {
				h.m.left = 0
			} else {
				h.frame(k, getattr)
			}
			getattrs := h.take()
			h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
			h.serve()
			h.deliver(k)
			if c.rides {
				h.reads = append(getattrs, h.reads...)
			} else {
				h.reads = append(h.reads, getattrs...)
			}
			h.held = false
			if c.lapse {
				h.m.left = meta.SessionLease
				h.m.Leased(&h.ctx, &h.out)
				h.serve()
				h.deliver(k)
				h.frame(k, getattr)
			}
			h.settle()
			h.deliver(k)
			h.kernel(k, -1)
			if p.Busy() || q.Busy() || p.Errno != 0 || !bytes.Equal(p.Data, fresh) {
				t.Fatalf("the read returned %d bytes, errno %d, busy %v and %v, not the %d the other node closed before it", len(p.Data), p.Errno, p.Busy(), q.Busy(), len(fresh))
			}
		})
	}
}

// Each answer that carries a file's attributes shows another node's close once a stat of the file came
// after it, and what its own call set: a chmod's and a utimes' SETATTR, a LINK, and a CREATE with
// O_TRUNC that finds the file. It succeeds though its second read fails, and beside no later request
// it reads nothing more. An entry's attributes get no timeout when that read fails, or beside a later LOOKUP that
// has not read its name.
func TestAnAnswerWithAttributesIsReadAgainOnlyBesideALaterRequest(t *testing.T) {
	const newSize = 8192
	const none, stat, failing, lookup = "nothing", "a stat", "a stat, and a read that fails", "a LOOKUP"
	for _, c := range []struct {
		name string
		req  func(ino uint64) fuseproto.Request
		own  func(a *fuseproto.Attr) bool
	}{
		{"chmod", func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
		}, func(a *fuseproto.Attr) bool { return a.Mode&0o777 == 0o640 }},
		{"utimes of the access time", func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrAtime, Atime: 77}}
		}, func(a *fuseproto.Attr) bool { return a.Atime == 77 }},
		{"link", func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
		}, func(a *fuseproto.Attr) bool { return a.Nlink == 2 }},
		{"create over it", func(uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1}
		}, func(*fuseproto.Attr) bool { return true }},
	} {
		for _, later := range []string{none, stat, failing, lookup} {
			t.Run(c.name+", then "+later, func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
				h.held = true
				u := h.send(c.req(ino))
				h.settleToTxn()
				txns := h.takeSent()
				if c.name == "create over it" {
					// Its create finds the name, and it goes on to cut the file.
					h.answerTxn(txns[0])
					h.serve()
					h.settleToTxn()
					h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
					h.serve()
					h.settleToTxn()
					txns = h.takeSent()
				}
				landed := h.apply(txns[0].Txn)
				a := h.attr(ino)
				a.Size, a.Mtime, a.Ctime = newSize, a.Mtime+1e9, a.Ctime+1
				h.setAttr(ino, a)
				var after uint64
				switch later {
				case stat, failing:
					after = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
				case lookup:
					h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("other")})
				}
				out := h.take()
				h.m.TxnDone(&h.ctx, txns[0].Token, &landed, nil, &h.out)
				again := slices.Clone(h.out.Reads)
				h.serve()
				if want := after != 0; (len(again) != 0) != want {
					t.Fatalf("%d reads after the Txn's answer, want some: %v", len(again), want)
				}
				if later == failing {
					h.take()
					h.m.ReadFailed(&h.ctx, again[0].Token, &h.out)
					h.serve()
				}
				h.reads = append(h.reads, out...)
				h.held = false
				h.settle()
				var got fuseproto.Attr
				var err error
				lasts := later == none || later == stat
				timeout := lasts
				if b := h.ok(u); c.req(ino).Opcode == fuseproto.OpSetattr {
					_, _, got, err = fuseproto.DecodeAttrOut(b)
				} else {
					var e fuseproto.Entry
					e, err = fuseproto.DecodeEntry(b[:128])
					got, timeout = e.Attr, e.AttrValid != 0 || e.AttrValidNsec != 0
				}
				if err != nil || !c.own(&got) || later == stat && got.Size != newSize || timeout != lasts {
					t.Errorf("answered %+v, a timeout %v, %v", got, timeout, err)
				}
				if after != 0 {
					h.ok(after)
				}
				if n := h.m.Pending(); n != 0 {
					t.Errorf("%d requests still in hand", n)
				}
			})
		}
	}
}

// A CREATE with O_TRUNC beside later stats registers its open again when the file's owner failed, before the
// cut was answered or while the attributes were read again, and its answer shows a close that came before the
// last stat.
func TestACreateRegisteredAgainShowsAnotherNodesClose(t *testing.T) {
	const newSize = 8192
	for _, late := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		h.held = true
		create := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1})
		h.settleToTxn()
		h.answerTxn(h.takeSent()[0]) // Its create finds the name.
		h.serve()
		h.settleToTxn()
		h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
		h.serve()
		h.settleToTxn()
		cut := h.takeSent()[0]
		stats := []uint64{h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})}
		h.regs = nil
		if !late {
			h.m.Reclaim(nil)
		}
		h.answerTxn(cut)
		h.serve()
		if late {
			h.m.Reclaim(nil)
		}
		for len(h.regs) == 0 && len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		if len(h.regs) != 1 {
			t.Fatalf("late %v: %d registrations, want 1", late, len(h.regs))
		}
		stats = append(stats, h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		for _, rd := range h.take() {
			h.answerRead(rd)
		}
		a := h.attr(ino)
		a.Size, a.Mtime, a.Ctime = newSize, a.Mtime+1e9, a.Ctime+1
		h.setAttr(ino, a)
		h.serve()
		h.held = false
		h.settle()
		if e := h.entry(create); e.NodeID != ino || e.Attr.Size != newSize {
			t.Errorf("late %v: the CREATE answered %+v", late, e)
		}
		for _, u := range stats {
			h.ok(u)
		}
		if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{ino}) {
			t.Errorf("late %v: a later reclaim names %v", late, got)
		}
		if n := h.m.Pending(); n != 0 {
			t.Errorf("late %v: %d requests still in hand", late, n)
		}
	}
}

// A chmod is answered though three processes stat its file, each again as soon as it is answered, and a
// read of the file comes in every round trip.
func TestAChmodIsAnsweredThoughRequestsKeepComing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}})
	h.settleToTxn()
	txn := h.takeSent()[0]
	var stats [3]uint64
	more := func(round int) {
		if i := round % len(stats); stats[i] == 0 || h.answered(stats[i]) {
			stats[i] = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		}
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
	}
	more(0)
	h.answerTxn(txn)
	h.serve()
	for round := range 8 {
		reads := h.take()
		more(round + 1)
		for _, rd := range reads {
			h.answerRead(rd)
			h.serve()
		}
		if h.answered(u) {
			return
		}
	}
	t.Fatal("no answer in 8 round trips")
}

// A chmod whose Txn landed waits for the lease to answer, but the file's owner does not: its drain is answered in the
// lapse, and a truncate's space freed.
func TestADrainIsAnsweredWhileAChmodIsHeldInALapse(t *testing.T) {
	h, ino := closedFile(t)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}})
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.m.left = 0
	h.answerTxn(txn)
	h.serve()
	h.settle()
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.settle()
	h.wantRegs(meta.RegDrained)
	if h.answered(u) {
		t.Fatal("the chmod was answered in the lapse")
	}
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.settle()
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(u)); err != nil || a.Mode&0o777 != 0o640 {
		t.Errorf("the chmod answered mode %o, %v", a.Mode, err)
	}
}

// A chmod or link of f lands beside a later stat, and a process that had f open since before the daemon restarted and
// its session was fenced closes it while the daemon reads the attributes again. That read fails: the call answers with
// what it set, though the close had the daemon forget the file.
func TestAChangeIsAnsweredWholeThoughTheFileIsClosedMeanwhile(t *testing.T) {
	for name, req := range map[string]fuseproto.Request{
		"chmod": {Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}},
		"link":  {Opcode: fuseproto.OpLink, NodeID: meta.RootInode, Name: []byte("g")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
			h.ok(h.datasync(ino, fh))
			h.crash()
			h.m.SetSession(8, &h.out)
			h.serve()
			h.held = true
			if req.OldNodeID = ino; req.NodeID == 0 {
				req.NodeID = ino
			}
			u := h.send(req)
			h.settleToTxn()
			txn := h.takeSent()[0]
			stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			later := h.take()
			h.answerTxn(txn)
			h.serve()
			again := h.take()
			h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
			h.settle()
			for _, rd := range again {
				h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
			}
			h.serve()
			h.reads = append(h.reads, later...)
			h.held = false
			h.settle()
			var got fuseproto.Attr
			if b := h.ok(u); name == "link" {
				got = h.entry(u).Attr
			} else if _, _, a, err := fuseproto.DecodeAttrOut(b); err != nil {
				t.Fatal(err)
			} else {
				got = a
			}
			if want := h.attr(ino); uint64(got.Mode) != want.Mode || got.Size != 4096 || uint64(got.Nlink) != want.Nlink {
				t.Errorf("answered mode %o, size %d, %d links; the file has %o, 4096, %d", got.Mode, got.Size, got.Nlink, want.Mode, want.Nlink)
			}
			h.ok(stat)
			if h.m.Pending() != 0 {
				t.Errorf("%d requests still in hand", h.m.Pending())
			}
		})
	}
}

// open(2) with O_CREAT, or mknod(2), makes f. Before the kernel has the answer another node renames f to g, writes it and
// closes it, and a process here opens g: its LOOKUP waits for the attributes. The kernel takes the first answer
// unchecked and drops the LOOKUP's, so the first gets no timeout, and the next read asks again. Beside a LOOKUP of
// another file, or of a name not read yet, the answer keeps its timeout: a program that makes files pays nothing.
func TestACallThatMadeItsFileHidesNoCloseFromALaterOpen(t *testing.T) {
	const raced, unread, unrelated = "a LOOKUP of its new name", "a LOOKUP whose name is not read", "a LOOKUP of another file"
	for name, req := range map[string]fuseproto.Request{
		"create": {Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1},
		"mknod":  {Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644},
	} {
		for _, beside := range []string{raced, unread, unrelated} {
			t.Run(name+" beside "+beside, func(t *testing.T) {
				h := newMount(t, Config{})
				d := h.mkdir(meta.RootInode, "d")
				h.create(d, "h")
				h.held = true
				u := h.send(req)
				of := func(u uint64) *op {
					return h.m.ops[slices.IndexFunc(h.m.ops, func(o *op) bool { return o.req.Unique == u })]
				}
				for h.settleToTxn(); !made(of(u)); h.settleToTxn() {
					h.answerNext()
				}
				sent := h.takeSent()
				txn, ino := sent[len(sent)-1], of(u).child
				landed := h.apply(txn.Txn)
				if beside == raced {
					other := h.another()
					other.ok(other.rename(meta.RootInode, "f", d, "g"))
					h.closes(ino)
				}
				look := h.lookup(d, map[string]string{raced: "g", unread: "h", unrelated: "h"}[beside])
				if beside != unread {
					for attr, _ := attrWait(of(look)); attr == 0; attr, _ = attrWait(of(look)) {
						h.answerNext()
					}
				}
				out := h.take()
				h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
				h.serve()
				h.settle()
				if !h.answered(u) || h.answered(look) {
					t.Fatal("not the order wanted", h.answered(u), h.answered(look))
				}
				if e := h.entry(u); (e.AttrValid != 0 || e.AttrValidNsec != 0) == (beside == raced) {
					t.Errorf("answered size %d with a timeout of %d s", e.Attr.Size, e.AttrValid)
				}
				h.reads, h.held = out, false
				h.settle()
				if e := h.entry(look); beside == raced && e.Attr.Size != closedSize {
					t.Errorf("the open of g got size %d, not %d", e.Attr.Size, closedSize)
				}
			})
		}
	}
}
