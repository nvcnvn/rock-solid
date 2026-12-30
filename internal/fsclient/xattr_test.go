package fsclient

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (h *mount) setxattr(ino uint64, name string, v []byte, flags uint32) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpSetxattr, NodeID: ino, Name: []byte(name), Data: v, Size: uint32(len(v)), OpFlags: flags})
}

func (h *mount) getxattr(ino uint64, name string, size uint32) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: ino, Name: []byte(name), Size: size})
}

// xhead is the head the store holds under inode ino's xattr name.
func (h *mount) xhead(ino uint64, name string) []byte {
	h.t.Helper()
	k := h.m.key(nil, ino, meta.InodeXattr, []byte(name))
	var r meta.ScanResult
	if err := h.s.Scan(k, append(k, 0), 1, &r); err != nil || len(r.KVs) != 1 {
		h.t.Fatalf("no xattr %s on %#x: %v", name, ino, err)
	}
	return bytes.Clone(r.KVs[0].Value)
}

// size is the length a GETXATTR or LISTXATTR of size 0 answered.
func (h *mount) size(unique uint64) uint64 {
	h.t.Helper()
	b := h.ok(unique)
	if len(b) != 8 {
		h.t.Fatalf("a length reply of %d bytes", len(b))
	}
	return binary.LittleEndian.Uint64(b)
}

func TestA64KiBXattrIsWrittenAndReadBackInPieces(t *testing.T) {
	h := newMount(t, Config{Strict: true})
	ino, _ := h.create(meta.RootInode, "f")
	big := bytes.Repeat([]byte("resource fork "), meta.MaxSplit/14+1)[:meta.MaxSplit]
	h.ok(h.setxattr(ino, "user.fork", big, 0))
	if n := h.keys(ino, meta.InodeXattr|meta.PieceBit); n != meta.Pieces(meta.MaxSplit) {
		t.Fatalf("a 64 KiB xattr in %d pieces, want %d", n, meta.Pieces(meta.MaxSplit))
	}
	if n := h.size(h.getxattr(ino, "user.fork", 0)); n != meta.MaxSplit {
		t.Fatalf("getxattr's length %d", n)
	}
	if got := h.ok(h.getxattr(ino, "user.fork", meta.MaxSplit)); !bytes.Equal(got, big) {
		t.Fatalf("read back %d bytes, not the value", len(got))
	}
	h.errno(h.getxattr(ino, "user.fork", meta.MaxSplit-1), ERANGE)
	h.errno(h.setxattr(ino, "user.big", append(big, 0), 0), E2BIG)

	h.ok(h.setxattr(ino, "user.fork", []byte("small"), 0))
	if n := h.keys(ino, meta.InodeXattr|meta.PieceBit); n != 0 {
		t.Fatalf("a shorter value left %d pieces", n)
	}
	h.ok(h.setxattr(ino, "user.a", []byte("1"), xattrCreate))
	h.errno(h.setxattr(ino, "user.a", []byte("2"), xattrCreate), EEXIST)
	h.errno(h.setxattr(ino, "user.b", []byte("2"), xattrReplace), ENODATA)
	h.ok(h.setxattr(ino, "user.a", []byte("2"), xattrReplace))
	if got := h.ok(h.getxattr(ino, "user.a", 10)); string(got) != "2" {
		t.Fatalf("getxattr after a replace %q", got)
	}
	list := h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino, Size: 100})
	if got := h.ok(list); string(got) != "user.a\x00user.fork\x00" {
		t.Fatalf("listxattr %q", got)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte("user.fork")}))
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte("user.fork")}), ENODATA)
	h.errno(h.getxattr(ino, "user.fork", 10), ENODATA)

	d := h.mkdir(meta.RootInode, "d")
	h.ok(h.setxattr(d, "user.DOSATTRIB", []byte("0x10"), 0))
	h.ok(h.setxattr(meta.RootInode, "user.DOSATTRIB", []byte("0x10"), 0))
	if got := h.ok(h.getxattr(d, "user.DOSATTRIB", 10)); string(got) != "0x10" {
		t.Fatalf("a directory's xattr %q", got)
	}
}

func TestSmallXattrsAreAnsweredFromTheAttributeCacheWithinItsTimeout(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.setxattr(ino, "user.DOSATTRIB", []byte("0x20"), 0))
	h.entry(h.lookup(meta.RootInode, "f"))

	// Another node changes the value: until the attributes' timeout ends, the cache answers.
	a := h.attr(ino)
	f := meta.FS{Volume: vol}
	if err := f.SetXattr(ino, &a, 0, []byte("user.DOSATTRIB"), []byte("0x21"), h.xhead(ino, "user.DOSATTRIB"), false, 0); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	h.held = true
	got, missing := h.getxattr(ino, "user.DOSATTRIB", 10), h.getxattr(ino, "user.missing", 10)
	if len(h.reads) != 0 {
		t.Fatalf("%d reads for xattrs the cache holds", len(h.reads))
	}
	if string(h.ok(got)) != "0x20" {
		t.Fatalf("cached getxattr %q", h.ok(got))
	}
	h.errno(missing, ENODATA)
	if b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino})); len(h.reads) != 0 || binary.LittleEndian.Uint64(b) != uint64(len("user.DOSATTRIB\x00")) {
		t.Fatalf("cached listxattr's length %x, %d reads", b, len(h.reads))
	}
	h.held = false

	h.ctx.Now += cacheTime
	if got := h.ok(h.getxattr(ino, "user.DOSATTRIB", 10)); string(got) != "0x21" {
		t.Fatalf("getxattr past the timeout %q", got)
	}
	h.entry(h.lookup(meta.RootInode, "f"))
	h.ok(h.setxattr(ino, "user.DOSATTRIB", []byte("0x22"), 0))
	if got := h.ok(h.getxattr(ino, "user.DOSATTRIB", 10)); string(got) != "0x22" {
		t.Fatalf("getxattr after the mount's own set %q", got)
	}
}

// A GETXATTR whose pieces are read after another node's set replaced the value whose head it
// read answers a whole value, the new one, never the old head joined to the new pieces.
func TestAPiecedXattrReadAcrossAnotherNodesSetIsNotTorn(t *testing.T) {
	h := newMount(t, Config{Strict: true})
	ino, _ := h.create(meta.RootInode, "f")
	old, set := bytes.Repeat([]byte("o"), 3000), bytes.Repeat([]byte("n"), 3000)
	h.ok(h.setxattr(ino, "user.v", old, 0))
	h.held = true
	u := h.getxattr(ino, "user.v", 4000)
	for i := 0; i < 10 && len(h.reads) > 0; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			var k meta.Key
			if set != nil && meta.DecodeKey(rd.Start, &k) == nil && k.Tag&meta.PieceBit != 0 {
				a := h.attr(ino)
				f := meta.FS{Volume: vol}
				if err := f.SetXattr(ino, &a, 0, []byte("user.v"), set, h.xhead(ino, "user.v"), false, 0); err != nil {
					t.Fatal(err)
				}
				h.apply(&f.Txn)
				old, set = set, nil
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if got := h.ok(u); !bytes.Equal(got, old) {
		t.Fatalf("read %q… (%d bytes) across a set", got[:min(len(got), 4)], len(got))
	}
}

// A GETXATTR whose pieces are read after another node shrank the value reads it again from its
// head, and answers the new value.
func TestAPiecedXattrReadAcrossAnotherNodesShrinkingSetReadsAgain(t *testing.T) {
	h := newMount(t, Config{Strict: true})
	ino, _ := h.create(meta.RootInode, "f")
	old, set := bytes.Repeat([]byte("o"), 5000), bytes.Repeat([]byte("n"), 1500)
	h.ok(h.setxattr(ino, "user.v", old, 0))
	h.held = true
	u := h.getxattr(ino, "user.v", 6000)
	for i := 0; i < 10 && len(h.reads) > 0; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			var k meta.Key
			if set != nil && meta.DecodeKey(rd.Start, &k) == nil && k.Tag&meta.PieceBit != 0 {
				a := h.attr(ino)
				f := meta.FS{Volume: vol}
				if err := f.SetXattr(ino, &a, 0, []byte("user.v"), set, h.xhead(ino, "user.v"), false, 0); err != nil {
					t.Fatal(err)
				}
				h.apply(&f.Txn)
				set = nil
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if b := h.ok(u); len(b) != 1500 {
		t.Errorf("got %d bytes, want the 1500 of the new value", len(b))
	}
}

// An OPEN's attribute fetch read before the mount's own SETXATTR commits does not refill the
// xattr cache with the value before it.
func TestAnAttributeFetchReadBeforeTheMountsOwnSetxattrDoesNotRefillItsCache(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.setxattr(ino, "user.DOSATTRIB", []byte("0x20"), 0))
	h.entry(h.lookup(meta.RootInode, "f"))
	h.held = true
	op := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	openReads := h.reads
	h.reads = nil
	var stale [][]meta.KV
	for _, rd := range openReads {
		stale = append(stale, h.scanNow(rd))
	}
	set := h.setxattr(ino, "user.DOSATTRIB", []byte("0x21"), 0)
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
		h.serve()
	}
	h.ok(set)
	for i, rd := range openReads {
		h.m.ReadDone(&h.ctx, rd.Token, stale[i], &h.out)
	}
	h.serve()
	h.drainHeld()
	h.held = false
	h.ok(op)
	if got := h.ok(h.getxattr(ino, "user.DOSATTRIB", 10)); string(got) != "0x21" {
		t.Errorf("getxattr after the mount's own set answered %q", got)
	}
}

// A split value whose piece never joins its head, as a corrupt piece, fails EIO after a bounded
// number of reads again.
func TestAPiecedReadThatNeverJoinsFailsEIO(t *testing.T) {
	h := newMount(t, Config{Strict: true})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.setxattr(ino, "user.v", bytes.Repeat([]byte("v"), 3000), 0))
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeXattr | meta.PieceBit, Piece: 1, Name: []byte("user.v")})
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range [][]byte{[]byte("corrupt"), bytes.Repeat([]byte("x"), meta.MaxValue)} {
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(k, piece)}})
		h.held = true
		u := h.getxattr(ino, "user.v", 4000)
		if !h.pump(100) {
			t.Fatal("the read is still reading after 100 answers")
		}
		h.held = false
		h.errno(u, EIO)
	}
}

// A set built from a head another node's larger set replaced before it commits reads again, so
// it deletes every piece of that value and leaves none behind. It sets a directory's, whose Txn
// checks its P rather than its attributes, which the other set moves, so only the head check
// catches the race.
func TestASetRacingAnotherNodesLargerSetLeavesNoPieces(t *testing.T) {
	h := newMount(t, Config{Strict: true})
	ino := h.mkdir(meta.RootInode, "d")
	h.ok(h.setxattr(ino, "user.v", bytes.Repeat([]byte("o"), 1500), 0))
	h.held = true
	u := h.setxattr(ino, "user.v", []byte("small"), 0)
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	a := h.attr(ino)
	f := meta.FS{Volume: vol}
	if err := f.SetXattr(ino, &a, meta.RootInode, []byte("user.v"), bytes.Repeat([]byte("n"), 9000), h.xhead(ino, "user.v"), false, 0); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.held = false
	for len(h.sent) > 0 {
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
		h.serve()
	}
	h.ok(u)
	if n := h.keys(ino, meta.InodeXattr|meta.PieceBit); n != 0 {
		t.Fatalf("a set of 5 bytes left %d pieces", n)
	}
}

// SETXATTR and REMOVEXATTR move the inode's ctime, as Linux's do, in the store and as the mount
// shows it.
func TestXattrChangesMoveTheCtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	for _, u := range []func() uint64{
		func() uint64 { return h.setxattr(ino, "user.v", []byte("1"), 0) },
		func() uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte("user.v")})
		},
	} {
		before := h.attr(ino).Ctime
		h.ok(u())
		if a := h.attr(ino); a.Ctime <= before {
			t.Fatalf("ctime %d after an xattr change, %d before", a.Ctime, before)
		}
		if e := h.entry(h.lookup(meta.RootInode, "f")); setTime(e.Attr.Ctime, e.Attr.CtimeNsec) != h.attr(ino).Ctime {
			t.Fatalf("the mount shows ctime %d.%09d, the store holds %d", e.Attr.Ctime, e.Attr.CtimeNsec, h.attr(ino).Ctime)
		}
	}
}

// A SETXATTR whose cached attributes are older than another node's change caches the ctime the
// store's Bump gives, from the attributes its Txn checked.
func TestASetxattrCachesTheCtimeTheStoreGives(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	b := h.attr(ino)
	b.Ctime = h.now + 1e12
	h.setAttr(ino, b)
	h.ok(h.setxattr(ino, "user.v", []byte("1"), 0))
	if n, st := h.m.nodes[ino], h.attr(ino).Ctime; n == nil || n.attr.Ctime != st {
		t.Fatalf("the mount caches %+v, the store holds ctime %d", n, st)
	}
}

// A GETXATTR the cache misses, as the kernel's security.capability before each write, reads the
// attributes and the first heads and refills the cache, so the next one reads nothing.
func TestAGetxattrTheCacheMissesRefillsIt(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ctx.Now += cacheTime
	h.errno(h.getxattr(ino, "security.capability", 0), ENODATA)
	h.held = true
	missing := h.getxattr(ino, "security.capability", 0)
	if len(h.reads) != 0 {
		t.Fatalf("%d reads for an xattr the last miss read", len(h.reads))
	}
	h.held = false
	h.errno(missing, ENODATA)
}

// The kernel removes security.capability before a write when GETXATTR says it is there, and fails
// the write with any REMOVEXATTR error but EOPNOTSUPP: a head the cache holds after another node
// removed it, as that node's own write does, fails this node's next write with ENODATA.
func TestAGetxattrOfACapabilityAnotherNodeRemovedAnswersENODATA(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.setxattr(ino, "security.capability", []byte("cap"), 0))
	h.ctx.Now += cacheTime
	if n := h.size(h.getxattr(ino, "security.capability", 0)); n != 3 {
		t.Fatalf("a capability of %d bytes", n)
	}
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte("security.capability")}))
	h.errno(h.getxattr(ino, "security.capability", 0), ENODATA)
}

// A file with more xattrs than a fetch reads: a name that sorts before the last head read is known
// absent from the fetch alone, and one past it is read.
func TestAGetxattrPastTheFetchedHeadsReadsOnlyNamesAfterThem(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	for i := range xattrsCached + 1 {
		h.ok(h.setxattr(ino, "user."+strconv.Itoa(i), []byte{byte(i)}, 0))
	}
	reads := func(name string) (int, uint64) {
		h.held = true
		u := h.getxattr(ino, name, 64)
		n := 0
		for len(h.reads) > 0 {
			rs := h.reads
			h.reads, n = nil, n+len(rs)
			for _, rd := range rs {
				h.answerRead(rd)
			}
			h.serve()
		}
		h.held = false
		h.m.nodes[ino].xUntil = 0
		return n, u
	}
	n, u := reads("security.capability")
	h.errno(u, ENODATA)
	if n != 1 {
		t.Fatalf("%d reads for a name before the fetched heads", n)
	}
	last := "user." + strconv.Itoa(xattrsCached)
	n, u = reads(last)
	if v := h.ok(u); n != 2 || !bytes.Equal(v, []byte{xattrsCached}) {
		t.Fatalf("%d reads answered %q for %s", n, v, last)
	}
}

// A caller who sets, reads or removes a POSIX ACL is told ACLs are not supported, whether or not an older build
// stored one, and nothing of the file changes: neither its mode nor the bytes stored. A list names no ACL.
func TestAPosixACLIsRefusedAndAStoredOneIsNotListed(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	d := h.mkdir(meta.RootInode, "d")
	names := []string{"system.posix_acl_access", "system.posix_acl_default"}
	list := func(ino uint64) string {
		return string(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino, Size: 1000})))
	}
	refused := func(ino uint64) {
		t.Helper()
		before := h.attr(ino)
		for _, name := range names {
			for _, flags := range []uint32{0, xattrCreate, xattrReplace} {
				h.errno(h.setxattr(ino, name, []byte("new"), flags), EOPNOTSUPP)
			}
			h.errno(h.getxattr(ino, name, 0), EOPNOTSUPP)
			h.errno(h.getxattr(ino, name, 100), EOPNOTSUPP)
			h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte(name)}), EOPNOTSUPP)
		}
		if a := h.attr(ino); a != before {
			t.Errorf("inode %#x is %+v after refused ACLs, want %+v", ino, a, before)
		}
	}
	for _, ino := range []uint64{f, d} {
		refused(ino)
		if n := h.keys(ino, meta.InodeXattr); n != 0 {
			t.Errorf("inode %#x holds %d xattrs after refused ACLs", ino, n)
		}
		h.ok(h.setxattr(ino, "user.a", []byte("1"), 0))
		var up uint64
		if ino == d {
			up = meta.RootInode
		}
		for _, name := range names {
			a := h.attr(ino)
			fs := meta.FS{Volume: vol}
			if err := fs.SetXattr(ino, &a, up, []byte(name), []byte("old build's"), nil, true, a.Ctime+1); err != nil {
				t.Fatal(err)
			}
			h.apply(&fs.Txn)
		}
	}
	h.ctx.Now += cacheTime
	for i, ino := range []uint64{f, d} {
		if got := list(ino); got != "user.a\x00" {
			t.Errorf("scanned list of %#x is %q", ino, got)
		}
		h.entry(h.lookup(meta.RootInode, []string{"f", "d"}[i]))
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpListxattr, NodeID: ino, Size: 1000})
		if len(h.reads) != 0 {
			t.Fatalf("the list of %#x is not answered from the cache", ino)
		}
		h.held = false
		if got := string(h.ok(u)); got != "user.a\x00" {
			t.Errorf("cached list of %#x is %q", ino, got)
		}
		refused(ino)
		for _, name := range names {
			if got := h.xhead(ino, name); !bytes.Contains(got, []byte("old build's")) {
				t.Errorf("%s stored on %#x is now %q", name, ino, got)
			}
		}
		if got := string(h.ok(h.getxattr(ino, "user.a", 10))); got != "1" {
			t.Errorf("user.a of %#x is %q", ino, got)
		}
	}
}
