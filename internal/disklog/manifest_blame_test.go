package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The header of the manifest's record rotted past repair, and a free block behind the record fails its reads. The start is refused over the
// record, which no restart mends, and does not send the operator after the free block, which holds nothing of the manifest.
func TestARottedManifestIsNotBlamedOnABadBlockBehindIt(t *testing.T) {
	h, _ := besideLost(t)
	pos := h.log.Manifest()
	at := h.geo.LBA(pos.Segment, pos.Block)
	h.disk.Put(at, make([]byte, core.BlockSize))
	h.failReads(at + 3)
	res := h.recover(disklog.ModeOpen)
	if !errors.Is(res.err, disklog.ErrCorrupt) {
		t.Fatalf("%v; want the manifest's record corrupt", res.err)
	}
}
