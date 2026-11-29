package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// bundleV1 is the schema a support bundle's manifest names.
const bundleV1 = "rock-solid.io/support-bundle/v1"

// bundleManifest is a bundle's manifest.json: the window, whether names are redacted, and which
// nodes the collector could reach and which Kubernetes reads failed.
type bundleManifest struct {
	Schema   string       `json:"schema" name:"no"`
	Since    string       `json:"since" name:"no"`
	Made     string       `json:"made" name:"no"`
	Redacted bool         `json:"redacted"`
	Nodes    []bundleNode `json:"nodes"`
	// Kube are the kubectl reads that failed, each its resource and exec's error, which names no
	// object: kubectl's own output, which may, stays out.
	Kube []string `json:"kubectl_errors" name:"no"`
}

// bundleNode is a node the collector found: its admin address, and its ID and directory in the
// bundle once it answered.
type bundleNode struct {
	Addr  string `json:"addr" name:"yes"`
	Node  uint32 `json:"node"`
	Dir   string `json:"dir" name:"no"`
	Error string `json:"error" name:"yes"`
}

// bundleFile is a file of a bundle before redaction: its path in the bundle and its bytes; typ is
// the type whose name tags redact it as JSON, one document per line if lines, and kube the kind of
// kubectl list the allowlist cuts it to; a file with neither holds no names.
type bundleFile struct {
	path  string
	data  []byte
	typ   reflect.Type
	lines bool
	kube  string
}

// bundleKinds are the kubectl resources a bundle reads, each with its object kind.
var bundleKinds = [][2]string{{"pods", "Pod"}, {"pvc", "PersistentVolumeClaim"}, {"nodes", "Node"}, {"volumeattachments", "VolumeAttachment"}, {"events", "Event"}}

const bundleUsage = `usage: rock-solid support-bundle [--since <time>] [-o <path>] [--no-redact] [flags]

Writes one tar.gz of the window since --since: manifest.json (schema %s, the window, whether
names are redacted, each node found and whether it answered), and for each node that answered
nodes/<id>/facts.json, nodes/<id>/rings.trace (every loop's memory ring) and nodes/<id>/recorder/
(its recorder files that overlap the window: *.trace lines and *.facts, a facts document per line),
and kube/<kind>.json, each object cut to the fields of the Kubernetes allowlist. Every field the
facts schema or the allowlist marks as a name is replaced by an HMAC-SHA-256 token under a key
written beside the bundle as <path>.key, never in it. It prints a JSON summary.

`

// runBundle is `rock-solid support-bundle`.
func runBundle(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := flag.NewFlagSet("support-bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.flags(fs)
	since := fs.String("since", "24h", "the window's start: an RFC 3339 time, or a duration back from now")
	out := fs.String("o", "", "the bundle's path (default rock-solid-bundle-<UTC time>.tar.gz)")
	noRedact := fs.Bool("no-redact", false, "keep names, for a private report")
	fs.Usage = func() {
		fmt.Fprintf(stderr, bundleUsage, bundleV1)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if err == nil {
			fs.Usage()
		}
		return ops.ExitUsage
	}
	now := time.Now().UTC()
	from, err := parseSince(*since, now)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ops.ExitUsage
	}
	if *out == "" {
		*out = "rock-solid-bundle-" + now.Format("20060102T150405Z") + ".tar.gz"
	}
	var red *ops.Redactor
	key := make([]byte, 32)
	if !*noRedact {
		_, _ = rand.Read(key)
		red = ops.NewRedactor(key)
		if err := os.WriteFile(*out+".key", []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	files, man := c.bundle(from)
	man.Since, man.Made, man.Redacted = from.Format(time.RFC3339), now.Format(time.RFC3339), red != nil
	mb, _ := json.Marshal(&man)
	files = append([]bundleFile{{path: "manifest.json", data: mb, typ: reflect.TypeFor[bundleManifest]()}}, files...)
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err == nil {
		err = errors.Join(writeBundle(f, files, red, now), f.Close())
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	reached := 0
	for _, n := range man.Nodes {
		if n.Dir != "" {
			reached++
		}
	}
	sum := map[string]any{"bundle": *out, "redacted": red != nil, "nodes_found": len(man.Nodes), "nodes_answered": reached, "kubectl_errors": len(man.Kube)}
	if red != nil {
		sum["key"] = *out + ".key"
	}
	b, _ := json.MarshalIndent(sum, "", "  ")
	fmt.Fprintf(stdout, "%s\n", b)
	return 0
}

func parseSince(s string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("--since %q is neither an RFC 3339 time nor a duration", s)
	}
	return t, nil
}

// bundle reads every node it finds and Kubernetes for the window from from.
func (c *collector) bundle(from time.Time) ([]bundleFile, bundleManifest) {
	man := bundleManifest{Schema: bundleV1}
	var files []bundleFile
	for _, r := range c.discover(c.kube()) {
		n := bundleNode{Addr: r.Addr, Error: r.Err}
		if r.Facts != nil {
			n.Node, n.Dir = r.Facts.Node.ID, "nodes/"+strconv.Itoa(int(r.Facts.Node.ID))+"/"
			fb, _ := json.Marshal(r.Facts)
			files = append(files, bundleFile{path: n.Dir + "facts.json", data: fb, typ: reflect.TypeFor[ops.Facts]()})
			fs, errs := c.nodeFiles(r.Addr, n.Dir, from)
			files = append(files, fs...)
			if err := errors.Join(errs...); err != nil {
				n.Error = err.Error()
			}
		}
		man.Nodes = append(man.Nodes, n)
	}
	for _, k := range bundleKinds {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		b, err := exec.CommandContext(ctx, c.kubectl, "get", k[0], "-A", "-o", "json").Output()
		cancel()
		if err != nil {
			man.Kube = append(man.Kube, k[0]+": "+err.Error())
			continue
		}
		files = append(files, bundleFile{path: "kube/" + k[1] + ".json", data: b, kube: k[1]})
	}
	return files, man
}

// nodeFiles are a node's ring dump and its recorder files that overlap the window from from.
func (c *collector) nodeFiles(addr, dir string, from time.Time) ([]bundleFile, []error) {
	var errs []error
	var files []bundleFile
	if b, err := c.get(addr, "/rings"); err == nil {
		files = append(files, bundleFile{path: dir + "rings.trace", data: b})
	} else {
		errs = append(errs, err)
	}
	list, err := c.get(addr, "/recorder")
	var recs []recFile
	if err == nil {
		err = json.Unmarshal(list, &recs)
	}
	if err != nil {
		return files, append(errs, err)
	}
	for _, rf := range recs {
		if rf.Until.Before(from) {
			continue
		}
		b, err := c.get(addr, "/recorder/"+rf.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		f := bundleFile{path: dir + "recorder/" + rf.Name, data: b}
		if strings.HasSuffix(rf.Name, factsSuffix) {
			f.typ, f.lines = reflect.TypeFor[ops.Facts](), true
		}
		files = append(files, f)
	}
	return files, errs
}

// get is the body of GET path from a node's admin port.
func (c *collector) get(addr, path string) ([]byte, error) {
	cl := http.Client{Timeout: max(c.timeout, 30*time.Second)}
	resp, err := cl.Get("http://" + addr + path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<30))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s%s answered %s", addr, path, resp.Status)
	}
	return b, err
}

// writeBundle writes files as a tar.gz, each redacted by red, or with names kept if red is nil; the
// Kubernetes lists are cut to the allowlist either way.
func writeBundle(w io.Writer, files []bundleFile, red *ops.Redactor, made time.Time) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		data, err := redactFile(f, red)
		if err != nil {
			return fmt.Errorf("%s: %w", f.path, err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.path, Mode: 0o644, Size: int64(len(data)), ModTime: made, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

func redactFile(f bundleFile, red *ops.Redactor) ([]byte, error) {
	switch {
	case f.kube != "":
		return red.FilterKube(f.kube, f.data)
	case f.typ == nil:
		return f.data, nil
	case !f.lines:
		return red.RedactJSON(f.data, f.typ)
	}
	var out []byte
	for l := range bytes.Lines(f.data) {
		if l = bytes.TrimSpace(l); len(l) == 0 {
			continue
		}
		b, err := red.RedactJSON(l, f.typ)
		if err != nil {
			return nil, err
		}
		out = append(append(out, b...), '\n')
	}
	return out, nil
}

// readBundle is every file of the tar.gz at path, by its path in the bundle.
func readBundle(path string) (map[string][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if files[h.Name], err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
}

const debugUsage = `usage: rock-solid debug check <bundle> | debug replay [-seeds N] [-o <file>] <bundle>

check runs the trace rules a daemon's lines keep over each ring dump and recorder trace file of
the bundle and prints {"files":[{"file","error"}],"ok"} as JSON, exiting 1 if any breaks one.

replay rebuilds the bundle's storage nodes and the faults their recorder lines show (restarts,
resumes, lost connections) as a simulator scenario, JSON {"nodes":[...],"faults":[{"at_us","kind",
"node","peer"}]}, written to -o (default <bundle>.scenario.json), and, run inside the rock-solid
source tree, runs N seeds of the fault run on it under the simulator's invariants:
  ROCK_SOLID_SCENARIO=<file> go test ./internal/chunkstore -run '^TestReplayBuildsScenario$' -args -seeds N
The fault run has three nodes, the scenario's first three; faults of other nodes are left out.
`

// runDebug is `rock-solid debug check|replay`.
func runDebug(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" && args[0] != "replay" {
		fmt.Fprint(stderr, debugUsage)
		return ops.ExitUsage
	}
	fs := flag.NewFlagSet("debug "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, debugUsage); fs.PrintDefaults() }
	seedsN := fs.Int("seeds", 20, "replay: the seeds to run")
	out := fs.String("o", "", "replay: the scenario's file (default <bundle>.scenario.json)")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
		if err == nil {
			fs.Usage()
		}
		return ops.ExitUsage
	}
	files, err := readBundle(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if args[0] == "check" {
		return debugCheck(files, stdout)
	}
	sc, err := bundleScenario(files)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *out == "" {
		*out = fs.Arg(0) + ".scenario.json"
	}
	b, _ := json.MarshalIndent(&sc, "", "  ")
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", b)
	abs, _ := filepath.Abs(*out)
	root := moduleRoot()
	cmd := exec.Command("go", "test", "-count=1", "./internal/chunkstore", "-run", "^TestReplayBuildsScenario$", "-args", "-seeds", strconv.Itoa(*seedsN))
	cmd.Env = append(os.Environ(), "ROCK_SOLID_SCENARIO="+abs)
	if root == "" {
		fmt.Fprintf(stderr, "not in the rock-solid source tree; from it run:\n  ROCK_SOLID_SCENARIO=%s %s\n", abs, strings.Join(cmd.Args, " "))
		return 0
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, stderr, stderr
	fmt.Fprintf(stderr, "running %d seeds of the fault run with the %d faults of nodes %v:\n  %s\n", *seedsN, len(sc.Faults), sc.Nodes[:min(len(sc.Nodes), 3)], strings.Join(cmd.Args, " "))
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// debugCheck checks every trace file of a bundle.
func debugCheck(files map[string][]byte, stdout io.Writer) int {
	type result struct {
		File  string `json:"file"`
		Error string `json:"error,omitempty"`
	}
	res := struct {
		Files []result `json:"files"`
		OK    bool     `json:"ok"`
	}{Files: []result{}, OK: true}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(name, traceSuffix) {
			continue
		}
		r := result{File: name}
		if err := trace.Check(files[name], daemonRules()...); err != nil {
			r.Error, res.OK = err.Error(), false
		}
		res.Files = append(res.Files, r)
	}
	b, _ := json.MarshalIndent(&res, "", "  ")
	fmt.Fprintf(stdout, "%s\n", b)
	if !res.OK {
		return 1
	}
	return 0
}

// bundleScenario is the scenario of a bundle's storage nodes' recorder trace files.
func bundleScenario(files map[string][]byte) (trace.Scenario, error) {
	var sc trace.Scenario
	for _, name := range slices.Sorted(maps.Keys(files)) {
		dir, ok := strings.CutSuffix(name, "facts.json")
		if !ok || !strings.HasPrefix(dir, "nodes/") {
			continue
		}
		var f struct {
			Node struct {
				ID    uint32   `json:"id"`
				Roles []string `json:"roles"`
			} `json:"node"`
		}
		if err := json.Unmarshal(files[name], &f); err != nil {
			return sc, fmt.Errorf("%s: %w", name, err)
		}
		if !slices.Contains(f.Node.Roles, "storage") {
			continue
		}
		var text []byte
		for _, t := range slices.Sorted(maps.Keys(files)) {
			if path.Dir(t) == dir+"recorder" && strings.HasSuffix(t, traceSuffix) {
				text = append(text, files[t]...)
			}
		}
		if err := sc.Add(f.Node.ID, text); err != nil {
			return sc, err
		}
	}
	sc.Finish()
	return sc, nil
}

// moduleRoot is the directory of the rock-solid module that holds the working directory, "" if none does.
func moduleRoot() string {
	dir, err := os.Getwd()
	for err == nil {
		if b, rerr := os.ReadFile(filepath.Join(dir, "go.mod")); rerr == nil && bytes.HasPrefix(b, []byte("module github.com/nvcnvn/rock-solid\n")) {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return ""
		}
		dir = up
	}
	return ""
}
