package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An interrupt, as SIGKILL sends one, of an rm or mv whose name another node replaces at every try ends it with
// EINTR once a try's check failed, with nothing done; a try that finds the name as read does the call.
func TestAnInterruptedCallOnANameEndsOnceItsTryFails(t *testing.T) {
	const root = meta.RootInode
	for name, call := range map[string]func(h *mount) uint64{
		"unlink": func(h *mount) uint64 { return h.unlink("f") },
		"rename": func(h *mount) uint64 { return h.rename(root, "f", root, "g") },
	} {
		for _, replaced := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, replaced %t", name, replaced), func(t *testing.T) {
				h := newMount(t, Config{})
				h.create(root, "f")
				n, _ := h.create(root, "n")
				o := h.another()
				h.held = true
				u := call(h)
				h.untilTxn()
				if replaced {
					o.ok(o.rename(root, "n", root, "f"))
				}
				h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
				if h.replied(u) {
					t.Fatal("answered while its Txn may still apply")
				}
				s := h.sent[0]
				h.sent, h.held = nil, false
				h.answerTxn(s)
				h.serve()
				if !replaced {
					h.ok(u)
					return
				}
				h.errno(u, EINTR)
				if h.names("f") != n || h.names("g") != 0 {
					t.Errorf("f names %#x and g %#x after a call that answered EINTR", h.names("f"), h.names("g"))
				}
			})
		}
	}
}

// In a sticky directory another node puts a file of uid owner at the name, or at the target, of a call of uid
// 1000, whose own file the kernel checked: the call answers ESTALE, on which the kernel checks the new one, unless
// the caller may take that file whoever owned the first.
func TestACallInAStickyDirectoryTakesNoFileTheKernelDidNotCheck(t *testing.T) {
	const root, caller, other = meta.RootInode, 1000, 1001
	for _, c := range []struct {
		name          string
		uid, dir, own uint64
		sticky        bool
		errno         fuseproto.Errno
	}{
		{"another's file", caller, 0, other, true, ESTALE},
		{"the caller's own file", caller, 0, caller, true, 0},
		{"the caller's directory", caller, caller, other, true, 0},
		{"root", 0, caller, other, true, 0},
		{"no sticky bit", caller, 0, other, false, 0},
	} {
		for _, call := range []string{"unlink", "rename from", "rename over"} {
			t.Run(c.name+", "+call, func(t *testing.T) {
				h := newMount(t, Config{})
				d := h.mkdir(root, "tmp")
				a := h.attr(d)
				if a.UID = c.dir; c.sticky {
					a.Mode |= modeSticky
				}
				h.setAttr(d, a)
				h.lookup(root, "tmp")
				mine, _ := h.create(d, "f")
				theirs, _ := h.create(d, "n")
				h.create(d, "own")
				for ino, uid := range map[uint64]uint64{mine: c.uid, theirs: c.own, h.entry(h.lookup(d, "own")).NodeID: c.uid} {
					a := h.attr(ino)
					a.UID = uid
					h.setAttr(ino, a)
				}
				r := fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: d, Name: []byte("f"), UID: uint32(c.uid)}
				switch call {
				case "rename from":
					r.Opcode, r.NewDir, r.NewName = fuseproto.OpRename, d, []byte("g")
				case "rename over":
					r.Opcode, r.Name, r.NewDir, r.NewName = fuseproto.OpRename, []byte("own"), d, []byte("f")
				}
				o := h.another()
				h.held = true
				u := h.send(r)
				h.untilTxn()
				o.ok(o.rename(d, "n", d, "f"))
				s := h.sent[0]
				h.sent, h.held = nil, false
				h.answerTxn(s)
				h.serve()
				h.errno(u, c.errno)
			})
		}
	}
}
