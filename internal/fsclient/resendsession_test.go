package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A daemon that keeps running loses its session with an unlink in hand, done and not answered, and
// is then killed: the next daemon, under the session that followed, answers it by its record and
// leaves the file another node put under the name since.
func TestACallInHandAtALiveSessionLossAndThenAKillIsDoneOnce(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	g, _ := h.create(meta.RootInode, "g")
	h.held = true
	r := fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}
	r.Unique = h.send(r)
	h.drainHeld()
	h.held = false
	prev := h.m.cfg.Session
	(&Mount{m: h.m, session: prev + 1}).leaves(prev)
	h.m.SetSession(prev+1, &h.out)
	sent := h.m.firstSent
	h.restart()
	h.m.firstSent = sent
	h.linkAgain(g, "f")
	h.ok(h.resend(r))
	if e := h.entry(h.lookup(meta.RootInode, "f")); e.NodeID != g {
		t.Fatalf("f names %#x, not %#x", e.NodeID, g)
	}
}

// Each Txn of a request resent under a later session is recorded with the session, and the replay key it goes under.
func TestATraceTellsWhoSendsATxnAgain(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	var got [][trace.MaxFields]uint64
	h.m.cfg.Trace = func(r trace.Record) {
		if trace.FileStep(r.Fields[2]) == trace.FileResends {
			got = append(got, r.Fields)
		}
	}
	r := fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}
	h.held = true
	r.Unique = h.send(r)
	h.drainHeld()
	h.held = false
	first, keep := h.m.cfg.Session, h.m.cfg.Trace
	if len(got) != 0 {
		t.Fatalf("a first send was recorded as %v", got)
	}
	h.restartLost(r.Unique)
	h.m.cfg.Trace = keep
	h.ok(h.resend(r))
	want := [trace.MaxFields]uint64{0, h.m.cfg.Session, uint64(trace.FileResends), first, r.Unique}
	if len(got) != 1 || got[0] != want || first == h.m.cfg.Session {
		t.Fatalf("recorded %v, want %v", got, want)
	}
}

// A commit the mount starts itself, as a close or an unlock lets go of the file, has no replay record that would keep
// a second copy from applying. Refused before it could apply, it is sent again under the session it came under, and
// never under a later one: a restored metadata group takes nothing that a session before the restore sent.
func TestTheMountsOwnCommitIsSentAgainUnderItsOwnSessionAlone(t *testing.T) {
	for name, letGo := range map[string]func(h *mount, ino, fh uint64){
		"release": func(h *mount, ino, fh uint64) {
			h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: rdwr})
		},
		"unlock": func(h *mount, ino, fh uint64) {
			h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		},
		"quit": func(h *mount, _, _ uint64) { h.m.quit(h.now, &h.out); h.serve() },
	} {
		for _, ended := range []bool{false, true} {
			h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
			ino, fh := h.create(meta.RootInode, "f")
			if name == "unlock" {
				h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			}
			h.ok(h.write(ino, fh, 0, []byte("abcd")))
			h.held = true
			letGo(h, ino, fh)
			h.landChunks()
			for len(h.sent) == 0 && len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
				h.serve()
			}
			if len(h.sent) != 1 {
				t.Fatalf("%s: %d Txns in hand", name, len(h.sent))
			}
			s := h.sent[0]
			h.sent = nil
			if ended {
				h.m.SetSession(9, &h.out)
				h.serve()
			}
			h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
			h.serve()
			h.finishHeld(false)
			if size, want := h.attr(ino).Size, map[bool]uint64{false: 4, true: 0}[ended]; size != want {
				t.Errorf("%s, its session ended %t: the file has %d bytes, want %d", name, ended, size, want)
			}
		}
	}
}

// Requests of three sessions in flight at once, each answered by its own record.
func TestRequestsOfThreeSessionsInHandAreEachAnsweredByTheirRecord(t *testing.T) {
	h := newMount(t, Config{})
	for _, n := range []string{"a", "b", "c"} {
		h.create(meta.RootInode, n)
	}
	var in []uint64
	h.held = true
	for _, n := range []string{"a", "b", "c"} {
		for _, u := range in {
			h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: u, NodeID: meta.RootInode, Name: []byte{byte('a' + (u-in[0])/2)}})
		}
		h.reads, h.sent = nil, nil
		in = append(in, h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(n)}))
		h.drainHeld()
		h.restartLost(in...)
	}
	h.held = false
	if len(h.m.firstSent) != 3 {
		t.Fatalf("%+v", h.m.firstSent)
	}
	o := h.beside(9)
	for _, n := range []string{"a", "b", "c"} {
		o.create(meta.RootInode, n)
	}
	for i, u := range in {
		h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: u, NodeID: meta.RootInode, Name: []byte{byte('a' + i)}}))
		o.entry(o.lookup(meta.RootInode, string(rune('a'+i))))
	}
}

// A mount that left a session with a lock request waiting, which can last for hours, hands the
// session on to no successor: a lock's Txn has no replay key that would name it.
func TestAWaitingLockRequestKeepsNoLeftSessionListed(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
	if len(h.m.ops) != 1 {
		t.Fatalf("%d requests in hand, want the waiting lock's", len(h.m.ops))
	}
	g := &Mount{m: h.m, session: h.m.cfg.Session + 1}
	g.leaves(h.m.cfg.Session)
	g.forgetSent()
	if len(h.m.firstSent) != 0 {
		t.Fatalf("the mount hands on %+v", h.m.firstSent)
	}
}

// namedCalls holds a call of each kind that changes a name or an xattr.
var namedCalls = map[string]fuseproto.Request{
	"create":  {Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("new"), Mode: 0o644, Flags: oExcl | 1},
	"mkdir":   {Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("new"), Mode: 0o755},
	"symlink": {Opcode: fuseproto.OpSymlink, NodeID: meta.RootInode, Name: []byte("new"), NewName: []byte("x")},
	"mknod":   {Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte("new"), Mode: uint32(meta.ModeFile | 0o644)},
	"link":    {Opcode: fuseproto.OpLink, NodeID: meta.RootInode, Name: []byte("new")},
	"unlink":  {Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")},
	"rmdir":   {Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")},
	"rename":  {Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewDir: meta.RootInode, NewName: []byte("new")},
	"setx":    {Opcode: fuseproto.OpSetxattr, Name: []byte("user.c"), Data: []byte("1"), Size: 1, OpFlags: xattrCreate},
	"rmx":     {Opcode: fuseproto.OpRemovexattr, Name: []byte("user.r")},
}

// The dead daemon's Txn reaches the store only after its successor, under a new session, was
// answered, and after another node changed the name: it is answered by the record, and does nothing.
func TestADeadDaemonsTxnThatLandsAfterItsSuccessorsDoesNothing(t *testing.T) {
	for name, call := range namedCalls {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			f, _ := h.create(meta.RootInode, "f")
			g, _ := h.create(meta.RootInode, "g")
			h.mkdir(meta.RootInode, "d")
			h.ok(h.setxattr(f, "user.r", []byte("1"), 0))
			r := call
			if r.Opcode == fuseproto.OpLink {
				r.OldNodeID = f
			}
			if r.NodeID == 0 {
				r.NodeID = f
			}
			h.held = true
			r.Unique = h.send(r)
			for len(h.sent) == 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
				h.serve()
			}
			late := cloneTxn(h.sent[0].Txn)
			h.reads, h.sent, h.held = nil, nil, false
			h.restartLost(r.Unique)
			h.ok(h.resend(r))
			// Later calls of the new session, whose oldest number is past this one's.
			h.create(meta.RootInode, "later")
			h.create(meta.RootInode, "later2")
			if string(r.Name) == "f" {
				h.linkAgain(g, "f")
			}
			before := h.exported()
			if res := h.apply(&late); !res.Replayed || res.FailedCheck != -1 {
				t.Fatalf("the late Txn answered %+v", res)
			}
			after := h.exported()
			if len(before) != len(after) {
				t.Fatalf("the late Txn left %d keys of %d", len(after), len(before))
			}
			for i := range before {
				if !bytes.Equal(before[i].Key, after[i].Key) || !bytes.Equal(before[i].Value, after[i].Value) {
					t.Fatalf("the late Txn changed %x", before[i].Key)
				}
			}
		})
	}
}

// A create's record is there, but another node removed the file it made, and made another of that
// name: the resent create must neither fail EEXIST nor hand out the other's file as its own.
func TestAResentCreateWhoseFileWasReplacedNeverAnswersTheOther(t *testing.T) {
	for _, name := range []string{"create", "mkdir", "symlink", "mknod"} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/made again %v", name, again), func(t *testing.T) {
				h := newMount(t, Config{})
				g, _ := h.create(meta.RootInode, "g")
				h.mkdir(meta.RootInode, "warm")
				r := namedCalls[name]
				h.held = true
				r.Unique = h.send(r)
				h.drainHeld()
				h.held = false
				h.restartLost(r.Unique)
				o := h.beside(5)
				op := fuseproto.OpUnlink
				if name == "mkdir" {
					op = fuseproto.OpRmdir
				}
				o.ok(o.send(fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: r.Name}))
				if again {
					h.linkAgain(g, "new")
				}
				e, _ := h.reply(h.resend(r))
				if e == 0 {
					if en := h.entry(r.Unique | fuseproto.UniqueResend); en.NodeID == g {
						t.Fatal("it answers another node's file")
					}
				} else if e == int32(EEXIST) {
					t.Fatal("EEXIST")
				}
			})
		}
	}
}
