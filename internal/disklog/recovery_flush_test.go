package disklog_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func TestRecoverFlushesBeforeReportingRecovered(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(3)
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 2, 4))
	h.step(0)
	res := h.reopen()
	if res.durable != 4 || h.disk.Unflushed() != 0 {
		t.Fatalf("restart without a crash recovered LSN %d with %d blocks unflushed", res.durable, h.disk.Unflushed())
	}
	if last := res.trace[len(res.trace)-1]; !strings.HasPrefix(last, "fsync ") {
		t.Fatalf("recovery ended with %q, want a flush", last)
	}
	h.crashLanding()
	h.wantLSNs(h.reopen(), lsnRange(1, 4))
}

func TestRecoveryFailsOnAFailedWriteOrFlush(t *testing.T) {
	flushes := 0
	cases := []struct {
		name  string
		setup func(h *harness)
		fail  func(a core.Action) bool
		says  string
	}{
		{"superblock repair", func(h *harness) { h.disk.FlipBit(63, 17, 1) }, func(a core.Action) bool {
			return a.Kind == core.ActDiskWrite && a.LBA == 63
		}, ""},
		{"erase", func(h *harness) {
			h.submit(disklog.Hot, h.chunkWrite(9, 0, 2, 9))
			h.step(0)
			h.crashLanding(68)
		}, func(a core.Action) bool { return a.Kind == core.ActDiskWrite && a.LBA == 68 }, ""},
		{"first flush", func(*harness) {}, func(a core.Action) bool { return a.Kind == core.ActDiskFsync }, "recovery's opening flush"},
		{"final flush", func(*harness) {}, func(a core.Action) bool {
			if a.Kind != core.ActDiskFsync {
				return false
			}
			flushes++
			return flushes == 2
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(1)
			c.setup(h)
			h.failWhen = func(a core.Action) core.DiskError {
				if c.fail(a) {
					return core.DiskIO
				}
				return core.DiskOK
			}
			if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, core.DiskIO) || !strings.Contains(res.err.Error(), c.says) {
				t.Fatalf("recovery: %v, want Disk(Io) naming %q", res.err, c.says)
			}
		})
	}
}
