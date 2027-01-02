package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// creating is a mount that sent the Txn of a CREATE of "f" in the root, its answer still to come.
type creating struct {
	*mount
	unique uint64
	txn    TxnSend
	// ino is the file it makes.
	ino uint64
}

func newCreating(t *testing.T, p plants) *creating {
	h := &creating{mount: newMount(t, Config{})}
	h.m.plant = p
	h.held = true
	h.unique = h.mount.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	for len(h.sent) == 0 || h.sent[0].Opens == 0 {
		reads, sent := h.take(), h.sent
		if h.sent = nil; len(reads)+len(sent) == 0 {
			t.Fatal("the CREATE sent no Txn that asks for its open")
		}
		for _, rd := range reads {
			h.answerRead(rd)
		}
		for _, s := range sent {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.txn, h.sent, h.held = h.sent[0], nil, false
	h.ino = h.txn.Opens
	return h
}

// lands applies the CREATE, and opens whether its owner registers the open, as after runs what comes between that and the
// registration.
func (h *creating) lands(after func()) *meta.Result {
	h.t.Helper()
	r := new(meta.Result)
	if err := h.s.Apply(h.txn.Txn, r); err != nil || r.FailedCheck >= 0 {
		h.t.Fatalf("the CREATE's Txn was answered %+v, %v", r, err)
	}
	after()
	r.Opened = h.attrs()
	return r
}

func (h *creating) attrs() []byte {
	key := h.m.key(nil, h.ino, meta.InodeAttr, nil)
	kvs := h.scanNow(Read{Start: key, End: append(key[:len(key):len(key)], 0), Limit: 1})
	if len(kvs) != 1 {
		h.t.Fatal("the file made has no attributes")
	}
	return append([]byte(nil), kvs[0].Value...)
}

func (h *creating) answered(r *meta.Result) {
	h.m.TxnDone(&h.ctx, h.txn.Token, r, nil, &h.out)
	h.serve()
}

// another applies what another node's t does to the store.
func (h *creating) another(build func(fs *meta.FS, a *meta.Attr) error) {
	h.t.Helper()
	fs := meta.FS{Volume: h.m.cfg.Volume}
	var a meta.Attr
	if err := meta.DecodeAttr(h.attrs(), &a); err != nil {
		h.t.Fatal(err)
	}
	var r meta.Result
	if err := build(&fs, &a); err != nil {
		h.t.Fatal(err)
	} else if err := h.s.Apply(&fs.Txn, &r); err != nil || r.FailedCheck >= 0 {
		h.t.Fatalf("another node's Txn was answered %+v, %v", r, err)
	}
}

// A CREATE whose answer says that its open is registered sends no Read to register it, and its last close deregisters it.
func TestACreateWhoseOpenItsTxnRegisteredTakesOneTrip(t *testing.T) {
	h := newCreating(t, plants{})
	h.answered(h.lands(func() {}))
	fh := h.create1()
	h.wantRegs()
	h.ok(h.mount.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: h.ino, Fh: fh}))
	h.wantRegs(meta.RegRelease)
}

// create1 is the handle the CREATE was answered with.
func (h *creating) create1() uint64 {
	h.t.Helper()
	if n := h.entry(h.unique).NodeID; n != h.ino {
		h.t.Fatalf("the CREATE was answered with inode %d, not %d", n, h.ino)
	}
	return h.m.files[0]
}

// A new owner that asks for the open files while a CREATE is on its way is not told of its file, and the answer may be
// of the owner that failed: the mount registers the open again before it hands out the handle. The planted mount does not
// (neg-create-open-unmarked).
func TestACreateOvertakenByAReclaimRegistersAgain(t *testing.T) {
	for _, p := range []plants{{}, {handOutFirst: true}} {
		h := newCreating(t, p)
		r := h.lands(func() {})
		if got := h.m.Reclaim(nil); len(got) != 0 {
			t.Fatalf("the re-registration names %v", got)
		}
		h.answered(r)
		h.create1()
		if p.handOutFirst {
			h.wantRegs()
		} else {
			h.wantRegs(meta.RegOpen)
		}
	}
}

// Another process of the mount that finds the new file by its name opens it only once the CREATE was answered: its
// close would take the one registration both have. The planted mount lets it (neg-create-open-unheld).
func TestAnOpenOfANewFileWaitsForItsCreate(t *testing.T) {
	for _, p := range []plants{{}, {openUnheld: true}} {
		h := newCreating(t, p)
		r := h.lands(func() {})
		h.ok(h.mount.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("f")}))
		open := h.mount.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: h.ino})
		if got := len(h.regs) != 0; got != p.openUnheld {
			t.Errorf("with %+v, the open was sent beside the CREATE: %v", p, got)
		}
		h.answered(r)
		h.ok(open)
		h.create1()
	}
}

// The mount holds the attributes of the registration, not those its CREATE wrote: another node may have cut the file
// between, and no drain waits for a mount that was not registered then. The planted mount keeps its own
// (neg-create-open-attrs).
func TestACreateTakesTheAttributesItsOpenWasRegisteredWith(t *testing.T) {
	for _, p := range []plants{{}, {createOwnAttrs: true}} {
		h := newCreating(t, p)
		r := h.lands(func() {
			h.another(func(fs *meta.FS, a *meta.Attr) error {
				b := *a
				b.Ctime++
				return fs.Truncate(h.ino, a, &b, nil)
			})
		})
		h.answered(r)
		h.create1()
		var want meta.Attr
		if err := meta.DecodeAttr(r.Opened, &want); err != nil {
			t.Fatal(err)
		}
		if got := h.m.nodes[h.ino].attr; (got != want) != p.createOwnAttrs {
			t.Errorf("with %+v, the mount holds %+v, and the store %+v", p, got, want)
		}
	}
}

// A CREATE that fails after its owner registered the open closes it: the file is unlinked, and its space would stay
// until the session ends. The planted mount leaves it (neg-create-open-failed).
func TestACreateThatFailsClosesTheOpenItsTxnRegistered(t *testing.T) {
	for _, p := range []plants{{}, {failedOpenLeft: true}} {
		h := newCreating(t, p)
		r := h.lands(func() {})
		h.m.Reclaim(nil)
		h.another(func(fs *meta.FS, a *meta.Attr) error {
			return fs.Unlink(meta.RootInode, []byte("f"), h.ino, a, a.Ctime+1)
		})
		h.answered(r)
		h.errno(h.unique, fuseproto.Errno(ESTALE))
		if p.failedOpenLeft {
			h.wantRegs(meta.RegOpen)
		} else {
			h.wantRegs(meta.RegOpen, meta.RegRelease)
		}
		if n := h.m.nodes[h.ino]; n != nil && n.busy != nil {
			t.Error("the file is held after the CREATE ended")
		}
		h.waitsAreOwed()
	}
}
