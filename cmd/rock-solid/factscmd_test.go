package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	for _, args := range [][]string{{}, {"--bogus"}, {"--diff", "-o", "yaml"}, {"node-1", "--diff"}, {"--diff", "extra"}} {
		if code := runFacts(args, io.Discard, io.Discard); code != ops.ExitUsage {
			t.Errorf("facts %v exits %d", args, code)
		}
	}
}
