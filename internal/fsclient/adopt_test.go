package fsclient

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The machine lists each file handle the kernel holds, a directory's not, with whether the file
// has writes no commit carried, and Unheld while its RELEASE is in hand: a successor that took a
// list without it would never deregister a file whose release the predecessor sent but did not
// answer.
func TestAMachinesHandlesNameEachOpenFileAndItsUncommittedWrites(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode}))
	want := func(changed bool, hs ...Handle) {
		t.Helper()
		if got := unopened(h.m.Handles(nil)); !slices.Equal(got, hs) {
			t.Fatalf("handles %+v, want %+v", got, hs)
		}
		if c := h.m.changed; c != changed {
			t.Fatalf("changed %v, want %v", c, changed)
		}
		h.m.changed = false
	}
	want(true, Handle{Fh: fh, Ino: ino})
	h.ok(h.write(ino, fh, 0, []byte("unflushed")))
	want(true, Handle{Fh: fh, Ino: ino, Lost: true})
	h.ok(h.write(ino, fh, 9, []byte("more")))
	want(false, Handle{Fh: fh, Ino: ino, Lost: true})
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	want(true, Handle{Fh: fh, Ino: ino})
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.m.changed = false
	want(false, Handle{Fh: fh, Ino: ino, Unheld: true})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	want(true)
}

// A file's handles are Lost only while its acknowledged writes reach past its committed size: a
// write inside the size has its data on the chunks, and an EIO for it would fail a database's
// fsync after a restart, so they are Wrote, the state rewritten for it. Past the size every handle
// is Lost, as the kernel reports a lost writeback to each file open, and a database fsyncs through
// a handle that never wrote.
func TestHandlesAreLostOnlyForWritesPastTheCommittedSize(t *testing.T) {
	h := newMount(t, Config{})
	ino, a := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, a, 0, []byte("committed")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: a}))
	b := h.open(ino).Fh
	h.m.changed = false
	h.ok(h.write(ino, b, 0, []byte("inside")))
	if got, want := unopened(h.m.Handles(nil)), []Handle{{Fh: a, Ino: ino, Wrote: true}, {Fh: b, Ino: ino, Wrote: true}}; !slices.Equal(got, want) || !h.m.changed {
		t.Fatalf("after a write inside the size the handles are %+v, changed %v, want %+v", got, h.m.changed, want)
	}
	h.m.changed = false
	h.ok(h.write(ino, b, 9, []byte("past")))
	if got, want := unopened(h.m.Handles(nil)), []Handle{{Fh: a, Ino: ino, Lost: true}, {Fh: b, Ino: ino, Lost: true}}; !slices.Equal(got, want) || !h.m.changed {
		t.Fatalf("after a write past the size the handles are %+v, changed %v, want %+v", got, h.m.changed, want)
	}
}

// A successor's machine takes its predecessor's handles: the owner's re-registration names their
// files, a handle whose file had writes no commit carried fails its next FLUSH or FSYNC with EIO,
// once, but no WRITE, after committing the file's attributes, and the last RELEASE deregisters the
// file.
func TestAnAdoptedHandleIsReregisteredFailsOnceIfItLostWritesAndIsReleased(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.regs = nil
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Lost: true}, {Fh: fh + 1, Ino: ino}}, &h.out)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{ino}) {
		t.Fatalf("re-registers %#x, want %#x", got, ino)
	}
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
	h.errno(u, EIO)
	if got := h.m.Handles(nil); !slices.Equal(got, []Handle{{Fh: fh, Ino: ino, Failed: u}, {Fh: fh + 1, Ino: ino}}) {
		t.Fatalf("after the EIO the handles are %+v", got)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh + 1}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.wantRegs()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh + 1}))
	h.wantRegs(meta.RegRelease)
}

// A resumed mount takes the handles its predecessor listed, and once settled re-registers their
// files when a new owner asks, naming its own start.
func TestAResumedMountReregistersItsPredecessorsOpensOnceSettled(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{}, Handle{Fh: 3, Ino: 6})
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	var m core.Msg
	if err := meta.EncodeReclaim(ctx.Pool, runGroup, 7, 2, &m); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Msg: m}, out)
	attr, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: 6, Tag: meta.InodeAttr})
	if err != nil {
		t.Fatal(err)
	}
	var rd meta.Read
	for _, a := range out.Actions {
		if a.Kind == core.ActNetSend && meta.DecodeRead(ctx.Pool, &a.Msg, &rd) == nil && rd.Reg == meta.RegReopen && string(rd.Start) == string(attr) {
			if rd.Session != 7 || rd.Inc != g.resumedInc || rd.Inc < 2 {
				t.Fatalf("the re-registration names start %d of session %d, not start %d of 7", rd.Inc, rd.Session, g.resumedInc)
			}
			return
		}
	}
	t.Fatalf("no re-registration of inode 0x6 in %+v", out.Actions)
}

// A READ through an adopted handle of a file the successor has not looked up reads the file's
// data, not an end of file: the kernel sends no LOOKUP before reading an open file, and cuts its
// size at a short answer.
func TestAReadThroughAnAdoptedHandleReadsTheFilesData(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	if got := h.read(ino, fh, 0, 5); string(got) != "hello" {
		t.Fatalf("a READ through the adopted handle answered %q, want %q", got, "hello")
	}
}

// Every handle a reply gives the kernel is in the state Flush has written before that reply, a
// CREATE's that opens an existing file once Flush hands it its opener's credentials included.
func TestAHandleACreateGivesOnItsOpenersCredentialsIsListedBeforeItsReply(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o644)}))
	h.keepOpeners = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o644), PID: 1})
	if len(h.openers) != 1 {
		t.Fatalf("the CREATE asked for %d openers", len(h.openers))
	}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.m, g.until = h.m, h.ctx.Now+meta.SessionLease
	out := &MountOutput{Openers: h.openers}
	var listed []Handle
	n := 0
	g.Flush(&h.ctx, out, func(uint32) *Creds { return &Creds{} }, func() { listed = g.Handles(listed[:0]) }, func(frame []byte) {
		_, body, err := fuseproto.DecodeReply(frame)
		if err != nil || len(body) < 128 {
			t.Fatalf("reply %x, %v", frame, err)
		}
		o, err := fuseproto.DecodeOpen(body[128:])
		if err != nil {
			t.Fatal(err)
		}
		n++
		if !slices.ContainsFunc(listed, func(l Handle) bool { return l.Fh == o.Fh }) {
			t.Fatalf("the CREATE's reply gives handle %d, the state written before it lists %+v", o.Fh, listed)
		}
	})
	if n != 1 {
		t.Fatalf("%d replies", n)
	}
}

// A handle of a session the mount left, whose acknowledged writes that session's end dropped, fails
// its FLUSH with EIO at a successor too, as it did at its predecessor.
func TestAHandleOfALeftSessionFailsAtASuccessor(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("unflushed")))
	h.m.SetSession(9, &h.out)
	h.serve()
	listed := h.m.Handles(nil)
	cfg := h.m.cfg
	h.m = New(cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
}

// A successor whose resumed session was fenced starts a new one and takes its predecessor's
// handles as fenced: the owner no longer counts their opens, so each fails with EIO.
func TestAFencedResumedSessionsHandlesAreAdoptedFenced(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 6, Lost: true}, {Fh: 4, Ino: 6}}, nil, 0)
	g.SetSession(ctx, 8, meta.SessionLease, &MountOutput{})
	if got := g.Handles(nil); !slices.Equal(got, []Handle{{Fh: 3, Ino: 6, Fenced: true}, {Fh: 4, Ino: 6, Fenced: true}}) {
		t.Fatalf("handles %+v", got)
	}
	if !g.m.fenced(&fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: 6, Fh: 4}) {
		t.Fatal("a FLUSH of an adopted handle of the fenced session is served")
	}
}

// Each start whose resumed session was fenced hands its successor the session every request still in
// hand was first sent under, and drops it once the last of them is answered.
func TestTheSessionsResentRequestsWereFirstSentUnderAreHandedOn(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	start := func(resumes, takes uint64, sent []FirstSent, uniques ...uint64) *Mount {
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
		g.Resume(resumes, 9, fuseproto.Params{}, nil, nil, 0)
		g.ResumeFirstSent(sent)
		for _, u := range uniques {
			fr := fuseproto.AppendRequest(nil, &fuseproto.Request{Opcode: fuseproto.OpMkdir, Unique: u, NodeID: meta.RootInode, Name: []byte("d")})
			if err := g.Request(ctx, 0, fr, &MountOutput{}); err != nil {
				t.Fatal(err)
			}
		}
		g.SetSession(ctx, takes, meta.SessionLease, &MountOutput{})
		return g
	}
	const again = fuseproto.UniqueResend
	sent := []FirstSent{{Session: 7, Last: 6}}
	w := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	w.Resume(8, 9, fuseproto.Params{}, nil, nil, 0)
	w.ResumeFirstSent(sent)
	if got := w.FirstSent(nil); !slices.Equal(got, sent) {
		t.Fatalf("a successor that has no session yet hands on %+v, want %+v", got, sent)
	}
	b := start(7, 8, nil, 4|again, 6|again, 8)
	if got, want := b.FirstSent(nil), []FirstSent{{Session: 7, Last: 6}}; !slices.Equal(got, want) {
		t.Fatalf("the first successor hands on %+v, want %+v", got, want)
	}
	c := start(8, 9, b.FirstSent(nil), 6|again, 8|again, 10)
	if got, want := c.FirstSent(nil), []FirstSent{{Session: 7, Last: 6}, {Session: 8, Last: 8}}; !slices.Equal(got, want) {
		t.Fatalf("the second successor hands on %+v, want %+v", got, want)
	}
	for id, want := range map[uint64]uint64{6: 7, 8: 8, 10: 9} {
		if got := c.m.firstSession(id); got != want {
			t.Fatalf("request %d is asked for under session %d, want %d", id, got, want)
		}
	}
	if got, want := start(8, 9, b.FirstSent(nil), 6|again).FirstSent(nil), []FirstSent{{Session: 7, Last: 6}}; !slices.Equal(got, want) {
		t.Fatalf("with no request of the second session in hand its successor hands on %+v, want %+v", got, want)
	}
	first := start(9, 9, c.FirstSent(nil), 6|again)
	first.Flush(ctx, &MountOutput{}, nil, func() {}, func([]byte) {})
	if got, want := first.FirstSent(nil), []FirstSent{{Session: 7, Last: 6}}; !slices.Equal(got, want) {
		t.Fatalf("with request 6 alone in hand the third hands on %+v, want %+v", got, want)
	}
	d := start(9, 9, c.FirstSent(nil), 8|again)
	d.Flush(ctx, &MountOutput{}, nil, func() {}, func([]byte) {})
	if got, want := d.FirstSent(nil), []FirstSent{{Session: 8, Last: 8}}; !slices.Equal(got, want) {
		t.Fatalf("with request 8 alone in hand the third hands on %+v, want %+v", got, want)
	}
	e := start(9, 9, d.FirstSent(nil))
	e.m.changed = true
	wrote := 0
	e.Flush(ctx, &MountOutput{}, nil, func() { wrote = len(e.FirstSent(nil)) }, func([]byte) {})
	if wrote != 1 {
		t.Fatal("the state written before the pass's replies lacks the session")
	} else if len(e.FirstSent(nil)) != 0 || !e.m.changed {
		t.Fatalf("with no request in hand the mount hands on %+v, its state changed %v", e.FirstSent(nil), e.m.changed)
	}
}

// A successor whose resumed session was fenced keeps its predecessor's locks as left, those left
// already included, and lists them for its own successor: their processes still rely on them.
func TestAFencedResumedSessionsLocksAreKeptLeft(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	flock := Lock{Ino: 6, Owner: 1, Fh: 3, End: wholeFile, PID: 5, Mode: meta.LockFlock | meta.LockExclusive}
	left := Lock{Ino: 7, Owner: 2, Fh: 4, End: wholeFile, PID: 5, Mode: meta.LockShared, Left: true}
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 6}, {Fh: 4, Ino: 7}}, []Lock{flock, {Ino: 6, Mode: meta.LockFlock}, left}, 0)
	g.SetSession(ctx, 8, meta.SessionLease, &MountOutput{})
	flock.Left = true
	if got := g.Locks(nil); !slices.Equal(got, []Lock{flock, left}) {
		t.Fatalf("locks %+v", got)
	}
}

// A RELEASE in hand when the mount leaves its session is listed Fenced: a successor resuming the
// new session that counted it as an open would hand out an OPEN of the unlinked file, which the
// owner, no longer counting the old session's open, frees under that handle.
func TestAReleaseInHandAcrossASessionChangeIsListedFenced(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.m.SetSession(9, &h.out)
	listed := h.m.Handles(nil)
	if !slices.Equal(listed, []Handle{{Fh: fh, Ino: ino, Fenced: true}}) {
		t.Fatalf("handles %+v", listed)
	}
	h.held = false
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino}), ESTALE)
}

// A RELEASE in hand is listed Unheld: the owner may have dropped the open already, so a successor
// counting it as one would hand out an OPEN of the unlinked file, which the owner frees under that
// handle.
func TestAReleaseInHandIsListedUnheld(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	listed := h.m.Handles(nil)
	if !slices.Equal(listed, []Handle{{Fh: fh, Ino: ino, Unheld: true}}) {
		t.Fatalf("handles %+v", listed)
	}
	h.held = false
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino}), ESTALE)
}

// A successor's own RELEASE of an Unheld handle is listed Unheld until it is answered, while requests
// first sent under a session the mount left are in hand too: the handle is the current session's.
func TestAnAdoptedReleaseInHandIsListedUnheldBesideALeftSession(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	want := []Handle{{Fh: fh, Ino: ino, Unheld: true}}
	h.held = true
	h.restart()
	h.m.nextFh = 1 << 40
	h.m.firstSent = []FirstSent{{Session: h.m.cfg.Session - 1, Last: 2}}
	h.m.adopt(want, &h.out)
	h.serve()
	if len(h.reads) == 0 || len(h.m.ops) != 1 || h.m.ops[0].step != releaseLeft {
		t.Fatalf("%d reads and %d requests in hand, want the release's", len(h.reads), len(h.m.ops))
	}
	if got := h.m.Handles(nil); !slices.Equal(got, want) {
		t.Fatalf("handles %+v, want %+v", got, want)
	}
}

// A successor whose resumed session was fenced serves the requests it held under its new session:
// no older incarnation of that one can still write, so there is nothing to settle.
func TestAFencedResumedSessionsSuccessorServesWithoutSettling(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{})
	g.SetSessions(&gone)
	g.SetSession(ctx, 8, meta.SessionLease, out)
	if len(g.waiting) != 0 {
		t.Fatalf("under its new session the mount still holds %d requests", len(g.waiting))
	}
}

// A successor commits the attributes of a file its predecessor acknowledged a write to inside the
// committed size, at the handle's next FLUSH: that write's data is on the chunks, but without a new
// mtime another node's kernel would keep its pages of the file across a later open.
func TestASuccessorCommitsAnAdoptedOverwritesAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.attr(ino)
	h.now += 1e9
	h.ok(h.write(ino, fh, 0, []byte("HELLO")))
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.now += 1e9
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 5 || a.Mtime == before.Mtime {
		t.Fatalf("after the successor's FLUSH the attributes are %+v, before the overwrite %+v", a, before)
	}
}

// A FLUSH or FSYNC that failed with EIO for lost writes fails again when the kernel resends it to a
// successor: a crash may have cut its reply after the state that no longer marks the handle Lost,
// and the kernel would never hear of the loss.
func TestAResentLostEIOFailsAgainAtTheNextSuccessor(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Lost: true}}, &h.out)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	h.errno(u, EIO)
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 41
	h.m.adopt(listed, &h.out)
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpFlush, Unique: u | fuseproto.UniqueResend, NodeID: ino, Fh: fh}, &h.out)
	h.serve()
	h.errno(u|fuseproto.UniqueResend, EIO)
}

// A resent FLUSH or FSYNC that took a lost EIO reports, failing again, writes lost at a later crash
// before its reply as well, as a kernel folds every writeback error before an fsync returns into
// that fsync's: the next FLUSH succeeds, since a second EIO would stop a database that saw the first.
func TestAResentLostEIOReportsALaterLossToo(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Lost: true, Failed: 99}}, &h.out)
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpFlush, Unique: 99 | fuseproto.UniqueResend, NodeID: ino, Fh: fh}, &h.out)
	h.serve()
	h.errno(99|fuseproto.UniqueResend, EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
}

// unopened is hs with no Open.
func unopened(hs []Handle) []Handle {
	for i := range hs {
		hs[i].Open = 0
	}
	return hs
}

// A handle the predecessor listed before its OPEN's reply, which the kernel may never have taken,
// is the answer to that OPEN when the kernel resends it, not a second handle beside one the kernel
// never releases, which would keep the file registered for the session's life.
func TestAResentOpenAnswersTheHandleItsFirstSendListed(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	first := h.open(ino).Fh
	u := h.unique
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
	h.serve()
	if o, err := fuseproto.DecodeOpen(h.ok(u | fuseproto.UniqueResend)); err != nil || o.Fh != first {
		t.Fatalf("the resent OPEN answered %+v, %v, want handle %d", o, err, first)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: first}))
	if got := h.m.Handles(nil); len(got) != 0 || len(h.m.held) != 0 {
		t.Fatalf("after both RELEASEs the machine holds %+v, files %v", got, h.m.held)
	}
}

// A successor drops a Fenced handle whose OPEN the kernel resends: the predecessor listed it before
// its reply, which the kernel never took, so no RELEASE would ever end it.
func TestAResentOpenDropsTheFencedHandleItsFirstSendListed(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.open(ino)
	u := h.unique
	listed := h.m.Handles(nil)
	for i := range listed {
		listed[i].Fenced = true
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
	h.serve()
	o, err := fuseproto.DecodeOpen(h.ok(u | fuseproto.UniqueResend))
	if err != nil {
		t.Fatal(err)
	}
	if got := h.m.Handles(nil); len(got) != len(listed) || !slices.ContainsFunc(got, func(g Handle) bool { return g.Fh == o.Fh && !g.Fenced }) {
		t.Fatalf("after the resent OPEN the machine holds %+v, listed %+v", got, listed)
	}
}

// A resent OPEN that fails, here as the mount left its session while it ran, drops the handle its
// first send listed: the kernel never holds it, so no RELEASE ever ends it.
func TestAFailedResentOpenDropsTheHandleItsFirstSendListed(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.open(ino)
	u := h.unique
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
	h.m.SetSession(h.m.cfg.Session+1, &h.out)
	h.serve()
	h.errno(u|fuseproto.UniqueResend, EIO)
	if got := h.m.Handles(nil); len(got) != len(listed)-1 {
		t.Fatalf("after the failed resent OPEN the machine holds %+v, listed %+v", got, listed)
	}
}

// A resent OPEN of a handle the successor adopted under its own session that fails releases that
// handle as its RELEASE would: the kernel never holds it, and the file's last open deregisters.
// Planted (failedOpenKept), the machine keeps the handle, which no process holds, for the mount's
// life, and the file stays registered.
func TestAFailedResentOpenReleasesTheAdoptedHandleItsFirstSendListed(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.open(ino)
		u := h.unique
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		listed := h.m.Handles(nil)
		h.m = New(h.m.cfg)
		h.m.plant.failedOpenKept = planted
		h.m.left = meta.SessionLease
		h.m.nextFh = 1 << 40
		h.m.adopt(listed, &h.out)
		h.regs, h.replies, h.held = nil, nil, true
		h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
		h.serve()
		h.held = false
		for _, rd := range h.reads {
			h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
		}
		h.serve()
		h.errno(u|fuseproto.UniqueResend, EIO)
		if len(h.replies) != 1 {
			t.Fatalf("planted %v: replies %x, want only the OPEN's", planted, h.replies)
		}
		if planted {
			h.wantRegs(meta.RegOpen)
			if got := h.m.Handles(nil); len(got) != 1 {
				t.Fatalf("planted, after the failed resent OPEN the machine holds %+v", got)
			}
			continue
		}
		h.wantRegs(meta.RegOpen, meta.RegRelease)
		if got := h.m.Handles(nil); len(got) != 0 || len(h.m.held) != 0 {
			t.Fatalf("after the failed resent OPEN the machine holds %+v, files %v", got, h.m.held)
		}
	}
}

// A successor of a mount that crashed while the release of a failed resent OPEN's handle waited
// for its deregistration deregisters the open itself: no RELEASE of that handle will reach it.
func TestASuccessorDeregistersTheHandleAFailedResentOpenWasReleasing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.open(ino)
	u := h.unique
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.regs, h.held = nil, true
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
	h.serve()
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
	}
	h.serve()
	h.wantRegs(meta.RegOpen, meta.RegRelease)
	listed = h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 2 << 40
	h.held, h.out = false, Output{}
	h.m.adopt(listed, &h.out)
	h.serve()
	h.wantRegs(meta.RegRelease)
	if got := h.m.Handles(nil); len(got) != 0 || len(h.m.held) != 0 {
		t.Fatalf("after the successor's release the machine holds %+v, files %v", got, h.m.held)
	}
}

// A successor takes the kernel's FORGET of a node only its predecessor looked up, and a
// BATCH_FORGET of one it never heard of, without a reply, a node made for it, or the adopted
// handle of a forgotten file losing its node.
func TestASuccessorTakesForgetsOfNodesItDoesNotKnow(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	h.replies = nil
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 3})
	batch := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(nil, 99), 1)
	h.send(fuseproto.Request{Opcode: fuseproto.OpBatchForget, Forgets: batch})
	if len(h.replies) != 0 || h.m.nodes[99] != nil || h.m.nodes[ino] == nil {
		t.Fatalf("replies %x, node 0x63 %+v, node %#x %+v", h.replies, h.m.nodes[99], ino, h.m.nodes[ino])
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
}

// A resent FLUSH whose first send's commit landed commits the attributes again under its own
// replay ID rather than take that commit's replayed result for its own: writes acknowledged while
// the first send was in flight, after its commit was built, need a later mtime.
func TestAResentFlushCommitsAgainPastItsFirstSendsCommit(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	listed := h.m.Handles(nil)
	h.now += 1e9
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	h.ok(u)
	first := h.attr(ino)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.now += 1e9
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpFlush, Unique: u | fuseproto.UniqueResend, NodeID: ino, Fh: fh}, &h.out)
	h.serve()
	h.errno(u|fuseproto.UniqueResend, EIO)
	if a := h.attr(ino); a.Mtime <= first.Mtime {
		t.Fatalf("after the resent FLUSH the attributes are %+v, its first send's %+v", a, first)
	}
}

// A successor commits the attributes of a file whose handle is Lost at that handle's close, the
// FLUSH that takes the lost writes' EIO: the predecessor's writes inside the committed size are on
// the chunks, and without a new mtime another node's kernel keeps its pages of the file across a
// later open.
func TestASuccessorCommitsALostFilesAttributesAtTheCloseThatFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.attr(ino)
	h.now += 1e9
	h.ok(h.write(ino, fh, 0, []byte("HELLO")))
	h.ok(h.write(ino, fh, 5, []byte("!")))
	listed := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed, &h.out)
	h.now += 1e9
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
	if a := h.attr(ino); a.Mtime == before.Mtime {
		t.Fatalf("after the close that took the lost writes' EIO the attributes are %+v, as before the overwrite", a)
	}
}

// A resumed mount serves the requests the kernel resent in the order it first sent them, which
// their uniques keep, not the order of its processing hash it resends them in (fuse_resend): a
// READ sent after a WRITE of its bytes but resent before it still waits for it. resentUnsorted
// serves them as resent.
func TestAResumedMountServesResentRequestsInTheOrderFirstSent(t *testing.T) {
	for _, planted := range []bool{false, true} {
		resentInOrder(t, planted)
	}
}

func resentInOrder(t *testing.T, planted bool) {
	ctx, g, out, _ := resumedMount(t, plants{resentUnsorted: planted}, Handle{Fh: 3, Ino: 6})
	for _, r := range []fuseproto.Request{
		{Opcode: fuseproto.OpRead, Unique: 10 | fuseproto.UniqueResend, NodeID: 6, Fh: 3, Size: 4},
		{Opcode: fuseproto.OpWrite, Unique: 8 | fuseproto.UniqueResend, NodeID: 6, Fh: 3, Size: 4, Data: []byte("new!")},
	} {
		if err := g.Request(ctx, 0, fuseproto.AppendRequest(nil, &r), out); err != nil {
			t.Fatal(err)
		}
	}
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	if behind := len(g.m.behind) == 1 && g.m.behind[0].req.Opcode == fuseproto.OpRead; len(g.waiting) != 0 || behind == planted {
		t.Fatalf("planted %v: %d held, %d READs behind the WRITE resent after them", planted, len(g.waiting), len(g.m.behind))
	}
}

// A READ through a handle holding a loss fails with it rather than answering the bytes from
// before the lost write, and the handle's next FSYNC still reports it: a process reading back what
// it wrote must not take the old bytes as data.
//  1. A process writes "before" and flushes, then writes "after" past the committed size.
//  2. The daemon dies; its successor takes the handle as listed, Lost.
//  3. The process reads the file through the handle, then fsyncs it.
func TestAReadThroughAHandleHoldingALossFailsWithIt(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.successor(h.m.Handles(nil), nil)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 11})
	if errno, data := h.reply(u); errno != int32(EIO) {
		t.Fatalf("a READ through a handle whose acknowledged write the crash lost answered errno %d, %q", errno, data)
	}
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}), EIO)
}

// A READ whose handle's session the mount leaves while the READ flushes the file's buffered writes
// fails EIO, as every request through a fenced handle does, rather than answering what the
// chunks hold without those writes.
//  1. A process writes "after", buffered under the grant.
//  2. It reads the file: the READ flushes the buffer first, its chunk write unanswered.
//  3. The mount takes session 8, fencing the handle; the take abandons the old chunk client, whose
//     write answers StatusMissing.
func TestAReadWhoseHandleIsFencedWhileItFlushesFails(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 2), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("after")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 5})
	h.held = false
	h.m.SetSession(8, &h.out)
	h.chunksAbandoned()
	h.serve()
	if errno, data := h.reply(u); errno != int32(EIO) {
		t.Fatalf("a READ through a handle fenced while it flushed answered errno %d, %q", errno, data)
	}
}

// chunksAbandoned answers each held chunk call StatusMissing per chunk it spans, as a take's
// abandoned chunk client completes its parts.
func (h *mount) chunksAbandoned() {
	for _, c := range h.chunks {
		for off, end := c.Off, c.Off+c.len(); off < end; off = (off/core.ChunkSize + 1) * core.ChunkSize {
			n := min(end, (off/core.ChunkSize+1)*core.ChunkSize) - off
			h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: off, Len: uint32(n), Status: chunkstore.StatusMissing, Buf: core.NoBuf}, &h.out)
		}
	}
	h.chunks = nil
}
