package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A block whose record header rotted only in its padding past a first sector that holds the whole
// header is intact, and recovery, the cleaner and a manifest load read that header as usual
// (DecodeHeader); a read of the block must too, or a store with no member to repair from fails it.
func TestAReadOfABlockWhoseHeaderRottedInItsPaddingAnswersIt(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HeaderCache = 0
	h := newHarness(t, cfg)
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 0x11), 0))
	e, ok := h.s.Index().Lookup(testPool, chunkC, 0)
	if !ok || e.Header == 0 {
		t.Fatal("block 0 not stored")
	}
	h.disk.FlipBit(e.Header, 600, 0x10)
	id := h.read(chunkC, 0, core.BlockSize)
	h.settle()
	if rp := h.reply(id); rp.Err != nil || !bytes.Equal(h.ctx.Pool.Bytes(rp.Buf)[:core.BlockSize], fill(core.BlockSize, 0x11)) {
		t.Fatalf("a read of an intact block whose header's padding rotted: %v", rp.Err)
	}
}
