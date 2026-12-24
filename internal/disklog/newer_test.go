package disklog_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// putWhole puts lba's header block back with byte at set to v and its checksum and parity made good, as a later release writes one.
func putWhole(h *harness, lba core.LBA, at int, v byte) {
	b := slices.Clone(h.read(lba, 1))
	b[at] = v
	if string(b[:8]) == "RSOLIDSG" {
		disklog.FixSegmentCRC(b)
	} else {
		disklog.FixRecordCRC(b)
	}
	h.disk.Put(lba, b)
}

// An older release that meets a whole header of a later one, a record of a kind, flag or version it does not know or a
// segment of such a version, refuses the disk and changes nothing on it, where a rotted header is a lost record and a
// torn one is erased: the later release then opens the log with every record it acknowledged.
func TestRecoveryRefusesWhatALaterReleaseWrote(t *testing.T) {
	const last = core.LBA(21)
	for _, c := range []struct {
		name string
		at   int
		v    byte
		// lba is where the header is, once put wrote what the case needs past the log's five records.
		lba func(h *harness) core.LBA
		n   uint64
		// rot damages another header of the segment at seg, which leaves the later release's to a search.
		rot func(h *harness, seg core.LBA)
	}{
		{"the last record's kind", 60, 200, func(*harness) core.LBA { return last }, 5, nil},
		{"an earlier record's kind", 60, 200, func(*harness) core.LBA { return last - 4 }, 5, nil},
		{"a write's flag", 60 + 33, 0x80, func(*harness) core.LBA { return last }, 5, nil},
		{"a record's version", 4, 3, func(*harness) core.LBA { return last }, 5, nil},
		{"a blob's kind", 61, 200, func(h *harness) core.LBA {
			h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 1, 100, 1))
			evs := h.eventsOf(disklog.Durable)
			return evs[len(evs)-1].LBA
		}, 6, nil},
		{"a segment's version", 8, 3, func(h *harness) core.LBA {
			return last / core.LBA(h.geo.SegmentBlocks) * core.LBA(h.geo.SegmentBlocks)
		}, 5, nil},
		{"the only record behind a rotted one", 60, 200, func(*harness) core.LBA { return last }, 5, func(h *harness, _ core.LBA) {
			disklogtest.RotHeader(h.disk, last-4, 20, 1)
		}},
		{"a record of a segment whose header rotted", 60, 200, func(*harness) core.LBA { return last }, 5, func(h *harness, seg core.LBA) {
			disklogtest.RotHeader(h.disk, seg, 20, 1)
		}},
		{"the first record of a segment whose header is gone", 60, 200, func(h *harness) core.LBA {
			return last/core.LBA(h.geo.SegmentBlocks)*core.LBA(h.geo.SegmentBlocks) + 1
		}, 5, func(h *harness, seg core.LBA) {
			h.disk.Put(seg, make([]byte, core.BlockSize))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := rotLog(t)
			lba := c.lba(h)
			h.crashLanding()
			own := slices.Clone(h.read(0, h.disk.Blocks()))
			putWhole(h, lba, c.at, c.v)
			if c.rot != nil {
				c.rot(h, last/core.LBA(h.geo.SegmentBlocks)*core.LBA(h.geo.SegmentBlocks))
			}
			before := slices.Clone(h.read(0, h.disk.Blocks()))
			res := h.recover(disklog.ModeOpen)
			if !errors.Is(res.err, disklog.ErrBadVersion) {
				t.Fatalf("recovery %v, durable %d, lost %d; want ErrBadVersion", res.err, res.durable, res.lost)
			}
			if slices.ContainsFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "write ") }) || !bytes.Equal(h.read(0, h.disk.Blocks()), before) {
				t.Fatalf("a refused recovery changed the disk: %q", res.trace)
			}
			h.disk.Put(0, own)
			if res = h.recover(disklog.ModeOpen); res.err != nil || res.lost != 0 {
				t.Fatalf("the release that wrote it: %v, lost %d", res.err, res.lost)
			}
			h.wantLSNs(res, lsnRange(1, c.n))
		})
	}
}
