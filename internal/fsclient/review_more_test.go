package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// More races of a call and another node than the author's table: what each answers and leaves.
func TestReview476MoreRaces(t *testing.T) {
	const root = meta.RootInode
	link := func(o *mount, of, name string) {
		o.entry(o.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: root, OldNodeID: o.names(of), Name: []byte(name)}))
	}
	mv := func(o *mount, from, to string) { o.ok(o.rename(root, from, root, to)) }
	for _, c := range []struct {
		name   string
		call   func(h *mount) uint64
		change func(o *mount, d uint64)
		errno  fuseproto.Errno
		left   map[string]string
		links  map[string]uint64
	}{
		{"unlink, f now another link of the same file", func(h *mount) uint64 { return h.unlink("f") },
			func(o *mount, d uint64) { link(o, "f", "f2"); o.ok(o.unlink("f")); mv(o, "f2", "f") }, 0, map[string]string{"f": ""}, nil},
		{"unlink, f gained a link", func(h *mount) uint64 { return h.unlink("f") },
			func(o *mount, d uint64) { link(o, "f", "f2") }, 0, map[string]string{"f": "", "f2": "f"}, map[string]uint64{"f": 1}},
		{"unlink, a link of g over f", func(h *mount) uint64 { return h.unlink("f") },
			func(o *mount, d uint64) { link(o, "g", "g2"); mv(o, "g2", "f") }, 0, map[string]string{"f": "", "g": "g"}, map[string]uint64{"g": 1}},
		{"unlink, f moved to another directory", func(h *mount) uint64 { return h.unlink("f") },
			func(o *mount, d uint64) { o.ok(o.rename(root, "f", d, "f")) }, ENOENT, map[string]string{"f": ""}, map[string]uint64{"f": 1}},
		{"unlink, f moved away and back", func(h *mount) uint64 { return h.unlink("f") },
			func(o *mount, d uint64) { mv(o, "f", "k"); mv(o, "k", "f") }, 0, map[string]string{"f": "", "k": ""}, nil},
		{"rename, f moved to another directory", func(h *mount) uint64 { return h.rename(root, "f", root, "g") },
			func(o *mount, d uint64) { o.ok(o.rename(root, "f", d, "f")) }, ENOENT, map[string]string{"f": "", "g": "g"}, map[string]uint64{"f": 1, "g": 1}},
		{"rename, target now a link of the source", func(h *mount) uint64 { return h.rename(root, "f", root, "g") },
			func(o *mount, d uint64) { link(o, "f", "f2"); mv(o, "f2", "g") }, 0, map[string]string{"f": "f", "g": "f"}, map[string]uint64{"f": 2}},
		{"rename of a directory, target filled", func(h *mount) uint64 { return h.rename(root, "e", root, "d") },
			func(o *mount, d uint64) { o.create(d, "in") }, ENOTEMPTY, map[string]string{"e": "e", "d": "d"}, nil},
		{"rmdir, filled", func(h *mount) uint64 { return h.rmdir("d") },
			func(o *mount, d uint64) { o.create(d, "in") }, ENOTEMPTY, map[string]string{"d": "d"}, nil},
		{"rmdir, removed and made again", func(h *mount) uint64 { return h.rmdir("d") },
			func(o *mount, d uint64) { o.ok(o.rmdir("d")); o.mkdir(root, "d") }, 0, map[string]string{"d": ""}, nil},
		{"rename of a file into a directory that is gone", func(h *mount) uint64 { return h.rename(root, "f", h.names("d"), "f") },
			func(o *mount, d uint64) { o.ok(o.rmdir("d")) }, ENOENT, map[string]string{"f": "f"}, map[string]uint64{"f": 1}},
		{"rename of a directory into one now under it", func(h *mount) uint64 { return h.rename(root, "e", h.names("d"), "e") },
			func(o *mount, d uint64) { o.ok(o.rename(root, "d", o.names("e"), "d")) }, EINVAL, map[string]string{"e": "e", "d": ""}, nil},
		{"rename of d into x, d now x's parent", func(h *mount) uint64 { return h.rename(root, "f", h.names("d"), "f") },
			func(o *mount, d uint64) { mv(o, "f", "k"); mv(o, "e", "f") }, 0, map[string]string{"f": "", "k": "f"}, nil},
	} {
		for _, caseIndex := range []bool{false, true} {
			name := c.name
			if caseIndex {
				name += ", case index"
			}
			t.Run(name, func(t *testing.T) {
				h := newMount(t, Config{CaseIndex: caseIndex})
				was := map[string]uint64{}
				for _, f := range []string{"f", "g"} {
					was[f], _ = h.create(root, f)
				}
				for _, d := range []string{"d", "e"} {
					was[d] = h.mkdir(root, d)
				}
				o := h.another()
				h.held = true
				u := c.call(h)
				h.untilTxn()
				h.now += 1000
				o.now = h.now
				c.change(o, was["d"])
				h.held = false
				s := h.sent
				h.sent = nil
				for _, s := range s {
					h.answerTxn(s)
				}
				h.serve()
				h.errno(u, c.errno)
				for n, from := range c.left {
					if got := h.names(n); got != was[from] {
						t.Errorf("%s names %#x, want %q's %#x", n, got, from, was[from])
					}
				}
				for f, n := range c.links {
					if got := h.attr(was[f]).Nlink; got != n {
						t.Errorf("%s has %d links, want %d", f, got, n)
					}
				}
			})
		}
	}
}

// With a case index, another node saves F over f, or f again, during a case-only mv f F and an rm of f.
func TestReview476CaseIndexNamesReplaced(t *testing.T) {
	const root = meta.RootInode
	folds := func(h *mount) (n int) {
		return len(h.scanNow(Read{Start: h.m.bound(nil, root, meta.InodeEntry), End: h.m.bound(nil, root, meta.InodeEntry+1), Limit: 100}))
	}
	for name, call := range map[string]func(h *mount) uint64{
		"rename": func(h *mount) uint64 { return h.rename(root, "f", root, "F") },
		"unlink": func(h *mount) uint64 { return h.unlink("f") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{CaseIndex: true})
			h.create(root, "f")
			n, _ := h.create(root, "n")
			o := h.another()
			h.held = true
			u := call(h)
			h.untilTxn()
			o.ok(o.rename(root, "n", root, "f"))
			h.held = false
			s := h.sent
			h.sent = nil
			h.answerTxn(s[0])
			h.serve()
			h.ok(u)
			if name == "rename" && (h.names("F") != n || h.names("f") != 0) || name == "unlink" && folds(h) != 0 {
				t.Errorf("f %#x, F %#x, %d entries", h.names("f"), h.names("F"), folds(h))
			}
			// The folded key goes with the name, so any spelling can be made again.
			if name == "unlink" {
				h.create(root, "F")
			}
		})
	}
}
