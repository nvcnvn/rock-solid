package fsclient

import (
	"bytes"
	"encoding/binary"
	"github.com/nvcnvn/rock-solid/internal/core"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// As TestAReadInHandAsAnOpenGaveAttributesServesNoStalePageAcrossAResume after a fence, but a READ through an old handle makes the
// file's node anew before the resume: the new node does not know what was given before it.
func TestAReadThatMakesAForgottenFilesNodeAnewKeepsNoStalePageAcrossAResume(t *testing.T) {
	h, k, p, now, old, fresh, closes := cachedPage(t)
	q, opener := k.Process(1), k.Process(2)
	q.Open("f", 0)
	h.kernel(k, -1)
	hs := h.m.Handles(nil)
	for i := range hs {
		hs[i].Fenced = true
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(hs, &h.out)
	h.serve()
	h.replies = h.replies[:0]
	*now = 2 * cacheTime
	reads := []*sim.Process{p, q}
	reads = reads[:1]
	q.MapRead(0, sim.PageSize)
	fr, _ := k.Read()
	h.held = true
	h.frame(k, fr)
	h.held = false
	rs := h.reads
	h.reads = nil
	opener.Open("f", 0)
	h.kernel(k, -1)
	ino := h.m.handles[opener.Fh()].ino
	opener.Read(0, sim.PageSize)
	h.kernel(k, -1)
	opener.Close()
	h.kernel(k, -1)
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1 << 20})
	h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: p.Fh(), Offset: 1 << 20, Size: sim.PageSize})
	h.replies = h.replies[:0]
	closes()
	var out MountOutput
	(&Mount{m: h.m}).Resumed(&core.Context{}, &out)
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	p.Read(0, sim.PageSize)
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	for i, r := range reads {
		if len(rs) == 0 || r.Busy() || r.Errno == 0 && !bytes.Equal(r.Data, fresh) {
			t.Errorf("read %d served the old page: %v, errno %d, busy %v, %d fetches held", i, bytes.Equal(r.Data, old), r.Errno, r.Busy(), len(rs))
		}
	}
}

// A GETATTR lay unread as the daemon crashed, after the daemon gave the file's attributes by another's answer. Its successor has
// a session and has begun that GETATTR as the host sleeps and another node closes new bytes into the file: no read called after
// the resume serves the old page.
func TestAGetattrUnreadAtACrashAndBegunKeepsNoStalePageAcrossAResume(t *testing.T) {
	h, k, p, now, old, fresh, closes := cachedPage(t)
	q, later := k.Process(1), k.Process(2)
	for _, o := range []*sim.Process{q, later} {
		o.Open("f", 0)
		h.kernel(k, -1)
	}
	*now = 2 * cacheTime
	p.Read(0, sim.PageSize)
	answered, _ := k.Read()
	q.Read(0, sim.PageSize)
	h.frame(k, answered)
	hs := h.m.Handles(nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(hs, &h.out)
	h.serve()
	h.replies = h.replies[:0]
	unread, _ := k.Read()
	h.held = true
	h.frame(k, unread)
	h.held = false
	rs := h.reads
	h.reads = nil
	closes()
	var out MountOutput
	(&Mount{m: h.m, queued: binary.LittleEndian.Uint64(unread[8:])}).Resumed(&core.Context{}, &out)
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	later.Read(0, sim.PageSize)
	h.kernel(k, -1)
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	if len(rs) == 0 || later.Busy() || later.Errno != 0 || !bytes.Equal(later.Data, fresh) {
		t.Errorf("the read after the resume served the old page: %v, errno %d, busy %v", bytes.Equal(later.Data, old), later.Errno, later.Busy())
	}
}

// lostRevalidation has a read's GETATTR in hand as a LOOKUP gives the file's attributes and the host wakes from a sleep, and ends it.
func lostRevalidation(t *testing.T) (h *mount, ino, fh, u uint64) {
	h = newMount(t, Config{})
	ino, fh = h.create(meta.RootInode, "f")
	h.held = true
	u = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
	h.held = false
	rs := h.reads
	h.reads = nil
	h.lookup(meta.RootInode, "f")
	var out MountOutput
	(&Mount{m: h.m}).Resumed(&core.Context{}, &out)
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	return
}

// A file the kernel closed and forgot leaves no node behind, whatever a resume dropped while a read of it was in hand.
func TestAFileForgottenAfterAResumeLeavesNoNode(t *testing.T) {
	h, ino, fh, u := lostRevalidation(t)
	if errno, _ := h.reply(u); errno == 0 {
		t.Fatal("the read in hand across the resume was answered")
	}
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1 << 20})
	if h.m.nodes[ino] != nil {
		t.Errorf("the file's node stays")
	}
}
