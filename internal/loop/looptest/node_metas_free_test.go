package looptest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
)

var orphanAttr = meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, AllocEnd: 1}

// owning leads nodeMetaGroup's replica, creates the root and a file named for each of files, and
// hands the server a table holding no session, which ends its grace period; the client's tokens
// run from 1 to len(files)+1.
func owning(t *testing.T, files ...uint64) (*nodeMetas, *meta.FS) {
	nm := newNodeMetas(t)
	if err := nm.m.d.AddMeta(nm.replica()); err != nil {
		t.Fatal(err)
	}
	nm.lead()
	fs := &meta.FS{Volume: 1}
	if err := fs.Root(&meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2}); err != nil {
		t.Fatal(err)
	}
	nm.postTxn(1, &fs.Txn)
	for i, f := range files {
		a := orphanAttr
		if err := fs.Create(meta.RootInode, meta.RootInode, fileName(f), f, &a, nil, 1); err != nil {
			t.Fatal(err)
		}
		nm.postTxn(uint64(i)+2, &fs.Txn)
	}
	if nm.m.ask == 0 {
		t.Fatal("the new owner asked for no session table")
	}
	nm.take(node.Output{Hands: []node.Hand{{Device: 7, Answers: nm.m.ask, Table: chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1}}}})
	return nm, fs
}

func fileName(f uint64) []byte { return fmt.Appendf(nil, "f%d", f) }

// unlink unlinks file f under token, which must be answered.
func (nm *nodeMetas) unlink(fs *meta.FS, token, f uint64) {
	a := orphanAttr
	if err := fs.Unlink(meta.RootInode, fileName(f), f, &a, 2); err != nil {
		nm.t.Fatal(err)
	}
	nm.postTxn(token, &fs.Txn)
	if err, ok := nm.answers[token]; !ok || err != nil {
		nm.t.Fatalf("Txn %d was answered %v, %v", token, ok, err)
	}
}

// freed reports whether file f is on the purge list.
func (nm *nodeMetas) freed(f uint64) bool {
	v, ok := nm.m.d.Meta(nodeMetaGroup).Shard().State().Tree().Get(key(nm.t, &meta.Key{Space: meta.SpaceFS, Volume: 1, Tag: meta.SlotPurge, ID: f}))
	return ok && v != nil
}

// A device's server takes the session tables its node hands it and frees an orphan at its last
// close: the table answering its ask ends the new owner's grace period, as it holds no session; a
// fenced session's open closes at its acknowledgment, and the last mount's at its release, whose
// free goes out with the next Txn.
func TestADeviceFreesAnOrphanAtItsLastClose(t *testing.T) {
	const file = 5
	nm, fs := owning(t, file, 6)
	attr := key(t, &meta.Key{Space: meta.SpaceFS, Volume: 1, Inode: file, Tag: meta.InodeAttr})
	for session := uint64(1); session <= 2; session++ {
		nm.postRead(&meta.Read{Start: attr, End: append(slices.Clone(attr), 0), Limit: 1, Reg: meta.RegOpen, Session: session, Mount: 1})
	}
	nm.unlink(fs, 4, file)
	nm.take(node.Output{Hands: []node.Hand{{Device: 7, Table: chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1}, Nodes: []uint32{9}}}}})
	if nm.freed(file) {
		t.Fatal("an orphan session 1 has open was freed")
	}
	nm.postRead(&meta.Read{Start: attr, End: append(slices.Clone(attr), 0), Limit: 1, Reg: meta.RegRelease, Session: 1, Mount: 1})
	nm.unlink(fs, 5, 6)
	if !nm.freed(file) {
		t.Fatal("the orphan was not freed at its last release, after its other opener's fence was acknowledged")
	}
}

// An orphan an unlink leaves is freed in the round of the next Txn the device serves rather than
// in a round of its own after the next Read, as each round's fsync holds up the Txns behind it: the
// free and that Txn go out as one Raft entry.
func TestAnOrphansFreeGoesOutInTheNextTxnsRound(t *testing.T) {
	nm, fs := owning(t, 5, 6)
	nm.unlink(fs, 4, 5)
	attr := key(t, &meta.Key{Space: meta.SpaceFS, Volume: 1, Inode: 6, Tag: meta.InodeAttr})
	before := nm.lastIndex()
	nm.postRead(&meta.Read{Start: attr, End: append(slices.Clone(attr), 0), Limit: 1})
	if nm.freed(5) {
		t.Fatal("a Read freed the orphan in a round of its own")
	}
	nm.unlink(fs, 5, 6)
	if !nm.freed(5) {
		t.Fatal("the next Txn did not free the orphan")
	}
	if n := nm.lastIndex() - before; n != 1 {
		t.Fatalf("the orphan's free and the next Txn took %d Raft entries", n)
	}
}

func (nm *nodeMetas) lastIndex() uint64 {
	i, _ := nm.m.d.Meta(nodeMetaGroup).Storage().LastIndex()
	return i
}
