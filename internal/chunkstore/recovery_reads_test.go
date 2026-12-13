package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// RecoveryReads counts a lead's network reads out to each source with the oldest's send time,
// leaving out reads of its own store and other PGs' or intervals' reads.
func TestRecoveryReadsGroupBySourceWithTheOldest(t *testing.T) {
	pg := core.PGID{Pool: 1}
	r := &Replica{recs: []recovery{
		{pg: pg, interval: 2, from: 1, rid: 5, sent: lease.Time{Boot: 300}},
		{pg: pg, interval: 2, from: 1, rid: 6, sent: lease.Time{Boot: 100}},
		{pg: pg, interval: 2, from: 3, rid: 7, sent: lease.Time{Boot: 200}},
		{pg: pg, interval: 2, from: 9, read: 4},
		{pg: pg, interval: 1, from: 1, rid: 8, sent: lease.Time{Boot: 50}},
		{pg: core.PGID{Pool: 1, Index: 1}, interval: 2, from: 1, rid: 9, sent: lease.Time{Boot: 10}},
	}}
	want := []SourceReads{{Disk: 1, Reads: 2, Oldest: lease.Time{Boot: 100}}, {Disk: 3, Reads: 1, Oldest: lease.Time{Boot: 200}}}
	if got := r.RecoveryReads(pg, 2, nil); !slices.Equal(got, want) {
		t.Fatalf("recovery reads %+v, want %+v", got, want)
	}
}
