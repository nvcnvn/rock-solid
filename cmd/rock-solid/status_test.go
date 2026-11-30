package main

import (
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

// Flags come before, between or after a command's arguments.
func TestFlagsInAnyOrder(t *testing.T) {
	for _, args := range [][]string{{"--nodes", "a:1", "pg", "1.0"}, {"pg", "--nodes", "a:1", "1.0"}, {"pg", "1.0", "--nodes", "a:1"}} {
		var c collector
		fs := flag.NewFlagSet("explain", flag.ContinueOnError)
		c.flags(fs)
		if pos, err := parseAnyOrder(fs, args); err != nil || !slices.Equal(pos, []string{"pg", "1.0"}) || c.nodes != "a:1" {
			t.Errorf("%q: %q %v, nodes %q", args, pos, err, c.nodes)
		}
	}
	var c collector
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	c.flags(fs)
	if pos, err := parseAnyOrder(fs, []string{"pg", "--nodes", "a:1", "--", "-x", "-y"}); err != nil || !slices.Equal(pos, []string{"pg", "-x", "-y"}) {
		t.Errorf("-- ends the flags: %q %v", pos, err)
	}
	if code := runStatus([]string{"mounts", "extra"}, io.Discard, io.Discard); code != ops.ExitUsage {
		t.Errorf("status mounts extra exits %d", code)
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

// A failed audit check raises a safety check failed only once the next read, of status --watch or
// the exporter, shows it again from the same runs; a one-shot status confirms none.
func TestStatusConfirmsAnAuditOnTheNextRead(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var addrs []string
	for id := uint32(1); id <= 2; id++ {
		var reads atomic.Int32
		addrs = append(addrs, serve(t, ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: id, Run: 10 + uint64(id), Roles: []string{"control-plane"}},
			Replicas: []ops.Replica{{Group: 7, ID: uint64(id), Term: 3, Leader: uint64(id), Commit: 9, Applied: 9, Lease: true}}, Ctl: &ops.Ctl{}, Leader: &ops.Leader{}}, &reads))
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := collector{cluster: "test", nodes: strings.Join(addrs, ","), kubectl: "none", timeout: time.Second,
		clock: func() time.Time { at = at.Add(time.Millisecond); return at }}
	if st := c.collect(); st.State == ops.SafetyFailed || len(st.Violations) != 0 {
		t.Fatalf("one read: %s %v", st.Name, st.Violations)
	}
	if st := c.collect(); st.State != ops.SafetyFailed || len(st.Violations) != 1 || st.Violations[0].Check != "AtMostOneLeader" {
		t.Fatalf("the next read: %s %v", st.Name, st.Violations)
	}
}

// The exporter serves its last read until it is three intervals old, then nothing, so the
// series go absent rather than repeat an old state.
func TestExporterGoesAbsentWhenStale(t *testing.T) {
	now := time.Unix(1000, 0)
	e := &exporter{c: collector{clock: func() time.Time { return now }}, interval: 15 * time.Second}
	get := func() int {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Code
	}
	if code := get(); code != http.StatusServiceUnavailable {
		t.Fatalf("before a read: %d", code)
	}
	e.last, e.at = &ops.Status{State: ops.Degraded}, now
	now = now.Add(45 * time.Second)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "\nrock_solid_exporter_last_read_age_seconds 45\n") {
		t.Fatalf("three intervals after a read: %d\n%s", w.Code, w.Body)
	}
	now = now.Add(time.Second)
	if code := get(); code != http.StatusServiceUnavailable {
		t.Fatalf("past three intervals: %d", code)
	}
}
