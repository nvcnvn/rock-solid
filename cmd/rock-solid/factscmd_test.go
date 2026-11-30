package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// facts <node> prints the node's answer byte for byte, a field this release lacks included, and
// facts --diff reads a node holding an older table again after two heartbeats and reports it act.
func TestFactsCommand(t *testing.T) {
	ctl := &ops.Ctl{Table: ops.Table{Epoch: 7}, Disks: []ops.RecordedDisk{{Disk: 1, Log: 101, Node: 1, Up: true}}}
	voter, err := json.Marshal(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: 1, Lease: true}}, Ctl: ctl, Leader: &ops.Leader{Disks: []ops.LeaderDisk{{Disk: 1, Mark: "up"}}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(append(voter[:len(voter)-1], []byte(`,"later_field":1}`)...))
	}))
	defer srv.Close()
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Roles: []string{"storage"}}, Map: ops.Map{Epoch: 6, ReportsTo: 10}})
	}))
	defer storage.Close()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	nodes := srv.Listener.Addr().String() + "," + storage.Listener.Addr().String()
	var out bytes.Buffer
	if code := runFacts([]string{"node-10", "--nodes", nodes, "--kubectl", "/nonexistent"}, &out, io.Discard); code != 0 || !bytes.Contains(out.Bytes(), []byte(`"later_field":1`)) {
		t.Fatalf("facts node-10 exits %d: %s", code, out.Bytes())
	}
	if code := runFacts([]string{"--nodes", nodes, "--kubectl", "/nonexistent", "node-1"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("facts with its node after the flags exits %d", code)
	}
	at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
	c := collector{cluster: "test", nodes: nodes, kubectl: "/nonexistent", timeout: time.Second,
		clock: func() time.Time { return at },
		sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
	df := c.diff(nil)
	if slept != ops.ReadAgain || len(df.Rows) != 1 || df.Rows[0].Kind != "old-table" || df.Rows[0].Class != ops.Act {
		t.Fatalf("after %v: %+v", slept, df.Rows)
	}
	in, err := json.Marshal(ops.Inspect{Schema: ops.InspectV1, Disk: ops.InspectDisk{Log: 101}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "inspect.json")
	if err := os.WriteFile(path, in, 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := runFacts([]string{"--add", path, "-o", "json", "--nodes", srv.Listener.Addr().String(), "--kubectl", "/nonexistent"}, &out, io.Discard); code != 0 {
		t.Fatalf("facts --add exits %d: %s", code, out.Bytes())
	}
	var doc ops.Diff
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Schema != ops.DiffV1 || len(doc.Inspected) != 1 || doc.Inspected[0].Disk != 1 {
		t.Fatalf("facts --add -o json: %v %s", err, out.Bytes())
	}
	for kubectl, want := range map[string]string{"none": "\nnot on Kubernetes\n", "/nonexistent": "\nno Kubernetes read (kubectl: "} {
		out.Reset()
		runFacts([]string{"--diff", "--nodes", srv.Listener.Addr().String(), "--kubectl", kubectl}, &out, io.Discard)
		if !bytes.Contains(out.Bytes(), []byte(want)) || bytes.Contains(out.Bytes(), []byte("UNKNOWN  Kubernetes")) {
			t.Errorf("facts --diff --kubectl %s:\n%s", kubectl, out.Bytes())
		}
	}
	for _, args := range [][]string{{}, {"--bogus"}, {"--diff", "-o", "yaml"}, {"node-1", "--diff"}, {"--diff", "extra"}, {"node-1", "--watch"}} {
		if code := runFacts(args, io.Discard, io.Discard); code != ops.ExitUsage {
			t.Errorf("facts %v exits %d", args, code)
		}
	}
}

// A never row read once, beside a row that takes a second read, takes a third, which confirms it.
func TestFactsDiffConfirmsANever(t *testing.T) {
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var fenced uint64
		if reads.Add(1) > 1 {
			fenced = 4
		}
		ctl := &ops.Ctl{Table: ops.Table{Epoch: 7}, Sessions: ops.SessionTable{Version: 4, Sessions: []ops.SessionEntry{{ID: 8, Node: 1, Fenced: fenced}}}}
		_ = json.NewEncoder(w).Encode(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Roles: []string{"control-plane"}},
			Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: 1, Lease: true}}, Ctl: ctl, Leader: &ops.Leader{}})
	}))
	defer srv.Close()
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Roles: []string{"storage"}},
			Map: ops.Map{Epoch: 6, Sessions: 4, ReportsTo: 10}, Session: ops.Session{ID: 8, LeaseLeftUs: 3_000_000}})
	}))
	defer storage.Close()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
	c := collector{cluster: "test", nodes: srv.Listener.Addr().String() + "," + storage.Listener.Addr().String(), kubectl: "/nonexistent", timeout: time.Second,
		clock: func() time.Time { return at },
		sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
	df := c.diff(nil)
	if i := slices.IndexFunc(df.Rows, func(r ops.Row) bool { return r.Kind == "fenced-session-lease-running" }); slept != 2*ops.ReadAgain || i < 0 || df.Rows[i].Class != ops.Never {
		t.Fatalf("after %v: %+v", slept, df.Rows)
	}
}

// A one-shot read without a leader reads again a failover later, as status does, and only a
// control plane still without one then is act.
func TestFactsDiffWaitsOutAnElection(t *testing.T) {
	for _, elected := range []bool{true, false} {
		var reads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			lead := elected && reads.Add(1) > 1
			f := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Roles: []string{"control-plane"}},
				Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: map[bool]uint64{true: 1}[lead], Lease: lead}}, Ctl: &ops.Ctl{Table: ops.Table{Epoch: 7}}}
			if lead {
				f.Leader = &ops.Leader{}
			}
			_ = json.NewEncoder(w).Encode(f)
		}))
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
		c := collector{cluster: "test", nodes: srv.Listener.Addr().String(), kubectl: "none", timeout: time.Second,
			clock: func() time.Time { return at },
			sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
		df := c.diff(nil)
		srv.Close()
		if slept != ops.Failover+ops.AnswerAge || df.Shown() == elected {
			t.Fatalf("elected %v: after %v: %+v", elected, slept, df.Rows)
		}
	}
}

// Under --watch a row whose node stopped answering reads as no longer read, not as resolved.
func TestRowChanges(t *testing.T) {
	was := &ops.Diff{Rows: []ops.Row{{Kind: "old-table", Class: ops.Settling, Node: 2, Subject: "node-2", Text: "node-2 holds table 6"}}}
	if got := rowChanges(was, &ops.Diff{}); !slices.Equal(got, []string{"no longer: node-2 holds table 6"}) {
		t.Errorf("a row that went: %q", got)
	}
	if got := rowChanges(was, &ops.Diff{Unread: []uint32{2}}); !slices.Equal(got, []string{"no longer read: node-2 holds table 6"}) {
		t.Errorf("a row whose node went silent: %q", got)
	}
	was.Map.From = "leader"
	if got := rowChanges(was, &ops.Diff{Map: ops.MapSource{From: "table"}}); !slices.Equal(got, []string{"unknown (no cluster map with disk records read): node-2 holds table 6"}) {
		t.Errorf("a row with the cluster map lost: %q", got)
	}
}

// Every command a facts --diff row names is one this binary runs.
func TestDiffActionsNameCommands(t *testing.T) {
	main, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	diff, err := os.ReadFile("../../internal/ops/diff.go")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, c := range regexp.MustCompile(`case [^\n]*\n\s*os\.Exit\(run`).FindAllString(string(main), -1) {
		for _, m := range regexp.MustCompile(`"([a-z-]+)"`).FindAllStringSubmatch(c, -1) {
			cmds = append(cmds, m[1])
		}
	}
	if !slices.Contains(cmds, "explain") {
		t.Fatalf("found no commands in main.go: %q", cmds)
	}
	for _, m := range regexp.MustCompile(`rock-solid ([a-z-]+)`).FindAllStringSubmatch(string(diff), -1) {
		if !slices.Contains(cmds, m[1]) {
			t.Errorf("internal/ops/diff.go names rock-solid %s, which main.go does not run (it runs %q)", m[1], cmds)
		}
	}
}
