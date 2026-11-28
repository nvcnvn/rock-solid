package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

func TestStatusUsageExits64(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"-o", "yaml"}, {"extra"}} {
		if code := runStatus(args, io.Discard, io.Discard); code != ops.ExitUsage {
			t.Errorf("status %v exits %d", args, code)
		}
	}
	if code := runExplain([]string{"pg"}, io.Discard, io.Discard); code != ops.ExitUsage {
		t.Errorf("explain without a name exits %d", code)
	}
}

// A one-shot status that reads the control plane without a leader reads it again after a
// failover's budget, and counts the time between as time without a leader.
func TestStatusRereadsAfterFailover(t *testing.T) {
	b, err := json.Marshal(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Release: 7, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 1, ID: 1, Applied: 9}}, Ctl: &ops.Ctl{}})
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
	c := collector{cluster: "test", nodes: srv.Listener.Addr().String(), kubectl: "/nonexistent", timeout: time.Second,
		clock: func() time.Time { at = at.Add(time.Millisecond); return at },
		sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
	st := c.collectOnce()
	if reads.Load() != 2 || slept != ops.Failover || st.State != ops.Unavailable {
		t.Fatalf("%d reads %v apart give %s: %s", reads.Load(), slept, st.Name, st.Groups[0].Text)
	}
}
