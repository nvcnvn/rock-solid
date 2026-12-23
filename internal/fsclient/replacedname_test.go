package fsclient

import (
	"fmt"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// another is a second node's mount of h's volume.
func (h *mount) another() *mount {
	o := *h
	o.m, o.out, o.replies, o.held = New(Config{Volume: vol, Session: 8, Mount: 2, SlotLimit: 1 << 20}), Output{}, nil, false
	o.m.left, o.m.node(meta.RootInode).attr = meta.SessionLease, rootAttr
	return &o
}

func (h *mount) unlink(name string) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)})
}

func (h *mount) rmdir(name string) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte(name)})
}

// untilTxn answers h's held reads until it holds one Txn.
func (h *mount) untilTxn() {
	h.t.Helper()
	for len(h.sent) == 0 {
		if len(h.reads) == 0 {
			h.t.Fatal("the call sent no Txn")
		}
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
}

// names is the inode name names in the root, 0 for none.
func (h *mount) names(name string) uint64 {
	h.t.Helper()
	k := h.m.key(nil, meta.RootInode, meta.InodeEntry, []byte(name))
	kvs := h.scanNow(Read{Start: k, End: append(k[:len(k):len(k)], 0), Limit: 1})
	if len(kvs) == 0 {
		return 0
	}
	ino, _, err := meta.DecodeEntry(kvs[0].Value)
	if err != nil {
		h.t.Fatal(err)
	}
	return ino
}

// Another node changes a name between an UNLINK's, RMDIR's or RENAME's reads and its Txn. The call goes on
// with what the name holds then, as if it had come after the change, and fails ENOENT only if nothing does.
// Where the kernel looked a directory up and the name holds another by then, it answers ESTALE and changes nothing.
// In every case f, g, n and m are files, d, e and x directories, x with a file in it.
func TestACallOnANameAnotherNodeReplacedGoesOnWithWhatItNamesNow(t *testing.T) {
	const root = meta.RootInode
	unlink := func(h *mount) uint64 { return h.unlink("f") }
	rmdir := func(h *mount) uint64 { return h.rmdir("d") }
	move := func(from, to string) func(h *mount) uint64 {
		return func(h *mount) uint64 { return h.rename(root, from, root, to) }
	}
	moved := func(pairs ...string) func(o *mount) {
		return func(o *mount) {
			for i := 0; i < len(pairs); i += 2 {
				o.ok(o.rename(root, pairs[i], root, pairs[i+1]))
			}
		}
	}
	for _, c := range []struct {
		// on is the name the call is of.
		on, name string
		call     func(h *mount) uint64
		change   func(o *mount)
		errno    fuseproto.Errno
		// left is what each name holds afterwards, by the name that held it before, "" for nothing.
		left map[string]string
	}{
		{"f", "unlink, replaced", unlink, moved("n", "f"), 0, map[string]string{"f": "", "n": ""}},
		{"f", "unlink, replaced twice", unlink, moved("n", "f", "m", "f"), 0, map[string]string{"f": ""}},
		{"f", "unlink, gone", unlink, func(o *mount) { o.ok(o.unlink("f")) }, ENOENT, map[string]string{"f": ""}},
		{"f", "unlink, now a directory", unlink, moved("f", "k", "d", "f"), EISDIR, map[string]string{"f": "d", "k": "f"}},
		{"d", "rmdir, replaced", rmdir, moved("e", "d"), ESTALE, map[string]string{"d": "e", "e": ""}},
		{"d", "rmdir, gone", rmdir, func(o *mount) { o.ok(o.rmdir("d")) }, ENOENT, map[string]string{"d": ""}},
		{"d", "rmdir, now a file", rmdir, moved("d", "k", "f", "d"), ENOTDIR, map[string]string{"d": "f", "k": "d"}},
		{"d", "rmdir, now not empty", rmdir, moved("x", "d"), ESTALE, map[string]string{"d": "x"}},
		{"f", "rename, source replaced", move("f", "g"), moved("n", "f"), 0, map[string]string{"f": "", "g": "n"}},
		{"f", "rename, target replaced", move("f", "g"), moved("n", "g"), 0, map[string]string{"f": "", "g": "f"}},
		{"f", "rename, both replaced", move("f", "g"), moved("n", "f", "m", "g"), 0, map[string]string{"f": "", "g": "n"}},
		{"f", "rename, source gone", move("f", "g"), func(o *mount) { o.ok(o.unlink("f")) }, ENOENT, map[string]string{"f": "", "g": "g"}},
		{"f", "rename, target gone", move("f", "g"), func(o *mount) { o.ok(o.unlink("g")) }, 0, map[string]string{"f": "", "g": "f"}},
		{"f", "rename, source moved onto the target", move("f", "g"), moved("f", "g"), ENOENT, map[string]string{"f": "", "g": "f"}},
		{"f", "rename, new target", move("f", "new"), moved("n", "new"), 0, map[string]string{"f": "", "new": "f"}},
		{"f", "rename, source replaced, no target", move("f", "new"), moved("n", "f"), 0, map[string]string{"f": "", "new": "n"}},
		{"f", "rename, source now a directory", move("f", "g"), moved("f", "k", "d", "f"), ENOTDIR, map[string]string{"f": "d", "g": "g"}},
		{"f", "rename, target now a directory", move("f", "g"), moved("g", "k", "d", "g"), EISDIR, map[string]string{"f": "f", "g": "d"}},
		{"f", "rename, source now the target's other name", move("f", "g"), func(o *mount) {
			o.ok(o.unlink("f"))
			o.entry(o.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: root, OldNodeID: o.names("g"), Name: []byte("f")}))
		}, 0, map[string]string{"f": "g", "g": "g"}},
		{"d", "rename of a directory, source replaced", move("d", "new"), moved("e", "d"), ESTALE, map[string]string{"d": "e", "new": ""}},
		{"d", "rename of a directory, target replaced", move("d", "e"), moved("x", "e"), ESTALE, map[string]string{"d": "d", "e": "x"}},
		{"d", "rename of a directory, source now a file", move("d", "new"), moved("d", "k", "f", "d"), ESTALE, map[string]string{"d": "f", "k": "d", "new": ""}},
		{"d", "rename of a directory, target gone", move("d", "e"), moved("e", "k"), ESTALE, map[string]string{"d": "d", "e": "", "k": "e"}},
		{"d", "rename of a directory, target now a file", move("d", "e"), moved("e", "k", "f", "e"), ENOTDIR, map[string]string{"d": "d", "e": "f"}},
	} {
		for _, looked := range []bool{false, true} {
			name := c.name
			if looked {
				name += ", after a lookup"
			}
			t.Run(name, func(t *testing.T) {
				h := newMount(t, Config{})
				was := map[string]uint64{}
				for _, f := range []string{"f", "g", "n", "m"} {
					was[f], _ = h.create(root, f)
				}
				for _, d := range []string{"d", "e", "x"} {
					was[d] = h.mkdir(root, d)
				}
				h.create(was["x"], "in")
				if looked {
					h.lookup(root, c.on)
				}
				o := h.another()
				h.held = true
				u := c.call(h)
				h.untilTxn()
				h.now += 1000
				o.now = h.now
				c.change(o)
				changed := h.attr(root)
				h.held = false
				for _, s := range h.sent {
					h.answerTxn(s)
				}
				h.serve()
				h.errno(u, c.errno)
				for n, from := range c.left {
					if got := h.names(n); got != was[from] {
						t.Errorf("%s names %#x, want %q's %#x", n, got, from, was[from])
					}
				}
				h.countsHold(was)
				a := h.attr(root)
				if moved := a.Mtime > changed.Mtime && a.Ctime > changed.Ctime; moved != (c.errno == 0 && !strings.HasSuffix(c.name, "other name")) {
					t.Errorf("the root's times %d and %d after %d and %d", a.Mtime, a.Ctime, changed.Mtime, changed.Ctime)
				}
			})
		}
	}
}

// countsHold checks that each file made has a link per name in the root and the root one per directory.
func (h *mount) countsHold(made map[string]uint64) {
	h.t.Helper()
	names, dirs := map[uint64]uint64{}, uint64(0)
	for _, kv := range h.scanNow(Read{Start: h.m.bound(nil, meta.RootInode, meta.InodeEntry), End: h.m.bound(nil, meta.RootInode, meta.InodeEntry+1), Limit: 1000}) {
		ino, mode, err := meta.DecodeEntry(kv.Value)
		if err != nil {
			h.t.Fatal(err)
		}
		if names[ino]++; mode == meta.ModeDir {
			dirs++
			delete(names, ino)
		}
	}
	for f, ino := range made {
		if h.keys(ino, meta.InodeAttr) == 0 {
			continue
		}
		if a := h.attr(ino); a.Mode&meta.ModeType == meta.ModeFile && a.Nlink != names[ino] {
			h.t.Errorf("the file made as %s has %d links and %d names", f, a.Nlink, names[ino])
		}
	}
	if n := h.attr(meta.RootInode).Nlink; n != rootAttr.Nlink+dirs {
		h.t.Errorf("the root has %d links and %d directories", n, dirs)
	}
}

// Another node renames a new file over a name before each Txn of an UNLINK or RENAME of it: each round reads
// the name again and sends one Txn, and the first one no rename precedes does the call.
func TestACallOnANameReplacedAtEveryTryEndsOnceTheReplacingDoes(t *testing.T) {
	const rounds = 100
	for name, call := range map[string]func(h *mount) uint64{
		"unlink": func(h *mount) uint64 { return h.unlink("f") },
		"rename": func(h *mount) uint64 { return h.rename(meta.RootInode, "f", meta.RootInode, "g") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			made := map[string]uint64{}
			made["f"], _ = h.create(meta.RootInode, "f")
			o := h.another()
			h.held = true
			u := call(h)
			for i := range rounds {
				h.untilTxn()
				if len(h.replies) != 1 {
					t.Fatalf("answered after %d renames", i)
				}
				n := fmt.Sprint("n", i)
				made[n], _ = o.create(meta.RootInode, n)
				o.ok(o.rename(meta.RootInode, n, meta.RootInode, "f"))
				s := h.sent
				h.sent = nil
				if len(s) != 1 {
					t.Fatalf("%d Txns in a round", len(s))
				}
				h.answerTxn(s[0])
				h.serve()
			}
			h.untilTxn()
			h.held = false
			h.answerTxn(h.sent[0])
			h.serve()
			h.ok(u)
			want := uint64(0)
			if name == "rename" {
				want = made[fmt.Sprint("n", rounds-1)]
			}
			if f, g := h.names("f"), h.names("g"); f != 0 || g != want {
				t.Fatalf("f names %#x and g %#x, want nothing and %#x", f, g, want)
			}
			h.countsHold(made)
		})
	}
}

// A call sent again as its name was replaced did its work, but the answer is lost, to a change of leader or
// with its daemon. Another node then puts a third file there. The next send of the call answers as the one
// that did the work, and leaves the third file alone.
func TestACallSentAgainAfterItsNameWasReplacedIsDoneOnce(t *testing.T) {
	calls := map[string]fuseproto.Request{
		"unlink": {Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")},
		"rename": {Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("f"), NewDir: meta.RootInode, NewName: []byte("g")},
	}
	for name, r := range calls {
		for _, lost := range []string{"leader", "daemon", "session"} {
			t.Run(name+", "+lost, func(t *testing.T) {
				h := newMount(t, Config{})
				made := map[string]uint64{}
				o := h.another()
				put := func(as string) {
					made[as], _ = o.create(meta.RootInode, as)
				}
				on := string(r.Name)
				put(on)
				put("second")
				put("third")
				h.held = true
				r.Unique = h.send(r)
				h.untilTxn()
				o.ok(o.rename(meta.RootInode, "second", meta.RootInode, on))
				first := h.sent[0]
				h.sent = nil
				h.answerTxn(first)
				h.serve()
				h.untilTxn()
				if res := h.apply(h.sent[0].Txn); res.FailedCheck != -1 {
					t.Fatalf("the second try failed: %+v", res)
				}
				token := h.sent[0].Token
				o.ok(o.rename(meta.RootInode, "third", meta.RootInode, on))
				h.sent, h.held = nil, false
				switch lost {
				case "leader":
					h.m.TxnDone(&h.ctx, token, nil, raft.ErrProposalDropped, &h.out)
					h.serve()
					h.ok(r.Unique)
				case "daemon":
					h.restart()
					h.ok(h.resend(r))
				case "session":
					h.restartLost(r.Unique)
					h.ok(h.resend(r))
				}
				if got := h.names(on); got != made["third"] {
					t.Errorf("%s names %#x, want the third file's %#x", on, got, made["third"])
				}
				if got := h.names("g"); name == "rename" && got != made["second"] {
					t.Errorf("g names %#x, want the second file's %#x", got, made["second"])
				}
				h.countsHold(made)
			})
		}
	}
}

// A daemon dies once its call found the name replaced, before it read it again. Its successor, sent the call
// again, does it on what the name holds.
func TestACallWhoseDaemonDiesAfterItsNameWasReplacedIsDoneByTheSuccessor(t *testing.T) {
	h := newMount(t, Config{})
	made := map[string]uint64{}
	made["f"], _ = h.create(meta.RootInode, "f")
	o := h.another()
	made["n"], _ = o.create(meta.RootInode, "n")
	h.held = true
	u := h.unlink("f")
	h.untilTxn()
	o.ok(o.rename(meta.RootInode, "n", meta.RootInode, "f"))
	h.answerTxn(h.sent[0])
	h.serve()
	h.reads, h.sent, h.held = nil, nil, false
	h.restart()
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: u, NodeID: meta.RootInode, Name: []byte("f")}))
	if got := h.names("f"); got != 0 {
		t.Errorf("f names %#x after its unlink", got)
	}
	h.countsHold(made)
}

// An UNLINK that goes on with another file takes a link off that file's cached count, not the first one's.
func TestAnUnlinkOfAReplacedNameCountsTheLinkOffTheFileItRemoved(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	h.linkAgain(f, "f2")
	n, _ := h.create(meta.RootInode, "n")
	h.linkAgain(n, "n2")
	h.entry(h.lookup(meta.RootInode, "f2"))
	h.entry(h.lookup(meta.RootInode, "n2"))
	o := h.another()
	h.held = true
	u := h.unlink("f")
	h.untilTxn()
	o.ok(o.rename(meta.RootInode, "n", meta.RootInode, "f"))
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	h.ok(u)
	if got := h.m.nodes[n].attr.Nlink; got != 1 {
		t.Errorf("the removed file's cached count is %d, want 1", got)
	}
	if got := h.m.nodes[f].attr.Nlink; got != 2 {
		t.Errorf("the first file's cached count is %d, want the 2 read", got)
	}
	h.countsHold(map[string]uint64{"f": f, "n": n})
}

// f and g are links of one file, so mv f g changes nothing, but another node saves over g, or over f, before the
// Txn: the mv then moves f over the new g, or the new f over g.
func TestARenameOntoAnotherLinkOfTheFileSeesTheNameReplaced(t *testing.T) {
	for _, over := range []string{"g", "f"} {
		t.Run(over, func(t *testing.T) {
			h := newMount(t, Config{})
			f, _ := h.create(meta.RootInode, "f")
			h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: f, Name: []byte("g")}))
			n, _ := h.create(meta.RootInode, "n")
			o := h.another()
			h.held = true
			u := h.rename(meta.RootInode, "f", meta.RootInode, "g")
			h.untilTxn()
			o.ok(o.rename(meta.RootInode, "n", meta.RootInode, over))
			s := h.sent[0]
			h.sent, h.held = nil, false
			h.answerTxn(s)
			h.serve()
			h.ok(u)
			want := map[string]uint64{"g": f, "f": n}[over]
			if h.names("f") != 0 || h.names("g") != want {
				t.Errorf("f names %#x and g %#x, want nothing and %#x", h.names("f"), h.names("g"), want)
			}
			h.countsHold(map[string]uint64{"f": f, "n": n})
		})
	}
}
