package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A file with no name left is freed at its owner once the node's session is fenced, before the node hears of the
// fence (issue #504):
//   - two processes keep f open, one writes it, and the last name goes;
//   - the owner frees f with the session's opens;
//   - a process calls fsync or close.
//
// Writes acknowledged since the last commit are lost, so each handle open on f is told so once, by EIO. With none
// since, nothing is lost, and the calls succeed.
func TestASyncOfAFreedFileReportsTheWritesLostWithIt(t *testing.T) {
	for name, op := range map[string]fuseproto.Opcode{"fsync": fuseproto.OpFsync, "close": fuseproto.OpFlush} {
		for _, c := range []struct {
			name    string
			commits bool
			want    fuseproto.Errno
		}{{"written since the last commit", false, EIO}, {"committed", true, 0}} {
			t.Run(name+", "+c.name, func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				other := h.open(ino).Fh
				h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
				if c.commits {
					h.ok(h.datasync(ino, fh))
				}
				h.free(ino)
				for _, at := range []uint64{fh, other} {
					h.errno(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: at}), c.want)
					h.errno(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: at}), 0)
				}
			})
		}
	}
}

// A process that ends with writes to such a file and no close to report them leaves the loss for the mount to count.
func TestAReleaseOfAFreedFileCountsTheWritesLostWithIt(t *testing.T) {
	for _, commits := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		if commits {
			h.ok(h.datasync(ino, fh))
		}
		h.free(ino)
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 1}))
		if lost := len(h.m.losses) != 0; lost == commits || h.m.Pending() != 0 {
			t.Errorf("committed before %v: a loss counted %v, %d requests in hand", commits, lost, h.m.Pending())
		}
	}
}

// Each handle of a freed file hears of a loss once, however often the daemon restarts, and of a later loss again. The
// daemon restarts with writes past the size, all of them lost, and with writes inside it, which only the freeing loses. So it is
// for one that keeps its buffers, where the index has no place for the file.
func TestAHandleHearsOnceOfALossThroughRestarts(t *testing.T) {
	const a, b, crash, inside, past, free = "fsync a", "fsync b", "crash", "write inside", "write past", "free"
	for _, c := range []struct {
		name  string
		steps []string
		want  []int32
	}{
		{"told, then a restart", []string{past, free, a, crash, b, a, b}, []int32{5, 5, 0, 0}},
		{"lost in a restart, told, then another", []string{past, crash, free, a, crash, b, a, b}, []int32{5, 5, 0, 0}},
		{"told, then writes and a restart", []string{past, crash, a, inside, crash, free, b, a, b, a}, []int32{5, 5, 5, 0, 0}},
		{"the same, the other handle first", []string{past, crash, b, inside, crash, free, b, a, b, a}, []int32{5, 5, 5, 0, 0}},
		{"told, then writes past the size", []string{past, crash, a, b, past, free, a, b, a, b}, []int32{5, 5, 5, 5, 0, 0}},
		{"told, then two restarts", []string{past, free, a, crash, crash, a, b, a, b}, []int32{5, 0, 5, 0, 0}},
		{"told, then three", []string{past, free, a, crash, crash, crash, a, b, a, b}, []int32{5, 0, 5, 0, 0}},
		{"both told, then a restart and the freeing", []string{past, crash, a, b, crash, free, a, b}, []int32{5, 5, 0, 0}},
		{"both told, then writes and a restart", []string{past, crash, a, b, inside, crash, free, a, b, a, b}, []int32{5, 5, 5, 5, 0, 0}},
		{"writes over those lost", []string{past, crash, inside, free, a, b, a, b}, []int32{5, 5, 0, 0}},
	} {
		for _, kept := range []bool{false, true} {
			h, crashes := newMount(t, Config{}), (*mount).crash
			if kept {
				cfg := keptConfig(t)
				cfg.Kept = newArea(t, 16<<20, 0)
				h, crashes = newMount(t, cfg), func(h *mount) { h.keptSuccessor(true) }
			}
			ino, fa := h.create(meta.RootInode, "f")
			fb := h.open(ino).Fh
			h.ok(h.write(ino, fa, 0, words(1, 0, 4096)))
			h.ok(h.datasync(ino, fa))
			var got []int32
			for _, s := range c.steps {
				switch s {
				case a, b:
					fh := fa
					if s == b {
						fh = fb
					}
					e, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
					got = append(got, e)
				case crash:
					crashes(h)
				case inside:
					h.ok(h.write(ino, fa, 0, words(1, 0, 4096)))
				case past:
					h.ok(h.write(ino, fa, h.attr(ino).Size, words(1, 0, 4096)))
				case free:
					h.free(ino)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s, keeping buffers %t: %v: the fsyncs gave %v, want %v", c.name, kept, c.steps, got, c.want)
			}
		}
	}
}

// A loss both handles were told of is not counted as one nobody heard of when they close, after a restart too.
func TestAToldLossOfAFreedFileIsNotCounted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	other := h.openAs(ino, 1).Fh
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.free(ino)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}), EIO)
	h.crash()
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: other}), EIO)
	for _, at := range []uint64{other, fh} {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: at, Flags: 1}))
	}
	if len(h.m.losses) != 0 || h.m.Pending() != 0 {
		t.Errorf("counted %v, %d requests in hand", h.m.losses, h.m.Pending())
	}
}

// A loss the mount counted as its file's last handle closed, told to nobody, is counted once, though the daemon restarts
// or its session ends before that close's own commit is answered, and though the count was logged before the answer.
func TestALossCountedAtACloseIsCountedOnce(t *testing.T) {
	for name, then := range map[string]func(h *mount){
		"the answer comes": func(*mount) {},
		"a restart":        (*mount).crash,
		"two restarts":     func(h *mount) { h.crash(); h.crash() },
		"a new session":    func(h *mount) { h.m.SetSession(8, &h.out); h.serve() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
			h.crash()
			h.free(ino)
			h.held = true
			h.release(ino, fh)
			h.wantLost(ino)
			then(h)
			h.held = false
			h.settle()
			h.wantLost()
			if h.m.Pending() != 0 {
				t.Errorf("%d requests in hand", h.m.Pending())
			}
		})
	}
}

// A write that comes while each handle is still to hear of all that a crash lost is one more to lose, so the state a successor adopts says so
// before the write is answered.
func TestAWriteBesideAnUntoldLossChangesTheState(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.datasync(ino, fh))
	h.ok(h.write(ino, fh, 4096, words(2, 0, 4096)))
	h.crash()
	heard := func() bool { return slices.Contains(h.m.Unreported(nil), Unreported{ino, Heard}) }
	if !heard() {
		t.Fatal("the state does not say that each handle is to hear of all that is lost")
	}
	h.m.changed = false
	h.ok(h.write(ino, fh, 0, words(3, 0, 4096)))
	if heard() || !h.m.changed {
		t.Errorf("the write is answered; the state says that each handle is to hear of all that can be lost: %t, it is written anew: %t", heard(), h.m.changed)
	}
}

// free deletes ino's attributes, as its owner does once it counts no open of it.
func (h *mount) free(ino uint64) {
	h.t.Helper()
	if r := h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, ino, meta.InodeAttr, nil))}}); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}
