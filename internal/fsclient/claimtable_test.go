package fsclient

import (
	"strings"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ended is a write that this node acknowledged: at is where it starts, stored whether the file's size covered it since, ours whether a Txn of the
// node's own did that, gone whether another node's truncate cut it, and during whether it was acknowledged while a call's Txn was on its way.
type ended struct {
	at                         uint64
	data                       string
	stored, ours, gone, during bool
}

// ledger is what a program of one node may count on: its writes, by what the store did to the file.
type ledger struct {
	h      *mount
	ino    uint64
	writes []ended
}

func (l *ledger) wrote(fh, at uint64, data string) {
	l.h.t.Helper()
	u := l.h.write(l.ino, fh, at, []byte(data))
	l.h.moves()
	l.h.ok(u)
	l.writes = append(l.writes, ended{at: at, data: data})
	l.moved(false)
}

// moved notes the writes that the file's size covers now, after a Txn, one of the node's own if ours.
func (l *ledger) moved(ours bool) {
	size := l.h.attr(l.ino).Size
	for i := range l.writes {
		w := &l.writes[i]
		if !w.stored && !w.gone && w.at+uint64(len(w.data)) <= size {
			w.stored, w.ours = true, ours
		}
	}
}

func (l *ledger) cut(size uint64) {
	l.h.t.Helper()
	l.h.cutElsewhere(l.ino, size)
	for i := range l.writes {
		w := &l.writes[i]
		w.gone = w.gone || w.at+uint64(len(w.data)) > size
	}
}

// size is what a stat on the node shows: the file's, or the end of a write it lacks, which one cut counts as until the drain. The node can't tell
// whether a write that ended while a call was on its way came before that call landed and another node's truncate, or after both, so it may
// show that one until the drain too, which most is.
func (l *ledger) size(drained bool) (size, most uint64) {
	size = l.h.attr(l.ino).Size
	most = size
	for _, w := range l.writes {
		end := w.at + uint64(len(w.data))
		if !w.stored && (!w.gone || !drained) {
			size = max(size, end)
		}
		if w.during && !drained {
			most = max(most, end)
		}
	}
	return size, max(size, most)
}

// after is what a stat on the node shows once it drained the file.
func (l *ledger) after() uint64 {
	size, _ := l.size(true)
	return size
}

// sizeCall is a call that stores the size of a file.
type sizeCall struct {
	name string
	q    fuseproto.Request
	// warm is a call that reads nothing before its first Txn, and pre one that sends a Txn only for a write before it.
	warm, pre bool
}

func sizeCalls() []sizeCall {
	size := func(valid uint32) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: valid, Size: lateSize + 12, Mtime: 5}}
	}
	alloc := func(flags uint32, off, n uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpFallocate, OpFlags: flags, Offset: off, Length: n}
	}
	far := []byte("far")
	return []sizeCall{
		{"fallocate", alloc(0, 0, lateSize+12), false, false},
		{"fallocate after a write", alloc(0, 0, lateSize+12), false, true},
		{"zero range", alloc(fuseproto.FallocZeroRange, lateSize+10, 2), false, false},
		{"truncate", size(fuseproto.AttrSize), false, false},
		{"truncate after a write", size(fuseproto.AttrSize), false, true},
		{"truncate and utimes back", size(fuseproto.AttrSize | fuseproto.AttrMtime), false, false},
		{"truncate and utimes back after a write", size(fuseproto.AttrSize | fuseproto.AttrMtime), false, true},
		{"utimes back", size(fuseproto.AttrMtime), false, true},
		{"raise", fuseproto.Request{Opcode: fuseproto.OpWrite, Offset: core.ChunkSize, Size: 3, Data: far}, true, true},
		{"copy", fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, OutOffset: core.ChunkSize, Length: 3}, true, true},
		{"close", fuseproto.Request{Opcode: fuseproto.OpFlush}, true, true},
		{"fsync", fuseproto.Request{Opcode: fuseproto.OpFsync}, true, true},
	}
}

// sizeOrder is an order of what happens to a sizeCall: the build that lands, how the node hears of it, the node's own write, what comes between
// the landing and the answer, what follows the call, and whether an fsync goes beside it.
type sizeOrder struct {
	lands, answer, write, event, then string
	beside                            bool
}

// early reports whether a build before the last lands.
func (r *sizeOrder) early() bool { return r.lands == "first build" || r.lands == "second of three" }

// Every call that stores the size of a file, built once or built again beside a copy of its first build; the build that lands; whether its own
// answer or, that lost, its replay record says so; and what comes between its landing and the answer. After it a stat shows the file's size, or
// the end of a write not stored yet, and an fsync returns 0 and leaves each write that no truncate cut for another node to read, after a restart
// too if all were stored. A record of an earlier build does not tell which writes that one stored, so the node keeps its claim on all past the
// size it reads: only there may a stat show a cut write until the drain, and a restart report it lost.
func TestACallThatStoresTheSizeLeavesTheNodeTheClaimOnWhatItDidNot(t *testing.T) {
	for _, c := range sizeCalls() {
		for _, lands := range []string{"built once", "last build", "first build"} {
			for _, event := range []string{"nothing", "cut", "cut inside", "grown", "written"} {
				c.runs(t, sizeOrder{lands: lands, event: event})
			}
		}
	}
}

// The same of a call built three times. Its first Txn was lost and never lands, its second lands late or its third does, and the record of the
// second must not pass for the third's, though both were built again: the node would give up its claim on a write that only the third covered,
// and an fsync would return 0 over it.
func TestACallBuiltThreeTimesTellsTheRecordOfItsSecondBuildFromItsLast(t *testing.T) {
	for _, c := range sizeCalls() {
		for _, lands := range []string{"last of three", "second of three"} {
			for _, event := range []string{"nothing", "cut", "cut inside", "cut twice", "cut then grown", "grown", "written"} {
				c.runs(t, sizeOrder{lands: lands, event: event})
				c.runs(t, sizeOrder{lands: lands, event: event, beside: true})
			}
		}
	}
}

// runs runs c in r with each answer, write and end that it can have.
func (c *sizeCall) runs(t *testing.T, r sizeOrder) {
	for _, r.answer = range []string{"own answer", "record"} {
		if r.early() && r.answer == "own answer" {
			continue
		}
		for _, r.write = range []string{"no write", "write before", "write after"} {
			if !c.pre && (r.write == "write after" || r.write == "write before" && !r.early()) {
				continue // It waits for the call, whose node knows of no write past the size.
			}
			for _, r.then = range []string{"drain", "restart"} {
				name := c.name + "/" + r.lands + "/" + r.answer + "/" + r.write + "/" + r.event + "/" + r.then
				if r.beside {
					name += "/fsync beside"
				}
				t.Run(name, func(t *testing.T) { c.run(t, r) })
			}
		}
	}
}

func (c *sizeCall) run(t *testing.T, r sizeOrder) {
	h, ino, fh := lateFile(t)
	l := &ledger{h: h, ino: ino}
	q := c.q
	q.NodeID, q.Fh, q.Setattr.Fh = ino, h.open(ino).Fh, fh
	if q.Opcode == fuseproto.OpCopyFileRange {
		src, sfh := h.create(meta.RootInode, "source")
		h.ok(h.write(src, sfh, 0, []byte("far")))
		h.ok(h.sync(fuseproto.OpFsync, src, sfh))
		q.NodeID, q.Fh, q.OutNodeID, q.OutFh = src, sfh, ino, fh
	}
	if c.pre {
		l.wrote(fh, lateSize+3, "old456")
	}
	var u uint64
	var first *meta.Txn
	if r.lands == "built once" {
		h.held = true
		u = h.send(q)
	} else {
		if r.lands == "second of three" || r.lands == "last of three" {
			u, first = h.builtThrice(ino, q)
		} else {
			u, first = h.builtTwice(ino, q, c.warm)
		}
		if r.beside {
			h.moves()
			h.sync(fuseproto.OpFsync, ino, fh)
		}
		h.moves()
		h.drainsAndPurges(ino)
		l.writes = nil // The other node's truncate cut it.
		if c.pre {
			l.wrote(fh, lateSize+3, "mid45")
		}
	}
	if r.write == "write before" && r.early() {
		l.wrote(fh, lateSize+3, "newer56")
	}
	s := h.nextTxn()
	if r.write == "write before" && !r.early() {
		l.wrote(fh, lateSize+3, "newer56")
		l.writes[len(l.writes)-1].during = true
	}
	lands := s.Txn
	if r.early() {
		lands = first
	}
	res := h.apply(lands)
	if res.FailedCheck != -1 || res.Replayed {
		t.Fatalf("the Txn: %+v", res)
	}
	l.moved(true)
	if r.write == "write after" {
		l.wrote(fh, lateSize+4, "newer6789")
	}
	switch r.event {
	case "cut":
		l.cut(1)
	case "cut twice":
		l.cut(lateSize + 5)
		l.cut(1)
	case "cut inside":
		l.cut(lateSize + 5)
	case "grown", "cut then grown":
		if r.event == "cut then grown" {
			l.cut(1)
		}
		a := h.attr(ino)
		a.Size, a.Mtime, a.Ctime = lateSize+40, a.Mtime+1, a.Ctime+1
		h.setAttr(ino, a)
	case "written":
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
	}
	l.moved(false)
	if r.early() {
		res = h.apply(s.Txn)
	} else if r.answer == "record" {
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		s = h.nextTxn()
		res = h.apply(s.Txn)
	}
	if res.Replayed != (r.answer == "record") {
		t.Fatalf("the answer: %+v", res)
	}
	h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
	h.moves()
	for i := 0; i < 20 && len(h.sent) > 0; i++ {
		h.answerTxn(h.nextTxn())
		l.moved(true)
		h.moves()
	}
	unsure := strings.HasPrefix(r.event, "cut") && r.early()
	drained := false
	if _, purging := h.purgeOf(ino); purging && len(h.reads) > 0 {
		h.drainsAndPurges(ino) // The call waits for the purge.
		drained = true
		for i := 0; i < 20 && len(h.sent)+len(h.reads) > 0; i++ {
			h.answerTxn(h.nextTxn())
			h.moves()
		}
	}
	h.held = false
	h.ok(u)
	l.moved(true)
	if r.then == "restart" {
		stored := true
		for _, w := range l.writes {
			stored = stored && w.ours
		}
		h.crash()
		h.entry(h.lookup(meta.RootInode, "f"))
		h.held = true
		f := h.sync(fuseproto.OpFsync, ino, fh)
		h.moves()
		for i := 0; i < 20 && len(h.sent)+len(h.reads) > 0; i++ {
			if _, purging := h.purgeOf(ino); purging {
				h.drainsAndPurges(ino)
			}
			if len(h.sent)+len(h.reads) > 0 {
				h.answerTxn(h.nextTxn())
			}
			h.moves()
		}
		if errno, _ := h.reply(f); errno != 0 && stored && !unsure {
			t.Errorf("an fsync after a restart answers errno %d, though every write was stored", errno)
		}
		return
	}
	own := uint64(0) // The bytes of the call itself, which follow its raise: before the cut or after it.
	if q.Opcode == fuseproto.OpWrite || q.Opcode == fuseproto.OpCopyFileRange {
		own = core.ChunkSize + 3
	}
	if got := h.getattrSize(ino); !unsure {
		want, most := l.size(drained)
		if got != want && got != most && got != max(want, own) {
			t.Errorf("a stat shows %+d, want %+d", int64(got)-lateSize, int64(want)-lateSize)
		}
	}
	if _, purging := h.purgeOf(ino); purging {
		h.drainsAndPurges(ino)
	}
	if got, want := h.getattrSize(ino), l.after(); got != want && got != max(want, own) {
		t.Errorf("a stat after the drain shows %+d, want %+d", int64(got)-lateSize, int64(want)-lateSize)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	ofh, want := o.open(ino).Fh, map[uint64]byte{}
	for _, w := range l.writes {
		for i := range w.data {
			if delete(want, w.at+uint64(i)); !w.gone {
				want[w.at+uint64(i)] = w.data[i]
			}
		}
	}
	for at, b := range want {
		if got := o.read(ino, ofh, at, 1); string(got) != string(b) {
			t.Errorf("another node reads %q at %+d, where %q was synced", got, at-lateSize, b)
		}
	}
}

// The same of the calls that cut a file, which keep it until they end, so that no first build lands after another node's truncate, and of one
// that makes it: the node's writes from before the call are gone, one after it is there, and what another node did to the file before the answer
// shows.
func TestACallThatCutsOrMakesAFileLeavesTheNodeTheClaimOnWhatCameAfter(t *testing.T) {
	fresh := truncOpen
	fresh.Name = []byte("new")
	for name, q := range map[string]fuseproto.Request{
		"truncate": {Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 2}},
		"open":     truncOpen,
		"create":   fresh,
	} {
		for _, record := range []bool{false, true} {
			for _, write := range []bool{false, true} {
				for _, event := range []string{"nothing", "cut", "grown"} {
					n := name + "/own answer"
					if record {
						n = name + "/record"
					}
					if write {
						n += "/write after"
					}
					t.Run(n+"/"+event, func(t *testing.T) {
						h, ino, fh := lateFile(t)
						h.create(meta.RootInode, "warm file") // It draws the numbers that a CREATE's file may get.
						if q.Opcode == fuseproto.OpSetattr {
							q.NodeID = ino
						}
						h.ok(h.write(ino, fh, lateSize+3, []byte("old456")))
						h.held = true
						u := h.send(q)
						if name == "open" {
							h.refusedAt(h.nextTxn()) // The name is there.
						}
						s := h.nextTxn()
						res := h.apply(s.Txn)
						if res.FailedCheck != -1 {
							t.Fatalf("the Txn: %+v", res)
						}
						if name == "create" {
							ino = res.Updated[len(res.Updated)-1]
						}
						l := &ledger{h: h, ino: ino}
						switch event {
						case "cut":
							l.cut(1)
						case "grown":
							a := h.attr(ino)
							a.Size, a.Mtime, a.Ctime = 40, a.Mtime+1, a.Ctime+1
							h.setAttr(ino, a)
						}
						l.moved(false)
						if record {
							h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
							s = h.nextTxn()
							if res = h.apply(s.Txn); !res.Replayed {
								t.Fatalf("the answer: %+v", res)
							}
						}
						h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
						h.moves()
						h.held = false
						h.ok(u)
						if name == "create" {
							h.entry(h.lookup(meta.RootInode, "new"))
							fh = h.open(ino).Fh
						}
						if got, want := h.getattrSize(ino), h.attr(ino).Size; got != want {
							t.Errorf("a stat shows %d, want %d", got, want)
						}
						h.drainsAndPurges(ino)
						if write {
							l.wrote(fh, 3, "newer")
						}
						if got, want := h.getattrSize(ino), l.after(); got != want {
							t.Errorf("a stat after the drain shows %d, want %d", got, want)
						}
						h.ok(h.sync(fuseproto.OpFsync, ino, fh))
						o := otherNode(h)
						at := "f"
						if name == "create" {
							at = "new"
						}
						o.entry(o.lookup(meta.RootInode, at))
						ofh := o.open(ino).Fh
						for _, w := range l.writes {
							if got := string(o.read(ino, ofh, w.at, uint32(len(w.data)))); got != w.data {
								t.Errorf("another node reads %q of the %q that was synced", got, w.data)
							}
						}
						if got := string(o.read(ino, ofh, lateSize+3, 6)); got != "" {
							t.Errorf("another node reads %q past the end", got)
						}
					})
				}
			}
		}
	}
}

// An open with O_TRUNC whose daemon stopped once the file was cut goes again to its successor, where a program wrote the file since. The record
// answers for a cut older than that write, so the node keeps its claim: the open and a stat show the write, and an fsync stores it.
func TestAnOpenAnsweredByTheCutOfAnEarlierDaemonKeepsTheClaimOnWhatCameAfter(t *testing.T) {
	h, ino, fh := lateFile(t)
	h.create(meta.RootInode, "warm file") // It draws the numbers that a CREATE's file may get.
	h.held = true
	open := truncOpen
	open.Unique = h.send(open)
	h.refusedAt(h.nextTxn()) // The name is there.
	if r := h.apply(h.nextTxn().Txn); r.FailedCheck != -1 {
		t.Fatalf("the cut: %+v", r)
	}
	h.reads, h.sent, h.openers, h.held = nil, nil, nil, false
	h.crash()
	h.entry(h.lookup(meta.RootInode, "f"))
	h.drainsAndPurges(ino)
	h.held = true
	u := h.resend(open)
	s := h.nextTxn()
	w := h.write(ino, fh, 3, []byte("newer"))
	h.answerTxn(h.nextTxn()) // Its raise.
	h.moves()
	h.ok(w)
	h.answerTxn(s)
	h.held = false
	h.until(never)
	if e := h.entry(u); e.Attr.Size != 8 {
		t.Errorf("the open shows %d bytes, want 8", e.Attr.Size)
	}
	if got := h.getattrSize(ino); got != 8 {
		t.Errorf("a stat shows %d bytes, want 8", got)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	if got := string(o.read(ino, o.open(ino).Fh, 0, 64)); got != "\x00\x00\x00newer" {
		t.Errorf("another node reads %q of the \"newer\" that was synced", got)
	}
}
