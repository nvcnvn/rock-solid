package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A read's line names the slot of the request it answers, or the group a reclaim re-registers in:
// it said "group 0" for every request's read, which read as metadata group 0 (#106).
func TestADumpedReadNamesItsSlotOrItsReclaimGroup(t *testing.T) {
	g := &Mount{m: &Machine{waits: map[uint64]wait{5: {slot: 2}}}}
	if got, want := string(g.appendRead(nil, &sentRead{token: 5, rd: meta.Read{Start: []byte("k")}})), "token 5 slot 2 start \"k\"\n"; got != want {
		t.Fatalf("a request's read dumps as %q, want %q", got, want)
	}
	if got, want := string(g.appendRead(nil, &sentRead{group: 3, rd: meta.Read{Reg: meta.RegReopen, Session: 4, Term: 1}})), "token 0 reclaim group 3 reg reopen session 4 term 1 start \"\"\n"; got != want {
		t.Fatalf("a reclaim's read dumps as %q, want %q", got, want)
	}
}
