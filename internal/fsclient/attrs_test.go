package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A LOOKUP of a file other processes keep stat-ing answers once a GETATTR read after it does:
// - a process looks f up, and the machine fetches f's attributes;
// - during that fetch another process's GETATTR of f comes, and fetches them too;
// - the LOOKUP's fetch is answered, stale for the GETATTR read after it, then the GETATTR's;
// - the GETATTR answers, and the next one comes during whatever the LOOKUP waits for.
// Issue #148: seed 4312 of the write-back run held an open's LOOKUP 103 ms after faults healed.
func TestALookupOfAFileOthersKeepStatingAnswersWithTheirGetattrs(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	b := h.attr(ino)
	b.Size = 99
	h.setAttr(ino, b)
	h.held, h.replies = true, nil
	look := h.lookup(meta.RootInode, "f")
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.reads = nil
	h.serve()
	for range 3 {
		stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
			h.serve()
		}
		h.ok(stat)
	}
	if !h.replied(look) {
		t.Fatal("the LOOKUP of f still waits after three GETATTRs of f, each read during its fetch, answered")
	}
	if e := h.entry(look); e.NodeID != ino || e.Attr.Size != 99 {
		t.Fatalf("the LOOKUP of f answered %+v", e)
	}
}

func (h *mount) take() []Read {
	rs := h.reads
	h.reads = nil
	return rs
}

// lookupFetching sends a LOOKUP of name in the root and answers its entry read, leaving its fetch
// of the child's attributes out.
func (h *mount) lookupFetching(name string) (uint64, []Read) {
	u := h.lookup(meta.RootInode, name)
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	return u, h.take()
}

// A LOOKUP riding a GETATTR's fetch whose Read fails fetches again and answers:
// - a process looks f up; during its fetch another stats f, which fetches too;
// - the LOOKUP's fetch is answered, stale for the GETATTR, and it rides the GETATTR's fetch;
// - that fetch fails, and the GETATTR answers EIO.
func TestARiderWhoseFetcherFailsFetchesAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held, h.replies = true, nil
	look, lf := h.lookupFetching("f")
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	sf := h.take()
	for _, rd := range lf {
		h.answerRead(rd)
	}
	h.serve()
	if len(h.reads) != 0 || h.replied(look) {
		t.Fatalf("the stale LOOKUP did not ride the GETATTR's fetch: %d reads", len(h.reads))
	}
	for _, rd := range sf {
		h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
	}
	h.serve()
	h.errno(stat, EIO)
	h.held = false
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	if !h.replied(look) {
		t.Fatal("the LOOKUP of f still waits after the fetch it rode failed")
	}
	if e := h.entry(look); e.NodeID != ino {
		t.Fatalf("the LOOKUP answered %+v", e)
	}
}

// A directory's LOOKUP riding another's fetch, one of whose two Reads fails, fetches again once
// the other is answered and the fetcher answers EIO.
func TestADirectoryRiderWhoseFetcherFailsFetchesAgain(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.held, h.replies = true, nil
	first, f1 := h.lookupFetching("d")
	second, f2 := h.lookupFetching("d")
	if len(f2) != 2 {
		t.Fatalf("a directory's fetch sent %d reads", len(f2))
	}
	for _, rd := range f1 {
		h.answerRead(rd)
	}
	h.serve()
	if len(h.reads) != 0 || h.replied(first) {
		t.Fatalf("the stale LOOKUP did not ride the later one's fetch: %d reads", len(h.reads))
	}
	h.m.ReadFailed(&h.ctx, f2[0].Token, &h.out)
	h.serve()
	h.answerRead(f2[1])
	h.serve()
	h.errno(second, EIO)
	h.held = false
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	if !h.replied(first) {
		t.Fatal("the LOOKUP of d still waits after the fetch it rode failed")
	}
	if e := h.entry(first); e.NodeID != d {
		t.Fatalf("the LOOKUP answered %+v", e)
	}
}

// A rider handed a fetch that a later request overtook answers no attributes from it:
// - a LOOKUP's fetch goes stale for a GETATTR and rides the GETATTR's fetch;
// - a third process stats f during that fetch, which then answers with size 50;
// - f's size becomes 99 before the third GETATTR's fetch is answered.
// None may answer size 50, fetched before the third GETATTR was read.
func TestARiderAnswersNothingFromAnOvertakenFetch(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held, h.replies = true, nil
	look, lf := h.lookupFetching("f")
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	sf := h.take()
	for _, rd := range lf {
		h.answerRead(rd)
	}
	h.serve()
	third := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	tf := h.take()
	b := h.attr(ino)
	b.Size = 50
	h.setAttr(ino, b)
	for _, rd := range sf {
		h.answerRead(rd)
	}
	h.serve()
	if h.replied(look) || h.replied(stat) {
		t.Fatal("an attribute request answered with a fetch a GETATTR read after it overtook")
	}
	b.Size = 99
	h.setAttr(ino, b)
	h.held = false
	for _, rd := range append(tf, h.take()...) {
		h.answerRead(rd)
	}
	h.serve()
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(third)); err != nil || a.Size != 99 {
		t.Fatalf("the third GETATTR answered %+v %v", a, err)
	}
	if e := h.entry(look); e.Attr.Size != 99 {
		t.Fatalf("the LOOKUP answered size %d, want 99", e.Attr.Size)
	}
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(stat)); err != nil || a.Size != 99 {
		t.Fatalf("the GETATTR answered %+v %v", a, err)
	}
}

// A LOOKUP of a file another process keeps reading or writing answers: each READ or WRITE of f
// comes during the LOOKUP's fetch and is answered before the fetch is.
func TestALookupOfAFileAnotherProcessKeepsReadingOrWritingAnswers(t *testing.T) {
	t.Skip("phase-6-testing: A LOOKUP or GETATTR answers while another process keeps reading or writing the file")
	for _, kind := range []string{"read", "write"} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("hello")))
		h.held, h.replies = true, nil
		look, fetch := h.lookupFetching("f")
		for i := range 10 {
			r := fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 5}
			if kind == "write" {
				r = fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: uint64(5 + i), Size: 1, Data: []byte("x")}
			}
			u := h.send(r)
			for k := 0; !h.replied(u) && len(h.reads)+len(h.chunks)+len(h.sent) > 0 && k < 20; k++ {
				rs, cs, ss := h.reads, h.chunks, h.sent
				h.reads, h.chunks, h.sent = nil, nil, nil
				for _, rd := range rs {
					h.answerRead(rd)
				}
				for _, c := range cs {
					h.answerChunk(c)
				}
				for _, s := range ss {
					h.answerTxn(s)
				}
				h.serve()
			}
			if !h.replied(u) {
				t.Fatalf("%s: the %s itself waits", kind, kind)
			}
			for _, rd := range fetch {
				h.answerRead(rd)
			}
			h.serve()
			fetch = h.take()
		}
		if !h.replied(look) {
			t.Errorf("%s: the LOOKUP of f still waits after 10 %ss of f, each read during its fetch and answered before it", kind, kind)
		}
	}
}

// A GETATTR whose fetch spans a lapse of the session lease gives the kernel no attributes it read
// before the lease ran again to cache:
// - a process stats f, and the machine's fetch reads f's size, 0;
// - another node's close commits size 7768;
// - the lease runs out and runs again, then the fetch's answer comes.
// Cached past the lapse, size 0 would serve a read on another of the process's handles nothing of
// the close. Issue #198: seed 4139 of the adoption run read 0 bytes after another node's close.
func TestAGetattrFetchedBeforeALapseCachesNoAttributesItRead(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	rds := h.take()
	read := make([][]meta.KV, len(rds))
	for i, rd := range rds {
		read[i] = h.scanNow(rd)
	}
	b := h.attr(ino)
	b.Size = 7768
	h.setAttr(ino, b)
	h.held = false
	h.m.Leased(&h.ctx, &h.out)
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, read[i], &h.out)
	}
	h.serve()
	if sec, nsec, a, err := fuseproto.DecodeAttrOut(h.ok(u)); err != nil || a.Size != 7768 && sec+uint64(nsec) != 0 {
		t.Fatalf("the GETATTR gave size %d for %d s %d ns, read before the lease ran again: %v", a.Size, sec, nsec, err)
	}
}

// The mount hands its machine the lease running again whenever it ran out since the mount last
// counted it, so a GETATTR whose fetch spans the lapse caches nothing it read before; and only
// then, so a fetch answered while the lease still runs is not sent again:
// - a process stats f, and the machine's fetch reads f's size, 0;
// - another node's close commits size 7768;
// - the node hands the mount its session and time left, then the fetch's answer comes.
func TestTheMountRefetchesAttributesReadBeforeItsLeaseRanAgainOnly(t *testing.T) {
	for _, c := range []struct {
		name  string
		lapse func(h *mount, g *Mount, out *MountOutput)
		fresh bool
	}{
		{"renewed in the pass that finds its count ran out", func(h *mount, g *Mount, out *MountOutput) {
			h.ctx.Now = g.until
			g.SetSession(&h.ctx, 7, meta.SessionLease, out)
		}, true},
		{"renewed after a pass handed no time left before its count ran out", func(h *mount, g *Mount, out *MountOutput) {
			h.ctx.Now = g.until - 1
			g.SetSession(&h.ctx, 7, 0, out)
			g.SetSession(&h.ctx, 7, meta.SessionLease, out)
		}, true},
		{"renewed before its count ran out", func(h *mount, g *Mount, out *MountOutput) {
			h.ctx.Now = g.until - 1
			g.SetSession(&h.ctx, 7, meta.SessionLease, out)
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, _ := h.create(meta.RootInode, "f")
			g, out := h.gate(7)
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			rds := h.take()
			read := make([][]meta.KV, len(rds))
			for i, rd := range rds {
				read[i] = h.scanNow(rd)
			}
			b := h.attr(ino)
			b.Size = 7768
			h.setAttr(ino, b)
			h.held = false
			c.lapse(h, g, out)
			h.m.left = remaining(g.until, h.ctx.Now) // as Mount.feed sets it for the fetch's answer
			for i, rd := range rds {
				h.m.ReadDone(&h.ctx, rd.Token, read[i], &h.out)
			}
			h.serve()
			sec, nsec, a, err := fuseproto.DecodeAttrOut(h.ok(u))
			if err != nil {
				t.Fatal(err)
			}
			cached := sec != 0 || nsec != 0
			if c.fresh && a.Size != 7768 && cached {
				t.Fatalf("the GETATTR gave size %d for %d s %d ns, read before the lease ran again", a.Size, sec, nsec)
			}
			if !c.fresh && a.Size != 0 {
				t.Fatalf("the GETATTR fetched again (size %d) while the lease never ran out", a.Size)
			}
		})
	}
}

// A direct READ after the session lease ran again reads the size afresh, as the kernel's own
// GETATTR would, rather than answer at a size the machine read before the lapse:
// - a process writes "before" to f and fsyncs it, then writes "after", which the mount buffers;
// - a successor adopts the mount, so the handle holds an untold loss and the next open is direct;
// - a process opens f again, direct, and reads it: 6 bytes;
// - another node writes 1024 bytes over f and fsyncs them;
// - the lease runs out and runs again, then the direct handle reads f.
// Issue #258: seed 7593196443 of the adoption run, writing back, read short of another node's
// close after its node resumed from a suspend that outlasted the lease.
func TestADirectReadAfterALapseSeesACloseBeforeIt(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.successor(h.m.Handles(nil), nil)
	o := h.open(ino)
	if o.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatalf("an open while fh holds an untold loss answered flags %#x, want direct I/O", o.Flags)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, o.Fh), EIO)
	if got := h.read(ino, o.Fh, 0, 2048); len(got) != 6 {
		t.Fatalf("the direct handle read %d bytes before the other node's write, want 6", len(got))
	}
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 0, bytes.Repeat([]byte{'b'}, 1024)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	if got := h.read(ino, o.Fh, 0, 2048); len(got) != 1024 {
		t.Errorf("the direct handle read %d bytes after the lease ran again, want the 1024 another node's fsync committed before the lapse", len(got))
	}
}

// A fetch sent before the lease ran again and answered after it, here a drain's, leaves an open
// file's next direct READ fetching afresh: its attributes may predate another node's close during
// the lapse.
func TestAFetchFromBeforeALapseLeavesTheDirectReadFetching(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.successor(h.m.Handles(nil), nil)
	o := h.open(ino)
	h.errno(h.sync(fuseproto.OpFsync, ino, o.Fh), EIO)
	if got := h.read(ino, o.Fh, 0, 2048); len(got) != 6 || o.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatalf("the handle, flags %#x, read %d bytes before the other node's write, want 6, direct", o.Flags, len(got))
	}
	h.held = true
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	rds := h.take()
	if len(rds) == 0 {
		t.Fatal("the drain sent no read")
	}
	kvs := make([][]meta.KV, len(rds))
	for i, rd := range rds {
		kvs[i] = h.scanNow(rd)
		if rd.Reg == meta.RegDrained {
			pk := h.m.key(nil, ino, meta.SlotPurge, nil)
			kvs[i] = append(kvs[i], h.scanNow(Read{Start: pk, End: append(pk, 0), Limit: 1})...)
		}
	}
	h.held = false
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 0, bytes.Repeat([]byte{'b'}, 1024)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, kvs[i], &h.out)
	}
	h.serve()
	if got := h.read(ino, o.Fh, 0, 2048); len(got) != 1024 {
		t.Errorf("the direct handle read %d bytes after the lease ran again, want the 1024 another node's fsync committed during the lapse", len(got))
	}
}
