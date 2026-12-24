package fsclient

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// lossRun draws calls of two to three processes on one file that is freed under the daemon at some point, with restarts
// between, and says what a handle that could have written a lost write was not told, or was told with nothing lost.
func lossRun(t *testing.T, seed uint64) (steps []string, missed, extra string) {
	rng := rand.New(rand.NewPCG(seed, 1))
	cfg := Config{}
	back := rng.IntN(2) == 0
	if back {
		cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
	}
	h := newMount(t, cfg)
	ino, first := h.create(1, "f")
	type hd struct {
		fh       uint64
		writes   bool
		owed     bool // a loss since it was last told
		late     bool // opened after a loss: may be told of it, once
		flushErr bool // told by a FLUSH alone: its next FSYNC may fail again
	}
	hs := []*hd{{fh: first, writes: true}}
	freed, lost, counted, silent := false, false, 0, 0
	dirty := false // acknowledged writes no commit carried
	collect := func() {
		counted += len(h.m.losses)
		h.m.losses = h.m.losses[:0]
	}
	lose := func() {
		dirty, lost = false, true
		for _, x := range hs {
			x.owed = true
		}
	}
	mtime := func() int64 { return h.attr(ino).Mtime }
	say := func(f string, a ...any) { steps = append(steps, fmt.Sprintf(f, a...)) }
	for i := 0; i < 14 && len(hs) > 0 && missed == "" && extra == ""; i++ {
		k := rng.IntN(len(hs))
		x := hs[k]
		var before int64
		if !freed {
			before = mtime()
		}
		switch r := rng.IntN(20); {
		case r < 5 && x.writes:
			off := uint64(0)
			if r < 2 && !freed {
				off = h.attr(ino).Size
			}
			u := h.write(ino, x.fh, off, words(1, 0, 4096))
			e, _ := h.reply(u)
			say("write %d at %d: %d", k, off, e)
			if e == 0 {
				dirty = true
			}
		case r < 11:
			op, name := fuseproto.OpFsync, "fsync"
			if r >= 9 {
				op, name = fuseproto.OpFlush, "flush"
			}
			refused := back && h.m.node(ino).wb.buf != core.NoBuf && rng.IntN(3) == 0
			if freed && dirty || refused {
				// The commit this call sends finds the file gone, or the devices have no room for its flush.
				lose()
			}
			var e int32
			if refused {
				e, _ = h.reply(h.refused(op, ino, x.fh))
			} else {
				e, _ = h.reply(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: x.fh}))
			}
			say("%s %d, flush refused %v: %d", name, k, refused, e)
			switch {
			case e == 0 && x.owed && !(op == fuseproto.OpFlush && x.late):
				missed = fmt.Sprintf("%s of %d returned 0 over a loss", name, k)
			case e != 0 && !x.owed && !x.late && !(op == fuseproto.OpFsync && x.flushErr):
				extra = fmt.Sprintf("%s of %d failed %d with nothing lost since it was told", name, k, e)
			}
			if e != 0 {
				x.owed, x.flushErr = false, op == fuseproto.OpFlush
				if op == fuseproto.OpFsync {
					x.late = false
				}
			} else if op == fuseproto.OpFsync {
				x.late, x.flushErr = false, false
			}
		case r < 14:
			collect()
			past := unsaved(h.m.node(ino))
			next := h.m.nextFh
			h.crash()
			h.m.nextFh = max(next, h.m.nextFh) // crash gives every successor the same first number.
			say("crash, writes past the size %v", past)
			if past {
				lose()
				dirty = false
			}
		case r < 15 && rng.IntN(3) == 0:
			// A fence: every handle open fails for good, and the file's next opens hear of what was lost.
			lost = lost || unsaved(h.m.node(ino))
			h.m.SetSession(h.m.cfg.Session+1, &h.out)
			h.serve()
			say("fence")
			for i, y := range hs {
				if e, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: y.fh})); e != int32(EIO) {
					missed = fmt.Sprintf("fsync of fenced %d returned %d", i, e)
				}
			}
			if freed {
				return steps, missed, extra
			}
			dirty, lost = false, false
			hs = []*hd{{fh: h.open(ino).Fh, writes: true, late: true}}
		case r < 15 && !freed && len(hs) < 3:
			n := &hd{fh: h.open(ino).Fh, writes: true, late: lost}
			hs = append(hs, n)
			say("open")
		case r < 17 && !freed:
			h.free(ino)
			freed = true
			say("free, uncommitted %v", dirty)
		case r < 19 && i > 5:
			if freed && dirty {
				lose()
			}
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: x.fh, Flags: 2}))
			hs = append(hs[:k:k], hs[k+1:]...)
			say("release %d", k)
			collect()
			if len(hs) == 0 && x.owed {
				silent++
			}
			if h.m.Pending() != 0 {
				missed = "a release hangs"
			}
		}
		if !freed && mtime() != before {
			dirty = false
		}
	}
	collect()
	if missed == "" && silent > counted {
		missed = fmt.Sprintf("the last close took a loss nobody heard of, counted %d", counted)
	}
	return steps, missed, extra
}

func TestReviewEveryLossOfAFreedFileIsToldOnce(t *testing.T) {
	first, n := uint64(1), 300
	if s := os.Getenv("REVIEW_FIRST"); s != "" {
		first, _ = strconv.ParseUint(s, 10, 64)
	}
	if s := os.Getenv("REVIEW_COUNT"); s != "" {
		n, _ = strconv.Atoi(s)
	}
	var miss, twice int
	for s := first; s < first+uint64(n); s++ {
		steps, missed, extra := lossRun(t, s)
		if missed != "" {
			if miss++; miss <= 4 {
				t.Errorf("seed %d: MISSED %s\n  %q", s, missed, steps)
			}
		}
		if extra != "" {
			if twice++; twice <= 4 {
				t.Errorf("seed %d: TWICE %s\n  %q", s, extra, steps)
			}
		}
	}
	t.Logf("%d runs, %d with a loss not told, %d with one told twice", n, miss, twice)
}
