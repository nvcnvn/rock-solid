package fsclient

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// State in, a file that owes 100 bytes, its lock held, and the session lost; out, what the state written before the entry goes says
// of the file and its locks.
func TestALeftSessionsStateNamesItsLocksAsLeft(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, pattern(100)))
	var locks []Lock
	h.m.cfg.Kept = spy{a, func() { locks = h.m.Locks(nil) }}
	h.m.SetSession(8, &h.out)
	h.serve()
	if !slices.ContainsFunc(locks, func(l Lock) bool { return l.Left }) || slices.ContainsFunc(locks, func(l Lock) bool { return l.Owner != 0 && !l.Left }) {
		t.Errorf("the state names the locks %+v", locks)
	}
}

type spy struct {
	*area
	f func()
}

func (s spy) WriteState() { s.f(); s.area.WriteState() }

// A raise of the allocation commits the size written so far, which ends the claim the entry holds before the next write is sent.
func TestARaiseThatCommitsTheSizeEndsItsClaim(t *testing.T) {
	h, a := keptMount(t, 1<<12, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.m.cfg.WriteBack = 0
	h.ok(h.write(ino, fh, 0, pattern(100)))
	got := a.steps(func() { h.write(ino, fh, core.ChunkSize, pattern(100)) })
	if want := "txn, clear, write [4194304,4194404), entry end 4194404, answer"; !strings.HasSuffix(got, want) {
		t.Errorf("got %s, want it to end %s", got, want)
	}
}
