package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const vol = 5

var rootAttr = meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2, Mtime: 10, Ctime: 10}

// mount is one machine over a real State, its chunks in memory; it answers every read, Txn and
// chunk call at once unless held.
type mount struct {
	t      *testing.T
	m      *Machine
	s      *meta.State
	ctx    core.Context
	out    Output
	unique uint64
	now    int64
	data   map[uint64][]byte
	// held keeps the calls of the next requests for the test to answer.
	held    bool
	regs    []Read
	reads   []Read
	txns    []meta.Txn
	sent    []TxnSend
	chunks  []ChunkCall
	replies [][]byte
	// creds are the credentials of each process ID beyond a request's, none when nil and no
	// groups and no capability when missing.
	creds map[uint32]*Creds
}

func newMount(t *testing.T, cfg Config) *mount {
	s, err := meta.NewState(lsm.Config{MaxPiece: 64 << 10}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var f meta.FS
	f.Volume = vol
	if err := f.Root(&rootAttr); err != nil {
		t.Fatal(err)
	}
	var r meta.Result
	if err := s.Apply(&f.Txn, &r); err != nil || r.FailedCheck != -1 {
		t.Fatal(err, r)
	}
	cfg.Volume, cfg.Session, cfg.Mount = vol, 7, 1
	if cfg.SlotLimit == 0 {
		cfg.SlotLimit = 1 << 20
	}
	m := New(cfg)
	m.left = meta.SessionLease
	return &mount{t: t, m: m, s: s, ctx: core.Context{Pool: sim.NewPool(64<<20, 1<<16)}, now: 1_000_000_000, data: map[uint64][]byte{}}
}

// apply applies t as a shard does, refusing it first if it does not pass Check.
func (h *mount) apply(t *meta.Txn) meta.Result {
	h.t.Helper()
	if _, err := t.Check(); err != nil {
		h.t.Fatalf("a shard refuses %+v: %v", *t, err)
	}
	var r meta.Result
	if err := h.s.Apply(t, &r); err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *mount) answerRead(rd Read) {
	var r meta.ScanResult
	if err := h.s.Scan(rd.Start, rd.End, rd.Limit, &r); err != nil {
		h.t.Fatal(err)
	}
	h.m.ReadDone(&h.ctx, rd.Token, r.KVs, &h.out)
}

// scanNow is what rd reads of the state as it is now.
func (h *mount) scanNow(rd Read) []meta.KV {
	var r meta.ScanResult
	if err := h.s.Scan(rd.Start, rd.End, rd.Limit, &r); err != nil {
		h.t.Fatal(err)
	}
	return slices.Clone(r.KVs)
}

func (h *mount) answerTxn(s TxnSend) {
	r := h.apply(s.Txn)
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
}

func (h *mount) answerChunk(c ChunkCall) {
	b := h.data[uint64(c.File.Inode)]
	if !c.Read {
		if end := c.Off + uint64(len(c.Data)); end > uint64(len(b)) {
			b = append(b, make([]byte, end-uint64(len(b)))...)
		}
		copy(b[c.Off:], c.Data)
		h.data[uint64(c.File.Inode)] = b
	}
	end := c.Off + uint64(c.N)
	if !c.Read {
		end = c.Off + uint64(len(c.Data))
	}
	for off := c.Off; off < end; off = (off/core.ChunkSize + 1) * core.ChunkSize {
		n := min(end, (off/core.ChunkSize+1)*core.ChunkSize) - off
		done := chunkstore.Completion{Token: c.Token, Off: off, Len: uint32(n), Status: chunkstore.StatusOK}
		if c.Read {
			buf, err := h.ctx.Pool.AllocZeroed(int(off%core.BlockSize + n))
			if err != nil {
				h.t.Fatal(err)
			}
			if off < uint64(len(b)) {
				copy(h.ctx.Pool.Bytes(buf)[off%core.BlockSize:], b[off:min(uint64(len(b)), off+n)])
			}
			done.Buf = buf
		}
		h.m.ChunkDone(&h.ctx, &done, &h.out)
	}
}

// serve answers what the machine emitted until it emits nothing more, or keeps it when held.
func (h *mount) serve() {
	for {
		o := h.out
		h.out = Output{}
		for b := o.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
			h.replies = append(h.replies, bytes.Clone(b[:binary.LittleEndian.Uint32(b)]))
		}
		for _, buf := range o.Data {
			b := h.ctx.Pool.Bytes(buf)
			h.replies = append(h.replies, bytes.Clone(b[:binary.LittleEndian.Uint32(b)]))
			h.ctx.Pool.Free(buf)
		}
		for _, s := range o.Txns {
			h.txns = append(h.txns, *s.Txn)
		}
		for _, rd := range o.Reads {
			if rd.Reg != meta.RegNone {
				h.regs = append(h.regs, rd)
			}
		}
		if h.held {
			h.reads = append(h.reads, o.Reads...)
			h.sent = append(h.sent, o.Txns...)
			h.chunks = append(h.chunks, o.Chunks...)
			return
		}
		if len(o.Reads)+len(o.Txns)+len(o.Chunks)+len(o.Openers) == 0 {
			return
		}
		for _, p := range o.Openers {
			c, ok := h.creds[p.PID]
			if !ok {
				c = &Creds{}
			}
			h.m.OpenerDone(&h.ctx, p.Token, c, &h.out)
		}
		for _, rd := range o.Reads {
			h.answerRead(rd)
		}
		for _, s := range o.Txns {
			h.answerTxn(s)
		}
		for _, c := range o.Chunks {
			h.answerChunk(c)
		}
	}
}

// send hands the machine r and serves it.
func (h *mount) send(r fuseproto.Request) uint64 {
	h.unique += 2
	r.Unique = h.unique
	h.now++
	h.m.Request(&h.ctx, h.now, &r, &h.out)
	h.serve()
	return r.Unique
}

// reply is the reply to unique: its errno and body.
func (h *mount) reply(unique uint64) (int32, []byte) {
	h.t.Helper()
	for _, b := range h.replies {
		if binary.LittleEndian.Uint64(b[8:]) == unique {
			return -int32(binary.LittleEndian.Uint32(b[4:])), b[fuseproto.OutHeaderSize:]
		}
	}
	h.t.Fatalf("no reply to %d", unique)
	return 0, nil
}

func (h *mount) ok(unique uint64) []byte {
	h.t.Helper()
	errno, b := h.reply(unique)
	if errno != 0 {
		h.t.Fatalf("request %d failed with errno %d", unique, errno)
	}
	return b
}

func (h *mount) errno(unique uint64, want fuseproto.Errno) {
	h.t.Helper()
	if errno, _ := h.reply(unique); errno != int32(want) {
		h.t.Fatalf("request %d: errno %d, want %d", unique, errno, want)
	}
}

func (h *mount) entry(unique uint64) fuseproto.Entry {
	h.t.Helper()
	b := h.ok(unique)
	e, err := fuseproto.DecodeEntry(b[:min(len(b), 128)])
	if err != nil {
		h.t.Fatal(err)
	}
	return e
}

func (h *mount) lookup(dir uint64, name string) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: dir, Name: []byte(name)})
}

// create makes a file and returns its inode and handle.
func (h *mount) create(dir uint64, name string) (uint64, uint64) {
	h.t.Helper()
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: dir, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644)})
	b := h.ok(u)
	e, _ := fuseproto.DecodeEntry(b[:128])
	o, _ := fuseproto.DecodeOpen(b[128:])
	return e.NodeID, o.Fh
}

func (h *mount) mkdir(dir uint64, name string) uint64 {
	h.t.Helper()
	return h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: dir, Name: []byte(name), Mode: 0o755})).NodeID
}

func (h *mount) write(ino, fh, off uint64, data []byte) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: uint32(len(data)), Data: data})
}

func (h *mount) read(ino, fh, off uint64, n uint32) []byte {
	h.t.Helper()
	return h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: off, Size: n}))
}

func (h *mount) open(ino uint64) fuseproto.Open {
	h.t.Helper()
	o, err := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})))
	if err != nil {
		h.t.Fatal(err)
	}
	return o
}

func (h *mount) attr(ino uint64) meta.Attr {
	h.t.Helper()
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	var r meta.ScanResult
	if err := h.s.Scan(k, append(bytes.Clone(k), 0), 1, &r); err != nil || len(r.KVs) != 1 {
		h.t.Fatalf("no attributes of %x: %v", ino, err)
	}
	var a meta.Attr
	if err := meta.DecodeAttr(r.KVs[0].Value, &a); err != nil {
		h.t.Fatal(err)
	}
	return a
}

func (h *mount) setAttr(ino uint64, b meta.Attr) {
	h.t.Helper()
	a := h.attr(ino)
	f := meta.FS{Volume: vol}
	if err := f.SetAttr(ino, &a, &b, nil); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

func TestLookupAnswersCurrentAttributesAndAMissingNameWithENOENT(t *testing.T) {
	h := newMount(t, Config{})
	h.errno(h.lookup(meta.RootInode, "f"), ENOENT)
	ino, _ := h.create(meta.RootInode, "f")
	e := h.entry(h.lookup(meta.RootInode, "f"))
	if e.NodeID != ino || e.EntryValid != 0 || e.AttrValid != 1 || e.Attr.Mode != uint32(meta.ModeFile|0o644) {
		t.Fatalf("file entry %+v", e)
	}
	b := h.attr(ino)
	b.Size, b.Mtime = 77, 5e9
	h.setAttr(ino, b)
	if e := h.entry(h.lookup(meta.RootInode, "f")); e.Attr.Size != 77 || e.Attr.Mtime != 5 {
		t.Fatalf("a lookup after another node's change answered %+v", e.Attr)
	}
	d := h.mkdir(meta.RootInode, "d")
	if e := h.entry(h.lookup(meta.RootInode, "d")); e.NodeID != d || e.EntryValid != 1 {
		t.Fatalf("directory entry %+v", e)
	}
	s := newMount(t, Config{Strict: true})
	s.mkdir(meta.RootInode, "d")
	if e := s.entry(s.lookup(meta.RootInode, "d")); e.EntryValid != 0 || e.AttrValid != 0 {
		t.Fatalf("strict entry %+v", e)
	}
}

func TestAnAttributeReplyFetchedBeforeALaterRequestIsFetchedAgain(t *testing.T) {
	for _, later := range []string{"getattr", "lookup"} {
		h := newMount(t, Config{})
		ino, _ := h.create(meta.RootInode, "f")
		h.held, h.replies = true, nil
		first := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		if len(h.reads) != 1 {
			t.Fatalf("getattr read %d keys", len(h.reads))
		}
		rd := h.reads[0]
		h.reads = nil
		if later == "getattr" {
			h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		} else {
			h.lookup(meta.RootInode, "f")
		}
		b := h.attr(ino)
		b.Size = 99
		h.setAttr(ino, b)
		h.answerRead(rd)
		if len(h.out.Replies) != 0 || len(h.out.Reads) != 1 {
			t.Fatalf("%s: the first getattr answered with what it fetched before the later request", later)
		}
		h.held = false
		h.serve()
		for _, r := range h.reads {
			h.answerRead(r)
		}
		h.serve()
		va, _, a, err := fuseproto.DecodeAttrOut(h.ok(first))
		if err != nil || a.Size != 99 || va != 1 {
			t.Fatalf("%s: first getattr answered %+v %v", later, a, err)
		}
	}
}

func TestAnOpenAfterAChangeDropsTheCache(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("an open of an unchanged file dropped the cache")
	}
	b := h.attr(ino)
	b.Ctime++
	h.setAttr(ino, b)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Fatal("an open after another node's change kept the cache")
	}
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("a second open with no change between dropped the cache")
	}
}

// wantRegs fails unless the machine's open and release Reads since the last call are regs, each
// of the mount's session and mount.
func (h *mount) wantRegs(regs ...byte) {
	h.t.Helper()
	var got []byte
	for _, rd := range h.regs {
		if rd.Session != 7 || rd.Mount != 1 {
			h.t.Fatalf("a registration named session %d mount %d", rd.Session, rd.Mount)
		}
		got = append(got, rd.Reg)
	}
	if !bytes.Equal(got, regs) {
		h.t.Fatalf("registrations %v, want %v", got, regs)
	}
	h.regs = nil
}

// Every open and create registers the mount's open at the file's owner, and the file's last
// release deregisters it before its reply; an open that arrives meanwhile waits for that answer,
// so the owner never takes it first.
func TestOpensAndTheLastReleaseRegisterAtTheOwner(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	fh2, err := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})))
	if err != nil {
		t.Fatal(err)
	}
	h.wantRegs(meta.RegOpen)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.wantRegs()
	h.held = true
	rel := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh2.Fh})
	h.wantRegs(meta.RegRelease)
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	if len(h.reads) != 1 || len(h.replies) != 3 {
		t.Fatalf("%d reads sent and %d replies with the last release unanswered", len(h.reads), len(h.replies))
	}
	h.held = false
	rd := h.reads[0]
	h.reads = nil
	h.answerRead(rd)
	h.serve()
	h.ok(rel)
	h.ok(open)
	h.wantRegs(meta.RegOpen)
}

// An open holds its file until its registration is answered, so a last release the kernel sends
// meanwhile waits and, no longer the last, deregisters nothing: the owner keeps the mount's open.
func TestAReleaseBehindAnOpenWaitsForItsRegistration(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	h.held = true
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	rel := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(open)
	h.ok(rel)
	h.wantRegs(meta.RegOpen)
	if n := h.m.nodes[ino]; n == nil || n.opens != 1 {
		t.Fatal("the mount does not hold the open it registered")
	}
}

// A new owner's re-registration names each file the mount has open under its session, and an open
// or CREATE whose registration is in flight registers again once answered, since the owner that
// answered it may have failed: its handle comes only from the second answer. A fence leaves no
// file to name.
func TestAReclaimNamesTheOpenFilesAndARegistrationInFlightGoesAgain(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: g, Fh: gh}))
	h.wantRegs(meta.RegOpen, meta.RegOpen, meta.RegRelease)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f}) {
		t.Fatalf("a reclaim names %v, want %v", got, []uint64{f})
	}
	h.held = true
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: g})
	create := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("n"), Mode: uint32(meta.ModeFile | 0o644)})
	var regs []Read
	for len(regs) < 2 {
		reads, sent := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range reads {
			if rd.Reg != meta.RegNone {
				regs = append(regs, rd)
			} else {
				h.answerRead(rd)
			}
		}
		for _, s := range sent {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.wantRegs(meta.RegOpen, meta.RegOpen)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f}) {
		t.Fatalf("with two registrations in flight a reclaim names %v, want %v", got, []uint64{f})
	}
	h.held = false
	for _, rd := range regs {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(open)
	n := h.entry(create).NodeID
	h.wantRegs(meta.RegOpen, meta.RegOpen)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f, g, n}) {
		t.Fatalf("a reclaim names %v, want %v", got, []uint64{f, g, n})
	}
	h.m.SetSession(8)
	if got := h.m.Reclaim(nil); len(got) != 0 {
		t.Fatalf("after a fence a reclaim names %v", got)
	}
}

// A handle opened under a session the mount has left fails EIO, and its release deregisters
// nothing, as the owner closes its open once that session's fence is acknowledged; an open under
// the new session registers under it.
func TestAHandleOfAFencedSessionFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.m.SetSession(8)
	h.errno(h.write(ino, fh, 0, []byte("after the fence")), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 6}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh}}), EIO)
	fh2 := h.open(ino).Fh
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegOpen || h.regs[0].Session != 8 {
		t.Fatalf("registrations %+v, want one open under session 8", h.regs)
	}
	h.regs = nil
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh2}))
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegRelease || h.regs[0].Session != 8 {
		t.Fatalf("registrations %+v, want one release under session 8", h.regs)
	}
}

// A write a fenced session's handle returned, or completes after the fence, is not committed by a
// flush of a handle of the next session: the owner may have evicted the fenced session for a
// drain it did not answer and purged past the write, which the size would then expose.
func TestAWriteOfAFencedSessionIsNotCommittedUnderTheNext(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.write(ino, fh, 6, []byte("across"))
	h.m.SetSession(8)
	h.held = false
	fh2 := h.open(ino).Fh
	for _, c := range h.chunks {
		h.answerChunk(c)
	}
	h.serve()
	h.ok(u)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2}))
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("a flush under the next session committed size %d", a.Size)
	}
}

// A flush of a fenced session's handle that has to read the attributes again after the fence
// fails EIO and commits nothing.
func TestAFlushAcrossAFenceCommitsNothing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	h.m.SetSession(8)
	h.held = false
	for _, s := range h.sent {
		h.answerTxn(s)
	}
	h.serve()
	h.errno(u, EIO)
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("the flush committed size %d", a.Size)
	}
}

// A last close whose flush failed takes the node's writes past the size with it: the owner drains
// only the mounts that have the file open, so a commit under a later open could claim bytes a
// truncate's purge zeroed meanwhile.
func TestALastCloseEndsTheClaimOfAFailedFlush(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	h.held = false
	for _, s := range h.sent {
		h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrFenced, &h.out)
	}
	h.serve()
	h.errno(u, EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	fh2 := h.open(ino).Fh
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh2}))
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("a commit after the last close claimed size %d", a.Size)
	}
}

// A READ whose chunks answer after the session lease ran out is not answered with what they read,
// since an owner may have fenced the session and freed the file meanwhile: it reads again once the
// lease runs, and fails EIO on a handle of a session the mount has left.
func TestAReadAnsweredPastTheLeaseReadsAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	lapse := func() uint64 {
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 6})
		h.held, h.m.left = false, 0
		for _, c := range h.chunks {
			h.answerChunk(c)
		}
		h.chunks = nil
		h.serve()
		if slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u }) {
			t.Fatal("a read whose chunks answered past the lease was answered")
		}
		h.m.left = meta.SessionLease
		return u
	}
	u := lapse()
	copy(h.data[ino], "after!")
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	if got := h.ok(u); string(got) != "after!" {
		t.Fatalf("the read again found %q", got)
	}
	u = lapse()
	h.m.SetSession(8)
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.errno(u, EIO)
}

// A WRITE whose handle's session the mount leaves while it raises alloc_end fails EIO once the
// raise is in, and sends none of its data under the new session.
func TestAWriteWhoseSessionEndsDuringItsRaiseFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.write(ino, fh, 0, []byte("raised"))
	h.m.SetSession(8)
	h.held = false
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		} else {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		}
		h.serve()
	}
	h.errno(u, EIO)
	if len(h.chunks)+len(h.data[ino]) != 0 {
		t.Fatalf("the write sent %d chunk calls, wrote %q", len(h.chunks), h.data[ino])
	}
}

// A GETATTR through a handle, sent before the mount leaves the handle's session and finding the
// file freed after, fails EIO, as the handle does, not ENOENT.
func TestAGetattrInFlightAcrossAFenceFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
	h.m.SetSession(8)
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.m.ReadDone(&h.ctx, rd.Token, nil, &h.out)
	}
	h.serve()
	h.errno(u, EIO)
}

// An OPEN registered under session 7 and answered after the mount takes 8 fails EIO: the owner
// holds the open as session 7's, which closes at 7's fence, so a handle under 8 could outlive it.
func TestAnOpenAnsweredAfterASessionChangeFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.regs = nil
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.m.SetSession(8)
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.answerRead(rd)
	}
	h.serve()
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegOpen || h.regs[0].Session != 7 {
		t.Fatalf("registrations %+v, want one open under session 7", h.regs)
	}
	h.errno(u, EIO)
}

// A CREATE whose file another node unlinks between its Txn and its registering Read answers
// ENOENT: the owner takes no open of an orphan, as purge.tla's Open needs a link, so the mount
// has no handle to give.
func TestACreateWhoseFileIsUnlinkedBeforeItRegistersFails(t *testing.T) {
	h := newMount(t, Config{})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	for len(h.reads)+len(h.sent) > 0 {
		reads, sent := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range reads {
			if rd.Reg == meta.RegOpen {
				var k meta.Key
				if err := meta.DecodeKey(rd.Start, &k); err != nil {
					t.Fatal(err)
				}
				a := h.attr(k.Inode)
				var f meta.FS
				f.Volume = vol
				if err := f.Unlink(meta.RootInode, []byte("f"), k.Inode, &a, h.now); err != nil {
					t.Fatal(err)
				}
				h.apply(&f.Txn)
			}
			h.answerRead(rd)
		}
		for _, s := range sent {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.held = false
	h.serve()
	h.errno(u, ENOENT)
}

// An unlink, of an open file or not, and a rename over a file each leave the inode an orphan for
// its owner to free, and an open of an orphan the mount does not have open is ENOENT.
func TestAnUnlinkLeavesAnOrphanForTheOwner(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	other, fh := h.create(meta.RootInode, "g")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: other, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("g")}))
	h.create(meta.RootInode, "h")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("h"), NewDir: meta.RootInode, NewName: []byte("f")}))
	for _, i := range []uint64{ino, other} {
		var k meta.Key
		if kvs := h.scanNow(Read{Start: h.m.key(nil, i, meta.SlotOrphan, nil), End: h.m.key(nil, i, meta.SlotOrphan+1, nil), Limit: 1}); len(kvs) != 1 ||
			meta.DecodeKey(kvs[0].Key, &k) != nil || k.ID != i {
			t.Fatalf("inode %d is not an orphan: %v", i, kvs)
		}
	}
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: other}), ENOENT)
}

func TestNamespaceRequestsAnswerTheirChecksErrnos(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	d := h.mkdir(meta.RootInode, "d")
	h.create(d, "g")
	n := len(h.txns)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oExcl}), EEXIST)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d"), Mode: 0o755}), EEXIST)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")}), ENOTEMPTY)
	if len(h.txns) != n+3 {
		t.Fatalf("%d Txns for 3 failed requests", len(h.txns)-n)
	}
	n = len(h.txns)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("d"), NewDir: meta.RootInode, NewName: []byte("f")}), ENOTDIR)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewDir: meta.RootInode, NewName: []byte("d")}), EISDIR)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewDir: d, NewName: []byte("f")}), EXDEV)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("d")}), EISDIR)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("f")}), ENOTDIR)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("x")}), ENOENT)
	if len(h.txns) != n {
		t.Fatalf("%d Txns sent for requests refused before one", len(h.txns)-n)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewDir: meta.RootInode, NewName: []byte("h")}))
	h.errno(h.lookup(meta.RootInode, "f"), ENOENT)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: d, Name: []byte("g")}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")}))
	h.errno(h.lookup(meta.RootInode, "d"), ENOENT)
	for _, tx := range h.txns {
		if tx.Replay == nil && len(tx.Ops) > 0 && tx.Ops[0].Kind != meta.OpUpdate {
			t.Fatalf("a client request's Txn without its replay key: %+v", tx)
		}
	}
}

func TestTheFirstCreateInASlotWaitsForOneReservation(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "a")
	if len(h.txns) != 2 || h.txns[0].Replay != nil || h.txns[1].Replay == nil {
		t.Fatalf("first create sent %d Txns", len(h.txns))
	}
	h.create(meta.RootInode, "b")
	if len(h.txns) != 3 {
		t.Fatalf("second create sent %d Txns", len(h.txns)-2)
	}
	d := h.mkdir(meta.RootInode, "d")
	if d>>meta.SeqBits == 0 || d&(1<<meta.SeqBits-1) != 1 {
		t.Fatalf("mkdir made %x, not sequence 1 of a fresh slot", d)
	}
	n := len(h.txns)
	h.create(d, "f")
	h.mkdir(d, "e")
	if len(h.txns) != n+2 {
		t.Fatalf("creates in a fresh slot sent %d Txns", len(h.txns)-n)
	}
}

func TestReaddirplusListsEveryNameAcrossCalls(t *testing.T) {
	h := newMount(t, Config{})
	names := map[string]bool{}
	for _, n := range []string{"a", "bb", "ccc", "dddd", "eeeee"} {
		h.create(meta.RootInode, n)
		names[n] = true
	}
	fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
	off := uint64(0)
	for range 10 {
		b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Offset: off, Size: 2 * 160}))
		if len(b) == 0 {
			break
		}
		for len(b) > 0 {
			nl := binary.LittleEndian.Uint32(b[128+16:])
			name := string(b[128+24 : 128+24+nl])
			if binary.LittleEndian.Uint64(b) != 0 || !names[name] {
				t.Fatalf("listed %q with node %d", name, binary.LittleEndian.Uint64(b))
			}
			delete(names, name)
			off = binary.LittleEndian.Uint64(b[128+8:])
			b = b[fuseproto.DirentPlusSize(int(nl)):]
		}
	}
	if len(names) != 0 {
		t.Fatalf("never listed %v", names)
	}
}

func TestWritesRaiseAllocEndFirstByDoublingSteps(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	block := make([]byte, 4096)
	var ends []uint64
	written := uint64(0)
	for c := uint64(0); c < 40; c++ {
		h.ok(h.write(ino, fh, c*core.ChunkSize, block))
		if a := h.attr(ino); len(ends) == 0 || a.AllocEnd != ends[len(ends)-1] {
			ends = append(ends, a.AllocEnd)
			if a.Size != written {
				t.Fatalf("the raise to %d committed size %d, want %d written before it", a.AllocEnd, a.Size, written)
			}
		}
		written = c*core.ChunkSize + 4096
	}
	want := []uint64{1, 3, 7, 15, 31, 47}
	if len(ends) != len(want) {
		t.Fatalf("alloc_end went %v, want %v", ends, want)
	}
	for i := range want {
		if ends[i] != want[i] {
			t.Fatalf("alloc_end went %v, want %v", ends, want)
		}
	}
	h.held = true
	h.write(ino, fh, 60*core.ChunkSize, block)
	if len(h.chunks) != 0 || len(h.sent) != 1 {
		t.Fatalf("a write past alloc_end sent %d chunk writes and %d Txns before its raise answered", len(h.chunks), len(h.sent))
	}
}

func TestCloseCommitsSizeAndMtimeAndReadsAreClamped(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello world")))
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("size %d committed before close", a.Size)
	}
	if got := h.read(ino, fh, 6, 100); string(got) != "world" {
		t.Fatalf("read %q", got)
	}
	if got := h.read(ino, fh, 11, 100); len(got) != 0 {
		t.Fatalf("read past the size gave %q", got)
	}
	stored := h.attr(ino).Mtime
	h.now = stored - 100
	h.ok(h.write(ino, fh, 11, []byte("!")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	if a.Size != 12 || a.Mtime != stored+1 {
		t.Fatalf("close committed size %d mtime %d, want 12 and %d", a.Size, a.Mtime, stored+1)
	}
	h.now = 50e9
	h.ok(h.write(ino, fh, 0, []byte("H")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 12 || a.Mtime != 50e9+1 {
		t.Fatalf("fsync committed size %d mtime %d", a.Size, a.Mtime)
	}
	n := len(h.txns)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if len(h.txns) != n {
		t.Fatal("a close with nothing written sent a Txn")
	}
	b := h.attr(ino)
	b.Size = 5
	h.setAttr(ino, b)
	h.open(ino)
	if got := h.read(ino, fh, 0, 100); string(got) != "Hello" {
		t.Fatalf("read after another node's truncate gave %q", got)
	}
}

func TestPerCallAnswersOfOpcodesTheKernelRemembers(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpAccess, NodeID: ino}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsyncdir, NodeID: meta.RootInode}))
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRename2, NodeID: meta.RootInode}), EINVAL)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpTmpfile, NodeID: meta.RootInode}), EOPNOTSUPP)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode}), EPERM)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: ino}), ENODATA)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino}), ENODATA)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpSetxattr, NodeID: ino}), EOPNOTSUPP)
	if b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino})); len(b) != 8 || binary.LittleEndian.Uint64(b) != 0 {
		t.Fatalf("listxattr's length %x", b)
	}
	if b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino, Size: 100})); len(b) != 0 {
		t.Fatalf("listxattr %x", b)
	}
	_, _, a, err := fuseproto.DecodeStatxOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino})))
	if err != nil || a.Ino != ino || a.Mode != uint32(meta.ModeFile|0o644) {
		t.Fatalf("statx %+v %v", a, err)
	}
}

func TestSetattrChangesModeAndTimes(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrMtime, Mode: 0o600, Mtime: 3}})
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(u)); err != nil || a.Mode != uint32(meta.ModeFile|0o600) || a.Mtime != 3 {
		t.Fatalf("setattr answered %+v %v", a, err)
	}
	if a := h.attr(ino); a.Mode != meta.ModeFile|0o600 || a.Mtime != 3e9 {
		t.Fatalf("setattr stored %+v", a)
	}
	d := h.mkdir(meta.RootInode, "d")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: d, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o700}}))
	if a := h.attr(d); a.Mode != meta.ModeDir|0o700 {
		t.Fatalf("directory setattr stored %+v", a)
	}
}

// A smaller size truncates, its own writes not yet committed past it cut and the purge entry from
// the new size merged into the pending one; a larger one waits, polling the entry, until no purge
// is pending, then extends.
func TestSetattrTruncatesAndExtendsOnceThePurgeRan(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	size := func(s uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: s}})
	}
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, make([]byte, 50)))
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(size(120))); err != nil || a.Size != 120 {
		t.Fatalf("truncate answered %+v %v", a, err)
	}
	h.ok(size(40))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	var r meta.ScanResult
	if err := h.s.Scan(key, append(bytes.Clone(key), 0), 1, &r); err != nil || len(r.KVs) != 1 {
		t.Fatalf("no purge entry: %v", err)
	}
	if p, err := meta.DecodePurge(r.KVs[0].Value); err != nil || p != (meta.Purge{Start: 40, End: 1}) {
		t.Fatalf("purge entry %+v %v", p, err)
	}
	if a := h.attr(ino); a.Size != 40 || a.AllocEnd != 1 {
		t.Fatalf("truncate stored %+v", a)
	}
	h.held = true
	u := size(80)
	for polls := 0; polls < 2; {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			if rd.Poll {
				polls++
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u }) {
		t.Fatal("an extension over a pending purge was answered")
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	if a := h.attr(ino); a.Size != 80 {
		t.Fatalf("extension stored %+v", a)
	}
}

// A truncate to a size past the committed one but below the node's own writes not yet committed
// commits that size over a pending purge's range, so it waits for the purge as an extension does.
func TestATruncateAboveTheCommittedSizeWaitsForThePurge(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, make([]byte, 50)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{Start: 100, End: 1}))}})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 120}})
	for polls, i := 0, 0; polls < 2 && i < 10; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			if rd.Poll {
				polls++
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if a := h.attr(ino); a.Size != 100 {
		t.Fatalf("the truncate committed %+v over a pending purge", a)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	if a := h.attr(ino); a.Size != 120 {
		t.Fatalf("the truncate stored %+v", a)
	}
}

const invPurgeMisses = "a purge never misses a chunk written before a crash"

// scanner reads at most limit keys of [start, end) from a MetaStore state.
type scanner func(start, end []byte, limit int, r *meta.ScanResult) error

// purgeMisses checks that every chunk last names as holding data of an inode, up to and
// including its chunk index, lies below the inode's alloc_end, or, once the inode is removed,
// within its purge entry.
func purgeMisses(scan scanner, last map[uint64]uint64) error {
	for _, ino := range slices.Sorted(maps.Keys(last)) {
		chunk := last[ino]
		k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
		var r meta.ScanResult
		if err := scan(k, append(bytes.Clone(k), 0), 1, &r); err != nil {
			return err
		}
		var a meta.Attr
		if len(r.KVs) == 1 && meta.DecodeAttr(r.KVs[0].Value, &a) == nil && a.AllocEnd > chunk {
			continue
		}
		p, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
		if err := scan(p, append(bytes.Clone(p), 0), 1, &r); err != nil {
			return err
		}
		if len(r.KVs) == 1 {
			if e, err := meta.DecodePurge(r.KVs[0].Value); err == nil && e.Start == 0 && e.End > chunk {
				continue
			}
		}
		return fmt.Errorf("chunk %d of inode %x lies past its alloc_end and its purge entry", chunk, ino)
	}
	return nil
}

// purgeMisses checks the chunks the mount wrote against its state.
func (h *mount) purgeMisses() error {
	last := map[uint64]uint64{}
	for ino, b := range h.data {
		if len(b) > 0 {
			last[ino] = (uint64(len(b)) - 1) / core.ChunkSize
		}
	}
	return purgeMisses(h.s.Scan, last)
}

func TestAWriteBeforeItsRaiseLeavesAChunkThePurgeMisses(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.raiseAfterWrite = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.held = true
		h.write(ino, fh, 0, []byte("x"))
		for _, c := range h.chunks {
			h.answerChunk(c)
		}
		h.m, h.out, h.held = New(h.m.cfg), Output{}, false
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		if err := h.purgeMisses(); (err != nil) != planted {
			t.Fatalf("planted %v: %v", planted, err)
		}
	}
}

// A CREATE without O_EXCL whose name another node created first opens that file, as open(2)
// would, and with O_TRUNC truncates it as a size setattr does, the kernel sending none; with
// O_EXCL it fails EEXIST.
func TestACreateWithoutExclOpensTheFileAnotherNodeCreatedFirst(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	ino, _ := other.create(meta.RootInode, "f")
	if got, fh := h.create(meta.RootInode, "f"); got != ino || fh == 0 {
		t.Fatalf("create opened inode %x handle %d, want inode %x", got, fh, ino)
	}
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oExcl}), EEXIST)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oTrunc}))
	ow := other.open(ino).Fh
	other.ok(other.write(ino, ow, 0, []byte("12345678")))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: ow}))
	r := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oTrunc}))
	if e, _ := fuseproto.DecodeEntry(r[:128]); e.NodeID != ino || e.Attr.Size != 0 {
		t.Fatalf("a CREATE with O_TRUNC answered %+v", e)
	}
	if a := h.attr(ino); a.Size != 0 || a.AllocEnd != 0 {
		t.Fatalf("a CREATE with O_TRUNC left %+v", a)
	}
	other.mkdir(meta.RootInode, "d")
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("d"), Mode: uint32(meta.ModeFile | 0o644)}), EISDIR)
}

// A CREATE that opens another node's file checks the opener's access as open(2) would, since the
// kernel skips its own check of a file the reply says was created: another uid's O_RDWR, or
// O_RDONLY with O_TRUNC, of a 0600 file answers EACCES, while its owner, a uid of its group on
// a 0660 file and a process with CAP_DAC_OVERRIDE open it; O_TRUNC asks for write access, which a
// 0640 file's group lacks. Root without the capability is checked like any uid, a supplementary
// group counts as the gid does, and an opener whose credentials cannot be read is refused.
func TestACreateOpeningAnotherNodesFileChecksTheOpenersAccess(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	const root, member, gone = 10, 11, 12
	h.creds = map[uint32]*Creds{root: {Override: true}, member: {Groups: []uint32{5, 1000}}, gone: nil}
	open := func(name string, uid, gid, pid, flags uint32) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644), UID: uid, GID: gid, PID: pid, Flags: flags})
	}
	const oRDWR = 2
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o600), UID: 1000, GID: 1000}))
	h.errno(open("p", 1001, 1001, 1, oRDWR), EACCES)
	h.errno(open("p", 1001, 1000, 1, oTrunc), EACCES)
	h.ok(open("p", 1000, 1000, 1, oRDWR))
	h.ok(open("p", 0, 0, root, oRDWR))
	h.errno(open("p", 0, 0, 1, oRDWR), EACCES)
	h.errno(open("p", 1000, 1000, gone, oRDWR), EACCES)
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("g"), Mode: uint32(meta.ModeFile | 0o660), UID: 1000, GID: 1000}))
	h.ok(open("g", 1001, 1000, 1, oRDWR))
	h.errno(open("g", 1001, 1001, 1, 0), EACCES)
	h.ok(open("g", 1001, 1001, member, oRDWR))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("r"), Mode: uint32(meta.ModeFile | 0o640), UID: 1000, GID: 1000}))
	h.errno(open("r", 1001, 1000, 1, oTrunc), EACCES)
	h.ok(open("r", 1001, 1000, 1, 0))
}

// A request served from answers the machine has seen before allocates nothing: lookups,
// attributes, an open, a write within alloc_end, its commit at flush, a read and a release.
func TestTheRequestPathAllocatesNothing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.write(ino, fh, 0, []byte("x"))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	kvs := map[string][]meta.KV{}
	ok := meta.Result{FailedCheck: -1}
	data := make([]byte, 4096)
	reqs := []fuseproto.Request{
		{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("f")},
		{Opcode: fuseproto.OpGetattr, NodeID: ino},
		{Opcode: fuseproto.OpOpen, NodeID: ino},
		{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 0, Size: 4096, Data: data},
		{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh},
		{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 0, Size: 4096},
		{Opcode: fuseproto.OpRelease, NodeID: ino},
	}
	var out, next Output
	buf, err := h.ctx.Pool.AllocZeroed(4096)
	if err != nil {
		t.Fatal(err)
	}
	cycle := func() {
		for i := range reqs {
			h.unique += 2
			reqs[i].Unique = h.unique
			if reqs[i].Opcode == fuseproto.OpRelease {
				reqs[i].Fh = h.m.nextFh
			}
			out.Reset()
			h.m.Request(&h.ctx, h.now, &reqs[i], &out)
			for len(out.Reads)+len(out.Txns)+len(out.Chunks) > 0 {
				next.Reset()
				for _, rd := range out.Reads {
					got, seen := kvs[string(rd.Start)]
					if !seen {
						var r meta.ScanResult
						if err := h.s.Scan(rd.Start, rd.End, rd.Limit, &r); err != nil {
							t.Fatal(err)
						}
						for _, kv := range r.KVs {
							got = append(got, meta.KV{Key: bytes.Clone(kv.Key), Value: bytes.Clone(kv.Value)})
						}
						kvs[string(bytes.Clone(rd.Start))] = got
					}
					h.m.ReadDone(&h.ctx, rd.Token, got, &next)
				}
				for _, s := range out.Txns {
					h.m.TxnDone(&h.ctx, s.Token, &ok, nil, &next)
				}
				for _, c := range out.Chunks {
					done := chunkstore.Completion{Token: c.Token, Off: c.Off, Len: c.N, Status: chunkstore.StatusOK, Buf: core.NoBuf}
					if c.Read {
						done.Buf, buf = buf, core.NoBuf
					} else {
						done.Len = uint32(len(c.Data))
					}
					h.m.ChunkDone(&h.ctx, &done, &next)
					if c.Read {
						buf, _ = h.ctx.Pool.AllocZeroed(4096)
					}
				}
				out, next = next, out
			}
		}
	}
	if n := testing.AllocsPerRun(100, cycle); n != 0 {
		t.Fatalf("%v allocations a cycle of %d requests", n, len(reqs))
	}
}

// A FLUSH that finds its writes committed by the FLUSH ahead of it ends without taking the inode,
// and still hands it on: a WRITE queued behind both raises alloc_end and is answered.
func TestARequestQueuedBehindTwoCommitsRuns(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.held = true
	f1 := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	f2 := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	w := h.write(ino, fh, 40*core.ChunkSize, make([]byte, 4096))
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns sent while the first flush held the inode", len(h.sent))
	}
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	h.ok(f1)
	h.ok(f2)
	h.ok(w)
	if n := h.m.Pending(); n != 0 {
		t.Fatalf("%d requests still in hand", n)
	}
}

// An open waits for a close's commit, which holds the inode, and a getattr's fetch read before the
// commit and answered after it is fetched again rather than taken: the getattr answers the whole
// size, and a read in the handle sees the whole file.
func TestAFetchFromBeforeTheMachinesOwnCommitIsNotTaken(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	ga := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	if len(h.sent) != 1 || len(h.reads) != 1 {
		t.Fatalf("%d Txns and %d reads in flight", len(h.sent), len(h.reads))
	}
	old := h.scanNow(h.reads[0])
	h.held = false
	h.answerTxn(h.sent[0])
	h.m.ReadDone(&h.ctx, h.reads[0].Token, old, &h.out)
	h.serve()
	h.ok(flush)
	h.ok(open)
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(ga)); err != nil || a.Size != 5 {
		t.Fatalf("getattr answered size %d: %v", a.Size, err)
	}
	if got := h.read(ino, fh, 0, 100); string(got) != "hello" {
		t.Fatalf("read after the open gave %q", got)
	}
}

// A getattr's fetch read before a raise or setattr of the machine's own applied, and answered
// after it, is fetched again rather than taken: a later raise then passes its check the first time.
func TestAGetattrFetchFromBeforeTheMachinesOwnChangeIsNotTaken(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(ino, fh uint64) fuseproto.Request
	}{
		{"raise", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 40 * core.ChunkSize, Size: 4096, Data: make([]byte, 4096)}
		}},
		{"setattr", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}
		}},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("hello")))
		h.held = true
		u := h.send(c.change(ino, fh))
		for len(h.sent) == 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		ga := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		if len(h.sent) != 1 || len(h.reads) != 1 {
			t.Fatalf("%s: %d Txns and %d reads in flight", c.name, len(h.sent), len(h.reads))
		}
		old := h.scanNow(h.reads[0])
		h.held = false
		h.answerTxn(h.sent[0])
		h.m.ReadDone(&h.ctx, h.reads[0].Token, old, &h.out)
		h.serve()
		h.ok(u)
		h.ok(ga)
		before := len(h.txns)
		h.ok(h.write(ino, fh, 80*core.ChunkSize, make([]byte, 4096)))
		if n := len(h.txns) - before; n != 1 {
			t.Fatalf("%s: a later raise sent %d Txns, want 1", c.name, n)
		}
	}
}

// A raise whose check failed reads the attributes again under the inode's lock; read before an
// unlink of the machine's own applied, and answered after it, they are read once more rather than
// taken, so the raise's next Txn passes its check.
func TestARaisesRereadFromBeforeTheMachinesOwnUnlinkIsReadAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	b := h.attr(ino)
	b.Ctime++
	h.setAttr(ino, b)
	h.held = true
	w := h.write(ino, fh, 40*core.ChunkSize, make([]byte, 4096))
	if len(h.sent) != 1 {
		t.Fatalf("the write sent %d Txns", len(h.sent))
	}
	h.answerTxn(h.sent[0])
	h.sent = nil
	h.serve()
	if len(h.reads) != 1 {
		t.Fatalf("the failed raise sent %d reads", len(h.reads))
	}
	reread := h.reads[0]
	old := h.scanNow(reread)
	h.reads = nil
	unlink := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	for len(h.sent) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	h.ok(unlink)
	before := len(h.txns)
	h.m.ReadDone(&h.ctx, reread.Token, old, &h.out)
	h.serve()
	h.ok(w)
	if n := len(h.txns) - before; n != 1 {
		t.Fatalf("the raise sent %d more Txns, want 1", n)
	}
}

// Two WRITEs past alloc_end: the second finds the first's raise covers it and hands the inode on,
// so a FLUSH after both is answered.
func TestAWriteCoveredByAnotherRaiseHandsTheInodeOn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	w1 := h.write(ino, fh, 40*core.ChunkSize, make([]byte, 4096))
	w2 := h.write(ino, fh, 40*core.ChunkSize+4096, make([]byte, 4096))
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns sent", len(h.sent))
	}
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	for _, c := range h.chunks {
		h.answerChunk(c)
	}
	h.serve()
	h.ok(w1)
	h.ok(w2)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
}

// With a case index, a CREATE whose name folds to another node's file answers EEXIST; one whose
// name another node made and unlinked before the create read it is made again.
func TestACreateThatLosesItsNameAnswersByWhatHoldsIt(t *testing.T) {
	h := newMount(t, Config{CaseIndex: true})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, CaseIndex: true, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	theirs, _ := other.create(meta.RootInode, "f")
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("F"), Mode: uint32(meta.ModeFile | 0o644)}), EEXIST)
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	h.answerTxn(h.sent[0])
	h.serve()
	if len(h.reads) != 1 {
		t.Fatalf("a create that lost its name sent %d reads", len(h.reads))
	}
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.held = false
	h.answerRead(h.reads[0])
	h.serve()
	e := h.entry(u)
	if e.NodeID == theirs || h.entry(h.lookup(meta.RootInode, "f")).NodeID != e.NodeID {
		t.Fatalf("the create answered inode %x, the unlinked file's %x", e.NodeID, theirs)
	}
}

// A CREATE that lost its name reads the other node's entry, and the file is unlinked before it
// reads the attributes: it makes the name again under a fresh inode, not the unlinked one, whose
// chunks may still await their purge.
func TestACreateFindingTheFileGoneAfterItsEntryUsesAFreshInode(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	h.create(meta.RootInode, "warm")
	theirs, tfh := other.create(meta.RootInode, "f")
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: theirs, Fh: tfh}))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	h.answerTxn(h.sent[0])
	h.serve()
	rd := h.reads[0]
	h.reads = h.reads[1:]
	h.answerRead(rd)
	h.serve()
	if len(h.reads) != 1 {
		t.Fatalf("%d reads after the entry", len(h.reads))
	}
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.held = false
	h.answerRead(h.reads[0])
	h.serve()
	e := h.entry(u)
	if e.NodeID == theirs || h.entry(h.lookup(meta.RootInode, "f")).NodeID != e.NodeID {
		t.Fatalf("the create answered inode %x, the unlinked file's %x", e.NodeID, theirs)
	}
}

// A mutating request's replay key carries the mount's oldest request in hand, so a lower request
// whose answer was lost keeps its record past a later one's Txn: its resend, an unlink applied
// once, answers as the first did rather than ENOENT.
func TestAResendAfterALostAnswerHasOneEffect(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "a")
	h.create(meta.RootInode, "b")
	h.held = true
	unlink := func(name string) (uint64, TxnSend) {
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)})
		for len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		if len(h.sent) != 1 {
			t.Fatalf("unlink of %s sent %d Txns", name, len(h.sent))
		}
		s := h.sent[0]
		h.sent = nil
		return u, s
	}
	ua, sa := unlink("a")
	ub, sb := unlink("b")
	if sb.Txn.Oldest != ua {
		t.Fatalf("the later unlink's Txn names oldest %d, want %d", sb.Txn.Oldest, ua)
	}
	if r := h.apply(sa.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.held = false
	h.answerTxn(sb)
	h.m.TxnDone(&h.ctx, sa.Token, nil, raft.ErrProposalDropped, &h.out)
	h.serve()
	h.ok(ub)
	h.ok(ua)
}

// After a fence the replay keys of later requests name the new session.
func TestARequestAfterAFenceNamesTheNewSession(t *testing.T) {
	h := newMount(t, Config{})
	h.m.SetSession(9)
	h.mkdir(meta.RootInode, "d")
	var k meta.Key
	if tx := h.txns[len(h.txns)-1]; meta.DecodeKey(tx.Replay, &k) != nil || k.Session != 9 {
		t.Fatalf("the mkdir's replay key %x names session %d, want 9", tx.Replay, k.Session)
	}
}

// A Read that failed with an error that lasts answers its request EIO once the request's other
// Reads are in, rather than while one still names it.
func TestAFailedReadAnswersEIOOnceTheRequestsOtherReadsAreIn(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.held = true
	n := len(h.replies)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewName: []byte("g"), NewDir: meta.RootInode})
	if len(h.reads) != 2 {
		t.Fatalf("the rename sent %d Reads, want 2", len(h.reads))
	}
	h.m.ReadFailed(&h.ctx, h.reads[0].Token, &h.out)
	h.serve()
	if len(h.replies) != n || h.m.Pending() != 1 {
		t.Fatalf("with a Read still out the rename has %d replies and %d requests pending", len(h.replies)-n, h.m.Pending())
	}
	h.answerRead(h.reads[1])
	h.serve()
	h.errno(u, EIO)
	if h.m.Pending() != 0 {
		t.Fatalf("%d requests pending", h.m.Pending())
	}
}

// A failed read of the shard's f key ends that slot reservation as one that got no answer, so
// the MKDIR waiting on it reads the key again rather than wait for good.
func TestAFailedReadOfTheFreeKeyIsReadAgain(t *testing.T) {
	h := newMount(t, Config{})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d")})
	free := func() int {
		for i, rd := range h.reads {
			if k := (meta.Key{}); meta.DecodeKey(rd.Start, &k) == nil && k.Tag == meta.SlotFree {
				return i
			}
		}
		return -1
	}
	for free() < 0 && len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	i := free()
	if i < 0 {
		t.Fatal("the mkdir never read the f key")
	}
	rd := h.reads[i]
	h.reads = slices.Delete(h.reads, i, i+1)
	h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
	h.serve()
	if free() < 0 {
		t.Fatalf("after a failed read of the f key the machine read %+v", h.reads)
	}
	h.held = false
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.entry(u)
}

// A paused daemon's kernel serves no stale page once the session lease ends: no timeout the daemon
// gave it reaches past the lease, so its next read after another node's write asks for the
// attributes, whose new mtime drops the old pages. Planted, a timeout past the lease serves them.
func TestAPausedClientsKernelServesNoStalePageAfterItsLeaseEnds(t *testing.T) {
	old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, sim.PageSize)
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.attrPastLease = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, old))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
		var now core.Tick
		k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
		pump := func() {
			for fr, ok := k.Read(); ok; fr, ok = k.Read() {
				var rq fuseproto.Request
				if err := fuseproto.Decode(fr, &rq); err != nil {
					t.Fatal(err)
				}
				h.replies = h.replies[:0]
				if rq.Opcode == fuseproto.OpInit {
					o, err := Negotiate(&rq.Init)
					if err != nil {
						t.Fatal(err)
					}
					h.replies = append(h.replies, fuseproto.AppendInit(nil, rq.Unique, &o))
				} else {
					h.m.Request(&h.ctx, h.now, &rq, &h.out)
					h.serve()
				}
				for _, b := range h.replies {
					if err := k.Write(b); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		h.m.left = 300_000
		p := k.Process(0)
		p.Open("f", 0)
		pump()
		p.Read(0, sim.PageSize)
		pump()
		if p.Busy() || !bytes.Equal(p.Data, old) {
			t.Fatalf("planted %v: the first read gave %d bytes, busy %v", planted, len(p.Data), p.Busy())
		}
		h.data[ino] = fresh
		a := h.attr(ino)
		a.Mtime += 1e9
		h.setAttr(ino, a)
		now, h.m.left = 400_000, meta.SessionLease
		p.Read(0, sim.PageSize)
		pump()
		if stale := bytes.Equal(p.Data, old); p.Busy() || stale != planted {
			t.Fatalf("planted %v: the read after the lease served the old page: %v, busy %v", planted, stale, p.Busy())
		}
	}
}

// A GETATTR in hand marks its file's attributes expired in the kernel, which a resume's drop spares,
// until the machine gives the file's attributes with a timeout again, here a LOOKUP's.
func TestAGetattrInHandAsksForAttributesUntilAReplyGivesThem(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.held = false
	if !h.m.asksAttr(ino) {
		t.Fatal("a GETATTR fetching asks for no attributes")
	}
	h.lookup(meta.RootInode, "f")
	if h.m.asksAttr(ino) {
		t.Fatal("after a LOOKUP gave the file's attributes, the GETATTR still asks")
	}
}

// No entry or attribute timeout a reply gives reaches past the session lease once the kernel has
// rounded it up to a jiffy and trusted it through that jiffy, two ticks at HZ=100, and one is
// given while the lease has a cache time left.
func TestNoTimeoutReachesPastTheSessionLease(t *testing.T) {
	const twoTicks core.Tick = 20_000
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.mkdir(meta.RootInode, "d")
	for _, left := range []core.Tick{2 * cacheTime, cacheTime, 300_000, 30_000, leaseSlack, twoTicks, 1} {
		h.m.left = left
		for _, name := range []string{"f", "d"} {
			e := h.entry(h.lookup(meta.RootInode, name))
			for _, d := range [][2]uint64{{e.EntryValid, uint64(e.EntryValidNsec)}, {e.AttrValid, uint64(e.AttrValidNsec)}} {
				if to := core.Tick(d[0]*1e6 + d[1]/1e3); to != 0 && to+twoTicks > left {
					t.Fatalf("%q's entry with %d µs of lease left: %+v", name, left, e)
				}
			}
			if left > cacheTime && e.AttrValid == 0 && e.AttrValidNsec == 0 {
				t.Fatalf("%q's entry with %d µs of lease left gives no attributes: %+v", name, left, e)
			}
		}
	}
}

// A chunk write held while the lease lapsed is never sent under the session the mount takes next:
// the fenced session's write fails, and the new session sends nothing for it.
func TestAWriteHeldUnderAFencedSessionIsNotSentUnderTheNext(t *testing.T) {
	ctx := core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	var out MountOutput
	g.SetSession(&ctx, 7, meta.SessionLease, &out)
	tbl := runTable()
	g.SetMembership(&ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
	g.SetTable(&ctx, &tbl, nil, &out)
	g.SetSession(&ctx, 7, 0, &out)
	g.chunk(&ctx, &ChunkCall{File: g.m.file(5), Data: words(1, 0, 64)})
	out.Reset()
	g.SetSession(&ctx, 8, meta.SessionLease, &out)
	var u chunkstore.Update
	for _, a := range out.Actions {
		frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
		if kind, err := chunkstore.Peek(frame); a.Kind == core.ActNetSend && err == nil && kind == chunkstore.KindWrite {
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("session 7's held write of inode %d sent under session %d", u.Chunk.Inode, u.Session)
		}
	}
	if len(g.writes) != 0 {
		t.Fatalf("%d writes still held", len(g.writes))
	}
}

// A late answer to a chunk write of an earlier start of the process answers no write of this one.
// A restarted daemon keeps its node's address, and a device answers there a write the dead start
// sent, as one parked for a session table, so each start's chunk client numbers its requests from
// a base its start names (NewMount's inc), as its meta client does.
func TestAnEarlierStartsChunkReplyAnswersNoWriteOfTheNext(t *testing.T) {
	var first core.RequestID
	for inc := uint64(1); inc <= 2; inc++ {
		ctx := core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, inc)
		var out MountOutput
		g.SetSession(&ctx, 6+inc, meta.SessionLease, &out)
		tbl := runTable()
		g.SetMembership(&ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
		g.SetTable(&ctx, &tbl, nil, &out)
		out.Reset()
		g.chunk(&ctx, &ChunkCall{File: g.m.file(5), Data: words(inc, 0, 64)})
		var u chunkstore.Update
		for _, a := range out.Actions {
			frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
			if kind, err := chunkstore.Peek(frame); a.Kind != core.ActNetSend || err != nil || kind != chunkstore.KindWrite {
				continue
			}
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
				t.Fatal(err)
			}
			if inc == 1 {
				first = u.ID
				continue
			}
			ev := core.Event{Kind: core.EvNetRecv, Peer: a.Peer}
			rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: first, Version: chunkstore.MakeVersion(1, 1)}
			ev.Msg.Len = uint16(len(chunkstore.AppendResponse(ev.Msg.Body[:0], &rp)))
			out.Reset()
			g.OnEvent(&ctx, &ev, &out)
			if g.cl.Pending() != 1 {
				t.Fatalf("start 1's reply to write %d answered start 2's write %d", first, u.ID)
			}
			return
		}
	}
	t.Fatal("start 2 sent no chunk write")
}
