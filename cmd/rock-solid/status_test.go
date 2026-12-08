package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
	c := collector{cluster: "test", nodes: srv.Listener.Addr().String(), kubectl: "/nonexistent", timeout: time.Second, config: t.TempDir(),
		clock: func() time.Time { at = at.Add(time.Millisecond); return at },
		sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
	st := c.collectOnce()
	if reads.Load() != 2 || slept != ops.Failover || st.State != ops.Unavailable {
		t.Fatalf("%d reads %v apart give %s: %s", reads.Load(), slept, st.Name, st.Groups[0].Text)
	}
}

// A one-shot status that reads a metadata group with no leader, a majority of its voters up, reads
// it again after a failover's budget and then counts it Unavailable.
func TestStatusRereadsALeaderlessMetadataGroupAfterFailover(t *testing.T) {
	ctl := &ops.Ctl{Groups: []ops.Group{{Group: 1}, {Group: 2, Voters: []ops.Voter{{ID: 1, Node: 1, Disk: 1}}}},
		Disks: []ops.RecordedDisk{{Disk: 1, Node: 1, Up: true}}}
	var addrs []string
	var reads atomic.Int32
	for _, f := range []ops.Facts{
		{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Release: 7, Roles: []string{"control-plane"}}, Leader: &ops.Leader{},
			Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: 1, Lease: true, Applied: 9}}, Ctl: ctl},
		{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Release: 7, Roles: []string{"storage"}}, Replicas: []ops.Replica{{Group: 2, ID: 1, Term: 3, Commit: 5}}},
	} {
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reads.Add(1)
			_, _ = w.Write(b)
		}))
		defer srv.Close()
		addrs = append(addrs, srv.Listener.Addr().String())
	}
	at, slept := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), time.Duration(0)
	c := collector{cluster: "test", nodes: strings.Join(addrs, ","), kubectl: "/nonexistent", timeout: time.Second, config: t.TempDir(),
		clock: func() time.Time { at = at.Add(time.Millisecond); return at },
		sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
	st := c.collectOnce()
	if reads.Load() != 4 || slept != ops.Failover || len(st.Groups) < 2 || st.Groups[1].Health != ops.Unavailable {
		t.Fatalf("%d reads %v apart give %s: %+v", reads.Load(), slept, st.Name, st.Groups)
	}
}

// A collector that read every node saves their list under its config directory, so tests that
// collect run in parallel, each with its own.
func TestStatusSavesTheNodesInItsConfigDirectory(t *testing.T) {
	t.Parallel()
	var reads atomic.Int32
	addr := serve(t, ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 7, ID: 1, Term: 3, Leader: 1, Commit: 9, Applied: 9, Lease: true}},
		Ctl:      &ops.Ctl{Disks: []ops.RecordedDisk{{Disk: 1, Node: 1}}}, Leader: &ops.Leader{}}, &reads)
	config := t.TempDir()
	c := collector{cluster: "test", nodes: addr, kubectl: "none", timeout: time.Second, config: config}
	c.collect()
	if b, err := os.ReadFile(filepath.Join(config, "rock-solid", "test.json")); err != nil || !strings.Contains(string(b), addr) {
		t.Fatalf("the nodes read are saved in the config directory as %q, %v", b, err)
	}
}

// A failed audit check raises a safety check failed only once the next read, of status --watch or
// the exporter, shows it again from the same runs; a one-shot status confirms none.
func TestStatusConfirmsAnAuditOnTheNextRead(t *testing.T) {
	t.Parallel()
	var addrs []string
	for id := uint32(1); id <= 2; id++ {
		var reads atomic.Int32
		addrs = append(addrs, serve(t, ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: id, Run: 10 + uint64(id), Roles: []string{"control-plane"}},
			Replicas: []ops.Replica{{Group: 7, ID: uint64(id), Term: 3, Leader: uint64(id), Commit: 9, Applied: 9, Lease: true}}, Ctl: &ops.Ctl{}, Leader: &ops.Leader{}}, &reads))
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := collector{cluster: "test", nodes: strings.Join(addrs, ","), kubectl: "none", timeout: time.Second, config: t.TempDir(),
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

// status, explain and facts read the node answers a failing seeded run saved, as they read a
// cluster's, at the time the files were saved; facts --diff reads each directory in turn.
func TestExplainReadsADump(t *testing.T) {
	save := func(at time.Duration, fs ...ops.Facts) string {
		dir := t.TempDir()
		for _, f := range fs {
			b, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, fmt.Sprintf("node-%d.json", f.Node.ID))
			when := time.Unix(0, 0).Add(at)
			if err := errors.Join(os.WriteFile(p, b, 0o644), os.Chtimes(p, when, when)); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	voter := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Release: 1, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: 1, Lease: true, Applied: 9}}, Ctl: &ops.Ctl{}, Leader: &ops.Leader{}}
	client := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 4, Release: 1, Roles: []string{"storage", "mount"}},
		Session: ops.Session{ID: 7, Incarnation: 1, LeaseLeftUs: 8_000_000, Grants: []ops.Grant{{Pool: 1, Grant: 100, Buffered: 90, Flushed: 250}}}}
	first, last := save(16*time.Second, voter, client), save(17*time.Second, voter, client)
	var out strings.Builder
	if code := runExplain([]string{"node", "node-4", "--from", last}, &out, &out); code != 0 ||
		!strings.Contains(out.String(), "grant    pool 1: 100 blocks, 90 buffered, 250 flushed") || !strings.Contains(out.String(), "; budget 300 blocks flushed and buffered") {
		t.Fatalf("explain node-4 exits %d:\n%s", code, out.String())
	}
	out.Reset()
	if runStatus([]string{"--from", last}, &out, &out); !strings.Contains(out.String(), "1970-01-01 00:00:17 UTC · read 2 of 2 nodes") {
		t.Fatalf("status of the dump:\n%s", out.String())
	}
	out.Reset()
	if code := runFacts([]string{"node-4", "--from", last}, &out, &out); code != 0 || !strings.Contains(out.String(), `"flushed_since_answer_blocks":250`) {
		t.Fatalf("facts node-4 exits %d:\n%s", code, out.String())
	}
	out.Reset()
	if code := runFacts([]string{"--diff", "-o", "json", "--from", first + "," + last}, &out, &out); code != 0 || !strings.Contains(out.String(), `"at": "1970-01-01 00:00:1`) {
		t.Fatalf("facts --diff of two snapshots exits %d:\n%s", code, out.String())
	}
	var back strings.Builder
	if runFacts([]string{"--diff", "-o", "json", "--from", last + "," + first}, &back, &back); back.String() != out.String() {
		t.Fatalf("facts --diff of two snapshots given later first:\n%s\nnot\n%s", back.String(), out.String())
	}
	back.Reset()
	if runFacts([]string{"-o", "json", "--from", first + "," + last}, &back, &back); back.String() != out.String() {
		t.Fatalf("facts with no node, which means --diff, printed:\n%s\nnot\n%s", back.String(), out.String())
	}
	if err := errors.Join(os.WriteFile(filepath.Join(last, "node-5.down"), []byte("paused at the snapshot\n"), 0o644), os.WriteFile(filepath.Join(last, "node-6.json"), []byte("{"), 0o644)); err != nil {
		t.Fatal(err)
	}
	for node, want := range map[string]string{"node-5": "paused at the snapshot", "node-6": "ops: rock-solid.io/facts/v1: unexpected end of JSON input"} {
		out.Reset()
		if runExplain([]string{"node", node, "--from", last}, &out, &out); strings.Count(out.String(), want) != 1 {
			t.Fatalf("explain %s of a dump without its answer prints %q other than once:\n%s", node, want, out.String())
		}
	}
	out.Reset()
	if runStatus([]string{"--from", last}, &out, &out); !strings.Contains(out.String(), "can't read node-6's answer, which holds no disk in the cluster map (ops: rock-solid.io/facts/v1: unexpected end of JSON input)") ||
		!strings.Contains(out.String(), "can't reach node-5, which holds no disk in the cluster map (no port facts from saved answers: paused at the snapshot)") ||
		strings.Contains(out.String(), "can't reach node-6") {
		t.Fatalf("status of a dump with an answer that does not decode:\n%s", out.String())
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if _, unreached, ok := strings.Cut(line, "can't reach "); ok && strings.HasPrefix(line, "nodes ") && slices.Contains(strings.Split(unreached, ", "), "node-6") {
			t.Fatalf("status's nodes line counts node-6, which answered, among the nodes it can't reach: %s", line)
		}
	}
}

// status, explain and facts read an unpacked support bundle's nodes/<id>/facts.json, redacted, as
// they read a directory of saved answers. The bundle is #92's, its devices given number tokens: its group 2
// has lost its majority for good, as #92 found, so status names the restore.
func TestStatusReadsASupportBundle(t *testing.T) {
	const bundle = "testdata/bundle-group2"
	var out strings.Builder
	if runStatus([]string{"--from", bundle}, &out, &out); !strings.Contains(out.String(), "2026-12-05 10:41:20 UTC · read 3 of 4 nodes") ||
		!strings.Contains(out.String(), "metadata group 2: 1 of 3 voters up, no majority") ||
		!strings.Contains(out.String(), "replica 1's disk 1 was on node-12, which no node names among its peers, and its drive reports as disk 5 on node-13") ||
		!strings.Contains(out.String(), "rock-solid meta restore -from <the newest verified export> · group_lost") {
		t.Fatalf("status of the bundle:\n%s", out.String())
	}
	out.Reset()
	if code := runExplain([]string{"group", "2", "--from", bundle}, &out, &out); code != 0 || !strings.Contains(out.String(), "voter    node-12 replica 1 on disk 1") {
		t.Fatalf("explain group 2 of the bundle exits %d:\n%s", code, out.String())
	}
	out.Reset()
	if code := runFacts([]string{"--from", bundle, "node-11", "--timeout", "1s"}, &out, &out); code != 0 || !strings.Contains(out.String(), `"schema":"rock-solid.io/facts/v1"`) {
		t.Fatalf("facts node-11 of the bundle exits %d:\n%.300s", code, out.String())
	}
	escapes := t.TempDir()
	if err := os.WriteFile(filepath.Join(escapes, "manifest.json"), []byte(`{"made":"2026-12-05T10:41:20Z","nodes":[{"node":14,"dir":"../x/"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if runExplain([]string{"node", "node-14", "--from", escapes}, &out, &out); !strings.Contains(out.String(), `the manifest's directory "../x/" is outside the bundle`) {
		t.Fatalf("explain of a node whose bundle directory escapes the bundle:\n%s", out.String())
	}
}

// A --from naming no directory is the operator's mistake, not a cluster no node of which answered:
// the command says the directory is missing and exits as for a command line it cannot use.
func TestStatusFromAMissingDumpSaysSo(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "t000017.000050")
	var out strings.Builder
	code := runStatus([]string{"--from", missing}, &out, &out)
	if code != ops.ExitUsage || !strings.Contains(out.String(), "no such file or directory") {
		t.Fatalf("status --from %s exits %d:\n%s", missing, code, out.String())
	}
}

// A --from directory holding no saved answer is as much the operator's mistake as a missing one.
func TestStatusFromAnEmptyDumpSaysSo(t *testing.T) {
	var out strings.Builder
	if code := runStatus([]string{"--from", t.TempDir()}, &out, &out); code != ops.ExitUsage || !strings.Contains(out.String(), "holds no saved answer") {
		t.Fatalf("status --from an empty directory exits %d:\n%s", code, out.String())
	}
}

// Review upgrade1, blocker 2: upgrade takes the status flags, --from among them, and restarts real
// nodes on what saved answers say; it must refuse them. The walk here continues an earlier one, so
// it takes no export first.
func TestUpgradeRefusesSavedAnswers(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := errors.Join(os.MkdirAll(filepath.Join(cfg, "rock-solid"), 0o755),
		os.WriteFile(filepath.Join(cfg, "rock-solid", "default.upgrade.json"), []byte(`{"done":[9]}`), 0o644)); err != nil {
		t.Fatal(err)
	}
	dir := savedVoter(t, true)
	marker := filepath.Join(t.TempDir(), "restarted")
	var out, errs strings.Builder
	code := runUpgrade([]string{"--from", dir, "--kubectl", "none", "--wait", "1ms", "--restart", "echo {id} >> " + marker}, &out, &errs)
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("upgrade over saved answers restarted a node and exits %d: %s%s", code, out.String(), errs.String())
	}
}

// status, explain and facts read a support bundle's .tar.gz as they read it unpacked (bug124).
func TestStatusReadsASupportBundlesTarGz(t *testing.T) {
	const dir = "testdata/bundle-group2"
	var files []bundleFile
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files = append(files, bundleFile{path: filepath.ToSlash(rel), data: b})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var man ops.BundleManifest
	m := slices.IndexFunc(files, func(f bundleFile) bool { return f.path == "manifest.json" })
	if err := json.Unmarshal(files[m].data, &man); err != nil {
		t.Fatal(err)
	}
	var tgz bytes.Buffer
	manifest := files[m]
	if _, err := writeBundle(&tgz, &man, slices.Delete(files, m, m+1), nil, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(p, tgz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var dotted bytes.Buffer
	gz := gzip.NewWriter(&dotted)
	tw := tar.NewWriter(gz)
	for _, f := range append(files, manifest) {
		if tw.WriteHeader(&tar.Header{Name: "./" + f.path, Mode: 0o644, Size: int64(len(f.data))}) != nil || func() error { _, err := tw.Write(f.data); return err }() != nil {
			t.Fatal("writing a tar.gz as tar -C dir . does")
		}
	}
	if tw.Close() != nil || gz.Close() != nil {
		t.Fatal("closing the tar.gz")
	}
	q := filepath.Join(t.TempDir(), "dotted.tar.gz")
	if err := os.WriteFile(q, dotted.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	runStatus([]string{"--from", dir}, &want, &want)
	for _, from := range []string{p, q} {
		var got strings.Builder
		runStatus([]string{"--from", from}, &got, &got)
		if got.String() != want.String() {
			t.Fatalf("status of %s:\n%s\nwant, as of the bundle unpacked:\n%s", from, got.String(), want.String())
		}
	}
}

// explain -o json gives the explain document: the text's lines and the status object behind them.
func TestExplainPrintsADocument(t *testing.T) {
	var out strings.Builder
	if code := runExplain([]string{"group", "2", "-o", "json", "--from", "testdata/bundle-group2"}, &out, &out); code != 0 {
		t.Fatalf("explain -o json exits %d:\n%s", code, out.String())
	}
	var d ops.ExplainDoc
	if err := json.Unmarshal([]byte(out.String()), &d); err != nil || d.Schema != ops.ExplainV1 || d.Group == nil || d.Group.Group != 2 || !strings.HasPrefix(d.Lines[0], "metadata group 2") {
		t.Fatalf("explain -o json: %v\n%s", err, out.String())
	}
}

// A ready pool whose leader gives no raw size, as the rep3 fixture's older leader does, has its
// capacity figures marked unknown, never a fit verdict over raw and usable sizes of 0.
func TestStatusMarksCapacityFiguresALeaderLacksUnknown(t *testing.T) {
	var out strings.Builder
	runStatus([]string{"--from", "testdata/rep3", "-o", "json"}, &out, &out)
	var st ops.Status
	if err := json.Unmarshal([]byte(out.String()), &st); err != nil || len(st.Capacity) == 0 {
		t.Fatalf("status -o json of rep3: %v\n%.400s", err, out.String())
	}
	if c := st.Capacity[0]; !c.Unknown || c.FitsAfterLargest || c.Stored == 0 {
		t.Fatalf("rep3's pool capacity %+v: want figures unknown, no fit verdict, what it stores", c)
	}
	out.Reset()
	runExplain([]string{"pool", "1", "-o", "json", "--from", "testdata/rep3"}, &out, &out)
	var d ops.ExplainDoc
	if err := json.Unmarshal([]byte(out.String()), &d); err != nil || !d.FiguresUnknown || slices.ContainsFunc(d.Lines, func(l string) bool { return strings.HasPrefix(l, "grants ") }) {
		t.Fatalf("explain pool 1 of rep3 gives its grant cap as a figure: %v\n%s", err, out.String())
	}
	out.Reset()
	runExplain([]string{"mount", strconv.Itoa(int(st.Mounts[0].Volume)), "--from", "testdata/rep3"}, &out, &out)
	if !strings.Contains(out.String(), "\ncache    not reported: ") {
		t.Fatalf("explain mount of rep3's older release gives a cache time:\n%s", out.String())
	}
}
