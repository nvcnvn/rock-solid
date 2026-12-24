package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A file names the chunks below its size, its hole's too, as a restore keeps what the disks hold
// there, those of its allocation past it but its hole, and those of its purge entry but its hole.
func TestARestoreNamesNoChunkOfAHole(t *testing.T) {
	f := fileChunks{
		attr:  meta.Attr{Size: 3*core.ChunkSize + 1, AllocEnd: 10, HoleLo: 1, HoleHi: 6},
		purge: meta.Purge{Start: 12 * core.ChunkSize, End: 20, HoleLo: 14, HoleHi: 18},
	}
	named := map[uint64]bool{0: true, 1: true, 2: true, 3: true, 6: true, 7: true, 8: true, 9: true, 12: true, 13: true, 18: true, 19: true}
	for i := range uint64(22) {
		if got := f.names(i); got != named[i] {
			t.Errorf("chunk %d named %v, want %v", i, got, named[i])
		}
	}
}

// The leader that takes the restore loses the lead before it answers, and a node is started once the new groups show: the
// command goes on as if answered. A map of the generation it started from is no answer.
func TestARestoreWhoseAnswerIsLostGoesOnOnceTheMapIsReplaced(t *testing.T) {
	for _, taken := range []bool{true, false} {
		generation := uint64(3)
		send := func(_ adminConfig, a *meta.Admin, m *meta.Membership) (meta.AdminAnswer, error) {
			if a.Op == meta.AdminMembership {
				m.Plans = []meta.Group{{ID: 1}, {ID: 2 + generation}}
				return meta.AdminAnswer{}, nil
			}
			if taken {
				generation = 4
			}
			return meta.AdminAnswer{Refused: meta.ErrNodesReport.Error() + ": 1 heard within node_down_after"}, nil
		}
		var out bytes.Buffer
		err := takeRestore(send, metaConfig{}, &meta.Admin{Op: meta.AdminRestore}, 3, time.Now(), &out)
		if (err == nil) != taken {
			t.Errorf("map replaced %v: %v; it said:\n%s", taken, err, out.String())
		}
	}
}
