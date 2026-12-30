package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// resentAcrossCrashedResume caches a page at the kernel, has another node close new bytes into
// the file while the host sleeps past the kernel's timeout, has the read after the wake send its
// revalidation (GETATTR_FH) to the daemon, which resumes, spares the file as it holds that fresh
// request, and crashes before answering it. The successor under session asks the kernel to resend,
// holds the resent revalidation as it takes the state, writes its first pass to the kernel, and its
// machine serves the rest. The state carries the time slept was, and the successor reads is.
func resentAcrossCrashedResume(t *testing.T, session uint64, was, is core.Tick) (p *sim.Process, old, fresh []byte) {
	old, fresh = bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, sim.PageSize)
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, old))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	var now core.Tick
	k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	h.m.left = meta.SessionLease
	h.kernel(k, -1)
	p = k.Process(0)
	p.Open("f", 0)
	h.kernel(k, -1)
	p.Read(0, sim.PageSize)
	h.kernel(k, -1)
	if p.Busy() || !bytes.Equal(p.Data, old) {
		t.Fatalf("the first read gave %d bytes, busy %v", len(p.Data), p.Busy())
	}
	h.data[ino] = fresh
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	handles := h.m.Handles(nil)
	now = 2 * cacheTime
	p.Read(0, sim.PageSize)
	if _, ok := k.Read(); !ok {
		t.Fatal("the read after the timeout sent no GETATTR")
	}
	if err := k.Write(fuseproto.AppendResend(nil)); err != nil {
		t.Fatal(err)
	}
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16), Slept: is}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, handles, nil, 0)
	g.ResumeSleep(Sleep{Slept: was, Known: true})
	var out MountOutput
	var sent [][]byte
	for fr, ok := k.Read(); ok; fr, ok = k.Read() {
		if binary.LittleEndian.Uint64(fr[8:])&fuseproto.UniqueResend == 0 {
			t.Fatalf("the kernel sent a fresh %x after the resend", fr[:24])
		}
		sent = append(sent, fr)
		if err := g.Request(ctx, 0, fr, &out); err != nil {
			t.Fatal(err)
		}
	}
	g.SetSession(ctx, session, meta.SessionLease, &out)
	if is > was && len(out.Replies) == 0 {
		t.Fatal("the successor dropped nothing")
	}
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(g.Handles(nil), &h.out)
	h.serve()
	h.replies = h.replies[:0]
	for _, fr := range sent {
		h.frame(k, fr)
	}
	h.kernel(k, -1)
	return p, old, fresh
}

// A successor under the session it resumed fails the resent revalidation its drop makes the
// kernel discard: the read never serves the page from before the close.
func TestAResentRevalidationAtASuccessorsDropServesNoStalePage(t *testing.T) {
	p, old, fresh := resentAcrossCrashedResume(t, 7, 0, core.ResumeThreshold)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// The same with the session fenced over the suspend: the successor drops the fenced handle's file,
// so the kernel discards the resent revalidation's answer, and must fail that revalidation too.
func TestAFencedSuccessorsResentRevalidationServesNoStalePage(t *testing.T) {
	p, old, fresh := resentAcrossCrashedResume(t, 8, 0, core.ResumeThreshold)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// A daemon killed and adopted on a host that never slept fails no call, though its successor reads the time
// slept a microsecond below what the state carries: it is the difference of two clocks read one after the other.
func TestAnAdoptionWithNoSuspendFailsNoRead(t *testing.T) {
	p, _, fresh := resentAcrossCrashedResume(t, 7, 501, 500)
	if p.Busy() || p.Errno != 0 || !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read failed with errno %d, or gave another page than the last close's; busy %v", p.Errno, p.Busy())
	}
}

// Two suspends of 0.6 s each, each too short for the loop to deliver Resumed, so the live mount
// drops nothing and owes nothing: a successor after them must drop nothing either, as a drop fails
// each resent revalidation EIO.
func TestShortSuspendsOweASuccessorNoDrop(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 6}}, nil, 0)
	g.ResumeSleep(Sleep{Known: true})
	var out MountOutput
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	if len(out.Replies) != 0 {
		t.Fatalf("the first successor dropped %x", out.Replies)
	}
	for _, slept := range []core.Tick{600_000, 1_200_000} {
		ctx.Now += 1_000_000
		ctx.Slept = slept
		out = MountOutput{}
		g.SetSession(ctx, 0, meta.SessionLease, &out)
		g.Flush(ctx, &out, func(Opener) *Creds { return nil }, func() {}, func([]byte) {})
	}
	g2 := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g2.Resume(7, 9, fuseproto.Params{}, g.Handles(nil), nil, 0)
	g2.ResumeSleep(g.Sleep())
	out = MountOutput{}
	g2.SetSession(ctx, 7, meta.SessionLease, &out)
	if len(out.Replies) != 0 {
		t.Fatalf("a successor after two 0.6 s suspends dropped %x (its state's sleep %+v)", out.Replies, g.Sleep())
	}
}
