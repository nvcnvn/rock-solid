package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A fenced session's commit of "lost", on its way since before the fence, reaches a leader that has not seen
// the fence and takes it if the file is as it compares. Whatever another node did to the file first, under
// no lock, stands: no byte it cut comes back, and none it wrote and synced goes.
func TestReviewAFencedCommitThatLandsLateUndoesNothingOfAnotherNode(t *testing.T) {
	resize := func(b *mount, ino, size uint64) {
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
		b.purgeNow(ino)
	}
	for _, c := range []struct {
		name, want string
		do         func(b *mount, ino, fh uint64)
	}{
		{"nothing", "baselost", func(*mount, uint64, uint64) {}},
		{"a truncate to the size it has", "base", func(b *mount, ino, _ uint64) { resize(b, ino, 4) }},
		{"a truncate and back", "ba\x00\x00", func(b *mount, ino, _ uint64) { resize(b, ino, 2); resize(b, ino, 4) }},
		{"an append", "basenx", func(b *mount, ino, fh uint64) {
			b.ok(b.write(ino, fh, 4, []byte("nx")))
			b.ok(b.sync(fuseproto.OpFsync, ino, fh))
		}},
		{"a write inside the size", "BAselost", func(b *mount, ino, fh uint64) {
			b.ok(b.write(ino, fh, 0, []byte("BA")))
			b.ok(b.sync(fuseproto.OpFsync, ino, fh))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, false)
			b := sessionNode(h, 8, gone)
			b.entry(b.lookup(meta.RootInode, "log"))
			fh := b.open(ino).Fh
			c.do(b, ino, fh)
			h.apply(commit)
			d := sessionNode(h, 9, gone)
			d.entry(d.lookup(meta.RootInode, "log"))
			if got := string(d.read(ino, d.open(ino).Fh, 0, 64)); got != c.want {
				t.Errorf("the file reads %q, want %q", got, c.want)
			}
		})
	}
}

// Unlinked and freed, the file does not come back by the late commit.
func TestReviewAFencedCommitThatLandsLateRevivesNoUnlinkedFile(t *testing.T) {
	h, ino, _, commit := lateCommit(t, false, false)
	b := sessionNode(h, 8, gone)
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("log")}))
	was := b.attrOr(ino)
	h.apply(commit)
	if now := b.attrOr(ino); (was == nil) != (now == nil) || now != nil && now.Size != was.Size && was.Nlink != 0 {
		t.Errorf("the inode was %+v and is %+v", was, now)
	}
}

// models/recall/recall.tla says that the lock's next holder "shows and sends nothing of the file before"
// its first look at the metadata, which a late commit of a fenced node ends at.
func TestReviewTheNextHolderLooksBeforeItsFirstWrite(t *testing.T) {
	for _, at := range []uint64{0, 4} {
		h, ino, _, _ := lateCommit(t, false, true)
		b := sessionNode(h, 8, gone)
		b.entry(b.lookup(meta.RootInode, "log"))
		fh := b.open(ino).Fh
		b.ok(b.write(ino, fh, 0, []byte("b"))) // It learns that no purge is pending.
		b.ok(b.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
		b.held = true
		w := b.write(ino, fh, at, []byte("nx"))
		if len(b.reads) == 0 {
			t.Errorf("a write at byte %d of 4 looks at nothing, %d chunk calls on their way, answered: %v", at, len(b.chunks), b.replied(w))
		}
	}
}
