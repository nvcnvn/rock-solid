package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A client on node 9 sends its session start just before the operator takes node 9 out of service,
// so the session Txn drops the staged start while it commits the out-of-service fact. Once the
// operator brings node 9 back, the client sends the same start request again, as it must while it
// waits for an answer: it must be taken by the session table and start one session, not ignored
// because the host still remembers the dropped send as waiting.
func TestAStartDroppedByOutOfServiceIsTakenAgainWhenTheNodeReturns(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	client := core.NodeID{Node: 9, Loop: 2}
	var m core.Msg
	if err := EncodeSessionStart(r.pool, hostGroup, 5, &m); err != nil {
		t.Fatal(err)
	}
	r.recv(client, m)
	r.admin(1, Admin{Op: AdminOutOfService, Node: 9, Audit: AuditInfo{At: 1, Command: "node out-of-service", Args: "9", Operator: "ops"}})
	r.run(StepInterval * 5)
	r.answers()
	if !slices.Contains(r.h.Control().OutOfServiceNodes(), uint32(9)) {
		t.Fatalf("node 9 is not out of service: %+v", r.h.Control().OutOfServiceNodes())
	}
	r.admin(2, Admin{Op: AdminOutOfService, Node: 9, End: true, Audit: AuditInfo{At: 2, Command: "node out-of-service", Args: "9 --end", Operator: "ops"}})
	r.run(StepInterval * 5)
	r.answers()
	if slices.Contains(r.h.Control().OutOfServiceNodes(), uint32(9)) {
		t.Fatalf("node 9 is still out of service: %+v", r.h.Control().OutOfServiceNodes())
	}
	if started := r.start(client, 5); len(started) != 1 || started[0].Request != 5 {
		t.Fatalf("after node 9 returned, its repeated start started %+v, want one session for request 5", started)
	}
}

// A daemon on a node sends its session start just as the operator puts the node out of service.
// The leader refuses to start a session while the fact holds, and the daemon resends the same
// start request once the operator ends the fact. It must then be answered and start one session,
// not stay stuck behind the host's waiting list for the dropped start.
func TestAStartWaitingThroughOutOfServiceIsAnsweredOnceItEnds(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	client := core.NodeID{Node: 9, Loop: 2}
	var m core.Msg
	if err := EncodeSessionStart(r.pool, hostGroup, 5, &m); err != nil {
		t.Fatal(err)
	}
	r.recv(client, m)
	if err := r.h.Control().OutOfService(r.now, 9, false); err != nil {
		t.Fatal(err)
	}
	r.run(StepInterval * 5)
	if !slices.Contains(r.h.Control().OutOfServiceNodes(), uint32(9)) {
		t.Fatalf("out-of-service fact did not commit: %v", r.h.Control().OutOfServiceNodes())
	}
	if err := r.h.Control().OutOfService(r.now, 9, true); err != nil {
		t.Fatal(err)
	}
	r.run(StepInterval * 5)
	if slices.Contains(r.h.Control().OutOfServiceNodes(), uint32(9)) {
		t.Fatalf("out-of-service fact did not end: %v", r.h.Control().OutOfServiceNodes())
	}
	started := r.start(client, 5)
	if len(started) != 1 || started[0].Node != 9 || started[0].Request != 5 {
		t.Fatalf("the start resent after the out-of-service fact ended started %+v, want one session for node 9 under request 5", started)
	}
}
