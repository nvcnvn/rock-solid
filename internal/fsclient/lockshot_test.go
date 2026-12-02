package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// SQLite tells a hot journal, left by a writer that crashed mid-commit, by asking F_GETLK for a
// write lock of its RESERVED byte: a lock there means a live writer, and the journal is not
// rolled back. Widened, another reader's SHARED range answers as that lock, so readers arriving
// together after the crash each skip the rollback and read the half-written database.
func TestAReaderBesideAnotherFindsNoReservedLock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	_, body := h.reply(h.send(lk(fuseproto.OpGetlk, ino, fh, 2, 1<<30+1, 1<<30+1, fuseproto.LockWrite, false)))
	if typ := le.Uint32(body[16:]); typ != fuseproto.LockUnlock {
		t.Fatalf("GETLK of the RESERVED byte beside a reader answered type %d, which SQLite reads as a live writer", typ)
	}
}

// The same probe beside a reader on another node, whose session's key is shared.
func TestAReaderBesideAnotherNodesReaderFindsNoReservedLock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	b := otherNode(h)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	_, body := h.reply(h.send(lk(fuseproto.OpGetlk, ino, fh, 2, 1<<30+1, 1<<30+1, fuseproto.LockWrite, false)))
	if typ := le.Uint32(body[16:]); typ != fuseproto.LockUnlock {
		t.Fatalf("GETLK of the RESERVED byte beside another node's reader answered type %d, which SQLite reads as a live writer", typ)
	}
}
