package meta

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A node that restarts while it formats reports no drive under format until each of its drives was read again or let go of:
// a pool asked for in between must still wait for them.
func TestReviewAPoolWaitsForTheDrivesOfANodeThatRestartedInItsFormat(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 4))
	}
	r.run(StepInterval)
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1}); !strings.Contains(no, ErrDrivesFormat.Error()) {
		t.Fatalf("answered %q", no)
	}
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 1))
	}
	no := r.asked(2, Admin{Op: AdminPool, Pool: 1})
	if got, want := r.pgCount(1), chunkstore.PGCountFor(12, 3); no == "" && got != want {
		t.Errorf("the pool was made with %d PGs, want %d for the 12 drives", got, want)
	}
}

// The report that ends the last format records its disk in the same pass, so a pool asked for right behind it, before
// anything is durable, counts it.
func TestReviewAPoolAskedForRightBehindTheLastFormatCountsItsDisk(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 4))
	}
	r.run(StepInterval)
	send := func(from core.NodeID, m core.Msg) {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			r.hs[0].OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: from, Msg: m}, out)
		})
	}
	for n := uint32(2); n <= 4; n++ {
		var m core.Msg
		if err := EncodeNodeReport(r.pool, hostGroup, drives(n, 4, 4), &m); err != nil {
			t.Fatal(err)
		}
		send(core.NodeID{Node: n, Loop: 1}, m)
	}
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 1, &Admin{Op: AdminPool, Pool: 1}, &m); err != nil {
		t.Fatal(err)
	}
	send(operator, m)
	r.drain()
	r.run(10 * StepInterval)
	if got, want := r.pgCount(1), chunkstore.PGCountFor(12, 3); got != want {
		t.Errorf("the pool has %d PGs, want %d; answers %+v", got, want, r.answers())
	}
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1}); no != "" || r.pgCount(1) != chunkstore.PGCountFor(12, 3) {
		t.Errorf("the same command again: %q, %d PGs", no, r.pgCount(1))
	}
}

// An older sender's message of each kind that grew: cut before each appended field it decodes, with that field 0 and the
// ones before it as sent, and cut one field earlier it does not.
func TestReviewAppendedFieldsAreTheOnesTheDecodersAllowMissing(t *testing.T) {
	kinds := map[string]byte{"Disks": KindDisks, "NodeReport": KindNodeReport, "Sessions": KindSessions}
	bodies := map[string][]byte{
		"NodeReport": appendNodeReport(nil, &NodeReport{Node: 2, Release: 1}),
	}
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	if err := EncodeDisks(pool, hostGroup, &Membership{Epoch: 1}, &m); err != nil {
		t.Fatal(err)
	}
	bodies["Disks"], _ = msgBody(pool, KindDisks, &m)
	var s core.Msg
	if err := EncodeSessions(pool, hostGroup, 0, &chunkstore.SessionTable{Version: 1, Next: 1}, &s); err != nil {
		t.Fatal(err)
	}
	bodies["Sessions"], _ = msgBody(pool, KindSessions, &s)
	for name, body := range bodies {
		cuts := 0
		for ; cuts < len(body); cuts++ {
			var old core.Msg
			if err := encodeBody(pool, hostGroup, kinds[name], 0, body[:len(body)-cuts-1], &old); err != nil {
				t.Fatal(err)
			}
			if _, ok := nodeWire[name].recode(pool, &old); !ok {
				break
			}
		}
		if cuts != appendedFields[kinds[name]] {
			t.Errorf("%s: %d one-byte fields at the end may be missing, appendedFields says %d", name, cuts, appendedFields[kinds[name]])
		}
	}
}
