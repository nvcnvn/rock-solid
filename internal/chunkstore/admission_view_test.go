package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A slowed store's admission view names the writes its bucket holds back, at no rate yet, then the
// blocks the cleaner freed in the open window and, once that window closes, the rate it measured,
// then the net blocks a window that spent more than it freed carries, and no charge with admission
// off or the cleaner idle, each read leaving the bucket as it was.
func TestAdmissionViewNamesHeldWritesAndTheWindow(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 2)
	h.write(chunk(3), 0, fill(2*core.BlockSize, 'a'), 0)
	h.write(chunk(4), 0, fill(core.BlockSize, 'b'), 0)
	h.settle()
	view := func() AdmitView {
		before := h.s.adm.bucket
		v, ok := h.s.Admission()
		if !ok || h.s.adm.bucket != before {
			t.Fatalf("view %v; the bucket %+v, before the view %+v", ok, h.s.adm.bucket, before)
		}
		return v
	}
	if v := view(); !v.Charging || !v.Measured || v.Held != 2 || v.PerSec != 0 || v.Tokens > 0 || v.Share >= 1 || v.WindowAt != h.s.adm.windowAt {
		t.Fatalf("holding two writes at no rate: %+v", v)
	}
	h.runClean(0)
	h.settle()
	if v := view(); v.Freed == 0 || v.Freed%uint64(h.s.sb.SegmentBlocks) != 0 {
		t.Fatalf("the cleaner freed a victim in the open window: %+v", v)
	}
	h.advance(h.s.adm.windowAt + second - h.ctx.Now)
	if v := view(); v.PerSec == 0 || v.WindowAt != h.ctx.Now || v.Freed != 0 || v.Spent != 0 {
		t.Fatalf("the window that freed a victim closed at %d: %+v", h.ctx.Now, v)
	}
	h.s.adm.spent -= 3
	if v := view(); v.Spent != 3 || v.Carry != 0 {
		t.Fatalf("the open window spent 3 blocks: %+v", v)
	}
	h.advance(h.s.adm.windowAt + second - h.ctx.Now)
	if v := view(); v.Carry != -3 || !v.Charging {
		t.Fatalf("the window that spent 3 blocks and freed none closed: %+v", v)
	}
	h.s.plant.noAdmission = true
	if v := view(); v.Charging {
		t.Fatalf("with admission off: %+v", v)
	}
	h.s.plant.noAdmission = false
	h.s.cl.passes = nil
	h.s.rest()
	if v := view(); v.Charging {
		t.Fatalf("with the cleaner idle: %+v", v)
	}
}
