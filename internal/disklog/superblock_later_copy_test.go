package disklog_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The superblock's copy as a later release would write it, version and checksum good, beside a block 0 of this version.
func TestALaterSuperblockCopyIsNotOverwritten(t *testing.T) {
	h := rotLog(t)
	h.crashLanding()
	lba := h.geo.SuperblockCopyLBA()
	h.versionThree(lba)
	b := h.read(lba, 1)
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrBadVersion) || !bytes.Equal(h.read(lba, 1), b) {
		t.Fatalf("recovery: %v; want ErrBadVersion and the copy as it was", res.err)
	}
}
