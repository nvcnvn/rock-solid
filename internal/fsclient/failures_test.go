package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A call the mount fails with an input/output error is in its facts by why, with its opcode, its file and when; one that fails as the
// program's own doing is not.
func TestAMountsFactsSayWhyACallFailed(t *testing.T) {
	for _, c := range []struct {
		why  string
		op   fuseproto.Opcode
		errs int32
		// fail makes the call on the open file ino, whose handle is fh, and returns its unique.
		fail func(h *mount, ino, fh uint64) uint64
	}{
		{ops.FailedUnfound, fuseproto.OpRead, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
			h.chunkFails(chunkstore.StatusUnfound)
			return u
		}},
		{ops.FailedChunk, fuseproto.OpRead, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
			h.chunkFails(chunkstore.StatusMissing)
			return u
		}},
		{ops.FailedMeta, fuseproto.OpSetattr, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
			for len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
			}
			for len(h.sent) > 0 {
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrTooLarge, &h.out)
			}
			h.serve()
			return u
		}},
		{ops.FailedSession, fuseproto.OpRead, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.m.SetSession(8, &h.out)
			h.serve()
			return h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
		}},
		{ops.FailedSession, fuseproto.OpRead, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
			h.m.SetSession(8, &h.out)
			h.chunkFails(chunkstore.StatusMissing)
			return u
		}},
		{ops.FailedSession, fuseproto.OpSetattr, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
			for len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			}
			h.serve()
			if len(h.sent) == 0 {
				h.t.Fatal("no Txn is out")
			}
			for len(h.sent) > 0 {
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrFenced, &h.out)
			}
			h.serve()
			return u
		}},
		{ops.FailedLost, fuseproto.OpFsync, int32(ENOSPC), func(h *mount, ino, fh uint64) uint64 {
			h.m.handles[fh].lost = ENOSPC
			return h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
		}},
		{ops.FailedLost, fuseproto.OpRead, int32(EIO), func(h *mount, ino, fh uint64) uint64 {
			h.m.handles[fh].lost = EIO
			return h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
		}},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
		if errno, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("absent")})); errno != int32(ENOENT) {
			t.Fatalf("a lookup of no file was answered %d", errno)
		}
		g := &Mount{m: h.m}
		var f ops.Mount
		if g.failureFacts(h.ctx.Now, &f); f.Failed != nil {
			t.Fatalf("%s: before the call the facts give %+v", c.why, f.Failed)
		}
		h.ctx.Now += 5_000_000
		u := c.fail(h, ino, fh)
		if errno, _ := h.reply(u); errno != c.errs {
			t.Fatalf("%s: the call was answered errno %d, not %d", c.why, errno, c.errs)
		}
		g.failureFacts(h.ctx.Now+1_000_000, &f)
		want := ops.MountFailed{Why: c.why, Count: 1, AgeUs: 1_000_000, Op: string(appendOpcode(nil, c.op)), Inode: ino}
		if !slices.Equal(f.Failed, []ops.MountFailed{want}) {
			t.Errorf("the facts give %+v, not %+v", f.Failed, want)
		}
	}
}

// chunkFails answers every chunk call held with st.
func (h *mount) chunkFails(st chunkstore.Status) {
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Len: uint32(c.len()), Status: st, Buf: core.NoBuf}, &h.out)
	}
	h.serve()
}

// A host's suspend that costs a waiting read its GETATTR is in the mount's facts, with how long it was and the files dropped, and that
// GETATTR is counted as failed for it.
func TestAMountsFactsGiveTheSuspendItCameBackFrom(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.resend(fuseproto.Request{Opcode: fuseproto.OpGetattr, Unique: 1 << 20, NodeID: ino, Fh: fh, OpFlags: fuseproto.GetattrFh})
	g := &Mount{m: h.m, slept: Sleep{Slept: 7_000_000, Marker: 3, Known: true}}
	h.ctx.Now, h.ctx.Slept, h.ctx.Marker = 50_000_000, 42_000_000, 3
	var out MountOutput
	g.Resumed(&h.ctx, &out)
	h.held = false
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
	}
	h.serve()
	if errno, _ := h.reply(u); errno != int32(EIO) {
		t.Fatalf("the GETATTR whose answer the kernel discards was answered %d", errno)
	}
	var f ops.Mount
	g.failureFacts(h.ctx.Now+2_000_000, &f)
	if f.Resume == nil || *f.Resume != (ops.MountResume{AgeUs: 2_000_000, SleptUs: 35_000_000, DroppedFiles: 1}) || f.Takeover != nil {
		t.Errorf("the facts give the resume %+v and the take %+v", f.Resume, f.Takeover)
	}
	if len(f.Failed) != 1 || f.Failed[0].Why != ops.FailedSuspend || f.Failed[0].Inode != ino {
		t.Errorf("the facts give the failed calls %+v", f.Failed)
	}
	h.ctx.Marker = 4
	if g.Resumed(&h.ctx, &out); !g.resume.moved {
		t.Error("a changed marker is not told")
	}
	g = &Mount{}
	if g.Resumed(&h.ctx, &out); g.resume.at != 0 {
		t.Errorf("a mount with no time slept to compare with says its host slept for %d", g.resume.slept)
	}
}

// A daemon that takes a mount over gives what its predecessor's state said of the host's time suspended and what it read itself, also
// when it dropped nothing, and one that starts afresh gives none.
func TestADaemonThatTookAMountOverSaysWhatItReadOfTheHostsSuspends(t *testing.T) {
	for _, c := range []struct {
		was, is, slept core.Tick
		files          uint32
		resumed        bool
	}{{500, 501, 1, 0, true}, {500, 2_000_500, 2_000_000, 1, true}, {500, 2_000_500, 0, 0, false}} {
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
		if c.resumed {
			g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 5, Ino: 6, Open: 2}}, nil, 0)
			g.ResumeSleep(Sleep{Slept: c.was, Known: true})
		}
		var out MountOutput
		g.SetSession(&core.Context{Now: 9, Slept: c.is, Pool: sim.NewPool(1<<20, 64)}, 7, meta.SessionLease, &out)
		var f ops.Mount
		g.failureFacts(9, &f)
		if !c.resumed {
			if f.Takeover != nil {
				t.Errorf("a mount that took over nothing gives %+v", f.Takeover)
			}
			continue
		}
		want := ops.MountTakeover{Host: ops.MountResume{SleptUs: c.slept, DroppedFiles: c.files}, SavedSleptUs: c.was, ReadSleptUs: c.is}
		if f.Takeover == nil || *f.Takeover != want {
			t.Errorf("state %d, read %d: the facts give %+v, not %+v", c.was, c.is, f.Takeover, want)
		}
		if !g.News(9, &f) || f.Takeover == nil || g.News(9, &f) {
			t.Error("the log is not told of the take once")
		}
	}
}

// The daemon's log hears of failed calls at once and then at most once a minute per reason, with those since, and a pass with nothing to
// say allocates nothing.
func TestTheLogHearsOfFailedCallsOnceAMinute(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	g := &Mount{m: h.m}
	h.m.SetSession(8, &h.out)
	h.serve()
	var f ops.Mount
	fail := func(at core.Tick) {
		h.ctx.Now = at
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
	}
	fail(1_000_000)
	if !g.News(1_000_000, &f) || len(f.Failed) != 1 || f.Failed[0].Count != 1 {
		t.Fatalf("the first failed call gives the log %+v", f.Failed)
	}
	fail(2_000_000)
	fail(3_000_000)
	if n := testing.AllocsPerRun(100, func() {
		if g.News(60_999_999, &f) {
			t.Error("the log is told again within a minute")
		}
	}); n != 0 {
		t.Errorf("a pass with no news allocates %v times", n)
	}
	if !g.News(61_000_000, &f) || len(f.Failed) != 1 || f.Failed[0].Count != 2 {
		t.Fatalf("a minute later the log is given %+v", f.Failed)
	}
}
