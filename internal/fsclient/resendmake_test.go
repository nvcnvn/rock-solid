package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// stepHeld answers the oldest Read the machine waits for, or applies its oldest Txn and, a step later, answers it,
// so that a daemon can die between the two. It reports whether there was anything to do.
func (h *mount) stepHeld(applied *[]meta.Result) bool {
	switch {
	case len(h.reads) > 0:
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
	case len(h.sent) == 0:
		return false
	case len(*applied) == 0:
		*applied = append(*applied, h.apply(h.sent[0].Txn))
	default:
		s, r := h.sent[0], (*applied)[0]
		h.sent, *applied = h.sent[1:], nil
		h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	}
	h.serve()
	return true
}

// A daemon dies at each step of a call that makes a name in a directory below the root, another such call beside it
// in the same directory. Its successor, which knows nothing of the directory, answers both as done, under the dead
// one's session or a new one, and each name is there once, as the reply says, a symlink with its whole target.
func TestACallThatMakesANameSucceedsWhateverStepItsDaemonDiesAt(t *testing.T) {
	target := bytes.Repeat([]byte("xxxxxxxxx/"), SymlinkMax/10)
	calls := map[string]fuseproto.Request{
		"create":  {Opcode: fuseproto.OpCreate, Mode: uint32(meta.ModeFile | 0o644), Flags: oExcl | 2},
		"mkdir":   {Opcode: fuseproto.OpMkdir, Mode: 0o755},
		"symlink": {Opcode: fuseproto.OpSymlink, NewName: target},
		"mknod":   {Opcode: fuseproto.OpMknod, Mode: uint32(meta.ModeFile | 0o644)},
		"link":    {Opcode: fuseproto.OpLink},
	}
	for name, call := range calls {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/session lost %v", name, lost), func(t *testing.T) {
				steps := 0
				for more := true; more; steps++ {
					h := newMount(t, Config{})
					f, _ := h.create(meta.RootInode, "f")
					d := h.mkdir(h.mkdir(meta.RootInode, "up"), "d")
					h.restart()
					h.held = true
					reqs := []fuseproto.Request{call, {Opcode: fuseproto.OpSymlink, Name: []byte("beside"), NewName: []byte("y")}}
					reqs[0].Name = []byte("new")
					if name == "link" {
						reqs[0].OldNodeID = f
					}
					for i := range reqs {
						reqs[i].NodeID = d
						reqs[i].Unique = h.send(reqs[i])
					}
					var applied []meta.Result
					before := len(h.replies)
					for range steps {
						before = len(h.replies)
						if more = h.stepHeld(&applied); !more {
							break
						}
					}
					// The last step's reply dies with the daemon; the kernel sends no call again that it saw answered.
					h.replies = h.replies[:before]
					open := slices.DeleteFunc(slices.Clone(reqs), func(r fuseproto.Request) bool { return h.replied(r.Unique) })
					h.reads, h.sent, h.held = nil, nil, false
					if lost {
						var uniques []uint64
						for _, r := range open {
							uniques = append(uniques, r.Unique)
						}
						h.restartLost(uniques...)
					} else {
						h.restart()
					}
					for _, r := range open {
						h.resend(r)
					}
					for _, r := range reqs {
						u := r.Unique
						if !h.replied(u) {
							u |= fuseproto.UniqueResend
						}
						errno, _ := h.reply(u)
						if errno != 0 {
							t.Fatalf("the daemon died after %d steps: %v of %q failed with errno %d", steps, r.Opcode, r.Name, errno)
						}
						made := h.entry(u).NodeID
						if e := h.entry(h.lookup(d, string(r.Name))); e.NodeID != made {
							t.Fatalf("the daemon died after %d steps: %q names %#x, its call answered %#x", steps, r.Name, e.NodeID, made)
						}
						if r.Opcode == fuseproto.OpSymlink {
							if got := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReadlink, NodeID: made})); !bytes.Equal(got, r.NewName) {
								t.Fatalf("the daemon died after %d steps: %q leads to %d bytes, want %d", steps, r.Name, len(got), len(r.NewName))
							}
						}
						if want := map[bool]uint64{true: 2, false: 1}[r.Opcode == fuseproto.OpLink || r.Opcode == fuseproto.OpMkdir]; h.attr(made).Nlink != want {
							t.Fatalf("the daemon died after %d steps: %q has %d links, want %d", steps, r.Name, h.attr(made).Nlink, want)
						}
					}
				}
				if steps < 6 {
					t.Fatalf("the daemon died at %d steps, too few to have met the reads, the Txn and its answer", steps)
				}
			})
		}
	}
}
