package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// serve answers GET /facts with f, counting the reads.
func serve(t *testing.T, f ops.Facts, reads *atomic.Int32) string {
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// An audit reads the leader before and after the nodes, an answer's age apart, and exits 4 only
// once a second read shows the failure again; --explain says what a check found.
func TestAuditReadsTheLeaderAroundTheNodes(t *testing.T) {
	leader := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Run: 11, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 7, ID: 1, Term: 2, Leader: 1, Commit: 9, Applied: 9, Lease: true}}, Leader: &ops.Leader{},
		Ctl: &ops.Ctl{Disks: []ops.RecordedDisk{{Disk: 1, Log: 3, Node: 5, Up: true}}, Sessions: ops.SessionTable{Version: 9, Acked: 9}}}
	for _, c := range []struct {
		held              uint64
		code              int
		leaderReads       int32
		says, explainSays string
	}{{9, 0, 3, "9 passed, 0 unknown, 0 failed", "NoFencedWriteApplied: passed"},
		{8, 4, 5, "holds session-table version 8", "NoFencedWriteApplied: failed"}} {
		node := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 5, Run: 55, Roles: []string{"storage"}}, Map: ops.Map{Sessions: c.held}}
		var lr, nr atomic.Int32
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		args := []string{"--nodes", serve(t, leader, &lr) + "," + serve(t, node, &nr), "--kubectl", "none"}
		at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		var out strings.Builder
		col := func() *collector {
			return &collector{clock: func() time.Time { at = at.Add(time.Millisecond); return at }, sleep: func(d time.Duration) { at = at.Add(d) }}
		}
		code := auditOn(col(), args, &out, io.Discard)
		if code != c.code || lr.Load() != c.leaderReads || !strings.Contains(out.String(), c.says) {
			t.Errorf("node holding %d: exit %d, %d leader reads:\n%s", c.held, code, lr.Load(), out.String())
		}
		out.Reset()
		auditOn(col(), append(args, "--explain", "NoFencedWriteApplied"), &out, io.Discard)
		if !strings.HasPrefix(out.String(), c.explainSays) {
			t.Errorf("explain:\n%s", out.String())
		}
	}
	if code := runAudit([]string{"--watch", "--explain", "OneReader"}, io.Discard, io.Discard); code != ops.ExitUsage {
		t.Errorf("--watch with --explain exits %d", code)
	}
}

// audit --from checks saved answers as status and explain read them: it read the cluster's live
// ports instead, so every check said no node answered (opsdocs).
func TestAuditReadsSavedAnswers(t *testing.T) {
	var out strings.Builder
	runAudit([]string{"--from", "testdata/bundle-group2", "--timeout", "1s"}, &out, &out)
	if s := out.String(); strings.Contains(s, "no node answered") || !strings.Contains(s, "2026-12-05 10:41:20") || !strings.Contains(s, "; saved answers: one read of each node") || strings.Contains(s, "--watch") {
		t.Fatalf("audit of a bundle:\n%s", out.String())
	}
}
