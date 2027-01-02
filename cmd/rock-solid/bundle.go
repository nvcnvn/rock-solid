package main

import (
	"archive/tar"
	"bytes"
	"cmp"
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
	"math"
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
       rock-solid support-bundle token --key <path>.key <name>

Writes one tar.gz of the window since --since: manifest.json (schema %s, the window, whether
names are redacted and how many keys and values redaction cut, each node found, whether it
answered and the loops whose rings did not), and for each node that answered
nodes/<id>/facts.json, nodes/<id>/rings.trace (every loop's memory ring) and nodes/<id>/recorder/
(its recorder files that overlap the window: *.trace lines and *.facts, a facts document per line),
and kube/<kind>.json, each object cut to the fields of the Kubernetes allowlist. Every field the
facts schema or the allowlist marks as a name is replaced by an HMAC-SHA-256 token under a key
written beside the bundle as <path>.key, never in it, and every field the collector's build does
not know is cut. It prints a JSON summary: bundle (its path), key (the key's path, only when
redacted), redacted, dropped (the keys and values cut) and dropped_by_file (those per file, {} for
none), nodes_found, nodes_answered and kubectl_errors. A device number's token is a number, so
the facts still decode. token prints the token that replaced a name under a bundle's key, and for
a number, decimal or 0x hex as status prints a device, its token as a device number on a second
line, so the operator can say which name a token is.

`

// runBundle is `rock-solid support-bundle`.
func runBundle(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "token" {
		return runToken(args[1:], stdout, stderr)
	}
	var c collector
	fs := newFlagSet("support-bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.flags(fs)
	since := fs.String("since", "24h", "the window's start: an RFC 3339 time, or a duration back from now")
	out := fs.String("o", "", "the bundle's path (default rock-solid-bundle-<UTC time>.tar.gz)")
	noRedact := fs.Bool("no-redact", false, "keep names, for a private report")
	fs.Usage = func() {
		fmt.Fprintf(stderr, bundleUsage, ops.BundleV1)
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
		if err := writeKey(*out+".key", key); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	files, man := c.bundle(from)
	man.Since, man.Made = from.Format(time.RFC3339), now.Format(time.RFC3339)
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	var byFile map[string]uint64
	if err == nil {
		byFile, err = writeBundle(f, &man, files, red, now)
		err = errors.Join(err, f.Close())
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
	sum := map[string]any{"bundle": *out, "redacted": red != nil, "dropped": man.Dropped, "dropped_by_file": byFile, "nodes_found": len(man.Nodes), "nodes_answered": reached, "kubectl_errors": len(man.Kube)}
	if red != nil {
		sum["key"] = *out + ".key"
	}
	b, _ := json.MarshalIndent(sum, "", "  ")
	fmt.Fprintf(stdout, "%s\n", b)
	return 0
}

// runToken is `rock-solid support-bundle token`.
func runToken(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("support-bundle token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keyPath := fs.String("key", "", "the bundle's key file, <path>.key")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *keyPath == "" {
		fmt.Fprintf(stderr, bundleUsage, ops.BundleV1)
		return ops.ExitUsage
	}
	b, err := os.ReadFile(*keyPath)
	var key []byte
	if err == nil {
		key, err = hex.DecodeString(strings.TrimSpace(string(b)))
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	red := ops.NewRedactor(key)
	fmt.Fprintln(stdout, red.Token(fs.Arg(0)))
	if n, err := strconv.ParseUint(fs.Arg(0), 0, 64); err == nil {
		fmt.Fprintln(stdout, red.NumberToken(strconv.FormatUint(n, 10), reflect.TypeFor[uint64]()))
	}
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
func (c *collector) bundle(from time.Time) ([]bundleFile, ops.BundleManifest) {
	man := ops.BundleManifest{Schema: ops.BundleV1}
	var files []bundleFile
	k, _ := c.kube()
	for _, r := range c.discover(k) {
		n := ops.BundleNode{Addr: r.Addr, Error: r.Err}
		if r.Facts != nil {
			n.Node, n.Dir = r.Facts.Node.ID, "nodes/"+strconv.Itoa(int(r.Facts.Node.ID))+"/"
			fb, _ := json.Marshal(r.Facts)
			files = append(files, bundleFile{path: n.Dir + "facts.json", data: fb, typ: reflect.TypeFor[ops.Facts]()})
			fs, errs := c.nodeFiles(r.Addr, &n, from)
			files = append(files, fs...)
			if err := errors.Join(errs...); err != nil {
				n.Error = err.Error()
			}
		}
		man.Nodes = append(man.Nodes, n)
	}
	for _, k := range bundleKinds {
		if c.kubectl == "none" {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		b, err := exec.CommandContext(ctx, c.kubectl, "get", k[0], "-A", "-o", "json").Output()
		timedOut := ctx.Err() != nil
		cancel()
		if why := kubectlFailure(err, timedOut); why == "not run" {
			man.Kube = append(man.Kube, "kubectl: not run, so the bundle holds no Kubernetes object")
			break
		} else if err != nil {
			man.Kube = append(man.Kube, k[0]+": "+why)
			continue
		}
		files = append(files, bundleFile{path: "kube/" + k[1] + ".json", data: b, kube: k[1]})
	}
	return files, man
}

// kubectlFailure is how a kubectl run failed, in words that hold no path: exec's own text names
// the program as found on $PATH.
func kubectlFailure(err error, timedOut bool) string {
	var exit *exec.ExitError
	switch {
	case timedOut:
		return "timeout"
	case errors.As(err, &exit):
		return "exit " + strconv.Itoa(exit.ExitCode())
	case err == nil:
		return ""
	}
	return "not run"
}

// nodeFiles are node n's ring dump and its recorder files that overlap the window from from; the
// loops whose rings did not answer go in n.
func (c *collector) nodeFiles(addr string, n *ops.BundleNode, from time.Time) ([]bundleFile, []error) {
	var errs []error
	var files []bundleFile
	dir := n.Dir
	if b, h, err := c.get(addr, "/rings"); err == nil {
		files = append(files, bundleFile{path: dir + "rings.trace", data: b})
		for l := range strings.SplitSeq(h.Get("X-Unanswered-Loops"), ",") {
			if i, err := strconv.ParseUint(l, 10, 32); err == nil {
				n.Unanswered = append(n.Unanswered, uint32(i))
			}
		}
	} else {
		errs = append(errs, err)
	}
	list, _, err := c.get(addr, "/recorder")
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
		b, _, err := c.get(addr, "/recorder/"+rf.Name)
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

// get is the body and header of GET path from a node's admin port.
func (c *collector) get(addr, path string) ([]byte, http.Header, error) {
	cl := http.Client{Timeout: max(c.timeout, 30*time.Second)}
	resp, err := cl.Get(ops.AdminURL(addr, path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<30))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s%s answered %s", addr, path, resp.Status)
	}
	return b, resp.Header, err
}

// writeBundle writes man and files as a tar.gz, each redacted by red, or with names kept if red is
// nil; the Kubernetes lists are cut to the allowlist either way. man counts what redaction cut, and
// the map by file.
func writeBundle(w io.Writer, man *ops.BundleManifest, files []bundleFile, red *ops.Redactor, made time.Time) (map[string]uint64, error) {
	datas := make([][]byte, len(files))
	byFile := map[string]uint64{}
	for i, f := range files {
		data, dropped, err := redactFile(f, red)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.path, err)
		}
		datas[i], man.Dropped = data, man.Dropped+dropped
		if dropped > 0 {
			byFile[f.path] = dropped
		}
	}
	man.Redacted = red != nil
	mb, _ := json.Marshal(man)
	mb, _, err := red.RedactJSON(mb, reflect.TypeFor[ops.BundleManifest]())
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for i, f := range append([]bundleFile{{path: "manifest.json"}}, files...) {
		data := mb
		if i > 0 {
			data = datas[i-1]
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.path, Mode: 0o644, Size: int64(len(data)), ModTime: made, Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	return byFile, errors.Join(tw.Close(), gz.Close())
}

// redactFile is f redacted by red and the count of keys and values it cut; a line of a lines file
// that is not a JSON document, such as a torn last line, is cut whole and counted.
func redactFile(f bundleFile, red *ops.Redactor) ([]byte, uint64, error) {
	switch {
	case f.kube != "":
		b, err := red.FilterKube(f.kube, f.data)
		return b, 0, err
	case f.typ == nil:
		return f.data, 0, nil
	case !f.lines:
		return red.RedactJSON(f.data, f.typ)
	}
	var out []byte
	var dropped uint64
	for l := range bytes.Lines(f.data) {
		if l = bytes.TrimSpace(l); len(l) == 0 {
			continue
		}
		b, n, err := red.RedactJSON(l, f.typ)
		if err != nil {
			dropped++
			continue
		}
		out, dropped = append(append(out, b...), '\n'), dropped+n
	}
	return out, dropped, nil
}

// maxBundleEntry is the most bytes readBundle reads of an entry, as a crafted tar.gz could inflate
// past memory.
const maxBundleEntry = 1 << 30

// readBundle is the files of the tar.gz at path that keep takes, every one for nil, by their path
// in the bundle, a leading ./ trimmed; it fails past most bytes of them.
func readBundle(path string, keep func(name string) bool, most int64) (map[string][]byte, error) {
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
	var total int64
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if keep != nil && !keep(name) {
			continue
		}
		if total += h.Size; h.Size > maxBundleEntry || total > most {
			return nil, fmt.Errorf("%s: %s is past the %d bytes an entry may hold, or the entries read past %d", path, name, maxBundleEntry, most)
		}
		if files[name], err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
}

const debugUsage = `usage: rock-solid debug check <bundle> | debug replay [-seeds N] [-o <file>] <bundle>

check runs the trace rules a daemon's lines keep over each ring dump and recorder trace file of
the bundle and prints {"files":[{"file","error","torn_bytes","byte_offset"}],"ok"} as JSON,
exiting 1 if any breaks one, byte_offset being where its line starts; a file's torn last line,
which a crash leaves, is skipped and its bytes counted.

replay rebuilds the bundle's storage nodes and the faults their recorder lines show (restarts,
resumes, lost connections) as a simulator scenario, JSON {"nodes":[...],"faults":[{"at_us","kind",
"node","peer","dur_us"}],"left_out":[...]}, written to -o (default <bundle>.scenario.json), prints
one line with its nodes and its faults by kind, and, run inside the rock-solid source tree, runs N
seeds of the fault run on it under the simulator's invariants:
  ROCK_SOLID_SCENARIO=<file> go test ./internal/chunkstore -run '^TestReplayBuildsScenario$' -args -seeds N
The fault run has three nodes, the scenario's first three; faults of other nodes are left out.
A node whose facts or recorder lines do not parse is left out, named with its error and the file
and line that break, as check names them.
`

// writeKey writes key to a new file at path, readable by its owner alone: a file there before
// is removed, since opening it would keep its mode.
func writeKey(path string, key []byte) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(hex.EncodeToString(key) + "\n")
	return errors.Join(err, f.Close())
}

// runDebug is `rock-solid debug check|replay`.
func runDebug(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" && args[0] != "replay" {
		fmt.Fprint(stderr, debugUsage)
		return ops.ExitUsage
	}
	fs := newFlagSet("debug "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, debugUsage); fs.PrintDefaults() }
	seedsN := fs.Int("seeds", 20, "replay: the seeds to run")
	out := fs.String("o", "", "replay: the scenario's file (default <bundle>.scenario.json)")
	pos, err := parseAnyOrder(fs, args[1:])
	if err != nil || len(pos) != 1 {
		if err == nil {
			fs.Usage()
		}
		return ops.ExitUsage
	}
	files, err := readBundle(pos[0], nil, math.MaxInt64)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if args[0] == "check" {
		return debugCheck(files, stdout)
	}
	sc, skipped := bundleScenario(files)
	for _, s := range skipped {
		fmt.Fprintf(stderr, "warning: left out %s\n", s)
	}
	if *out == "" {
		*out = pos[0] + ".scenario.json"
	}
	line, err := writeScenario(*out, sc, skipped)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, line)
	run := sc.Nodes[:min(len(sc.Nodes), 3)]
	outside := 0
	for _, f := range sc.Faults {
		if !slices.Contains(run, f.Node) || f.Kind == trace.FaultCut && !slices.Contains(run, f.Peer) {
			outside++
		}
	}
	if outside == len(sc.Faults) {
		fmt.Fprintf(stderr, "warning: the scenario holds no fault of nodes %v, so the run has no faults\n", run)
	}
	abs, _ := filepath.Abs(*out)
	root := moduleRoot()
	cmd := exec.Command("go", "test", "-count=1", "./internal/chunkstore", "-run", "^TestReplayBuildsScenario$", "-args", "-seeds", strconv.Itoa(*seedsN))
	cmd.Env = append(os.Environ(), "ROCK_SOLID_SCENARIO="+abs)
	if root == "" {
		fmt.Fprintf(stderr, "not in the rock-solid source tree; from it run:\n  ROCK_SOLID_SCENARIO=%s %s\n", abs, strings.Join(cmd.Args, " "))
		return 0
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, stderr, stderr
	fmt.Fprintf(stderr, "running %d seeds of the fault run with the %d faults of nodes %v, leaving out %d of other nodes:\n  %s\n",
		*seedsN, len(sc.Faults)-outside, run, outside, strings.Join(cmd.Args, " "))
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// writeScenario writes sc with the nodes left out of it to path, and is the line that says what it holds.
func writeScenario(path string, sc trace.Scenario, leftOut []string) (string, error) {
	b, _ := json.MarshalIndent(struct {
		trace.Scenario
		LeftOut []string `json:"left_out"`
	}{trace.Scenario{Nodes: append([]uint32{}, sc.Nodes...), Faults: append([]trace.Fault{}, sc.Faults...)}, append([]string{}, leftOut...)}, "", "  ")
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return "", err
	}
	kinds := map[string]int{}
	for _, f := range sc.Faults {
		kinds[f.Kind]++
	}
	var counts []string
	for _, k := range slices.Sorted(maps.Keys(kinds)) {
		counts = append(counts, fmt.Sprintf("%d %s", kinds[k], k))
	}
	return fmt.Sprintf("scenario %s: nodes %v, %d faults (%s), %d left out", path, sc.Nodes, len(sc.Faults), cmp.Or(strings.Join(counts, ", "), "none"), len(leftOut)), nil
}

// debugCheck checks every trace file of a bundle.
func debugCheck(files map[string][]byte, stdout io.Writer) int {
	type result struct {
		File  string `json:"file"`
		Error string `json:"error,omitempty"`
		Torn  int    `json:"torn_bytes,omitempty"`
		// Offset is where the line that breaks a rule starts.
		Offset *int `json:"byte_offset,omitempty"`
	}
	res := struct {
		Files []result `json:"files"`
		OK    bool     `json:"ok"`
	}{Files: []result{}, OK: true}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(name, traceSuffix) {
			continue
		}
		lines := whole(files[name])
		r := result{File: name, Torn: len(files[name]) - len(lines)}
		if err := trace.Check(lines, daemonRules()...); err != nil {
			r.Error, res.OK = err.Error(), false
			if v, ok := errors.AsType[*trace.Violation](err); ok {
				at := 0
				for range v.Line - 1 {
					at += bytes.IndexByte(lines[at:], '\n') + 1
				}
				r.Offset = &at
			}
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

// bundleScenario is the scenario of a bundle's storage nodes' recorder trace files, leaving out a
// node whose facts or trace lines do not parse; skipped names each with its error.
func bundleScenario(files map[string][]byte) (sc trace.Scenario, skipped []string) {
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
			skipped = append(skipped, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if !slices.Contains(f.Node.Roles, "storage") {
			continue
		}
		var text []byte
		var names []string
		var starts []int
		for _, t := range slices.Sorted(maps.Keys(files)) {
			if path.Dir(t) == dir+"recorder" && strings.HasSuffix(t, traceSuffix) {
				names, starts = append(names, t), append(starts, bytes.Count(text, []byte("\n"))+1)
				text = append(text, whole(files[t])...)
			}
		}
		if err := sc.Add(f.Node.ID, text); err != nil {
			skipped = append(skipped, fileLine(err.Error(), names, starts))
		}
	}
	sc.Finish()
	return sc, skipped
}

// fileLine is msg, an error of trace.Scenario.Add naming a line of a node's recorder files read
// as one text, with that line named in the file it is in: names start at line starts[i].
func fileLine(msg string, names []string, starts []int) string {
	var node uint32
	var line int
	if _, err := fmt.Sscanf(msg, "node %d line %d:", &node, &line); err != nil || len(names) == 0 {
		return msg
	}
	i := 0
	for i+1 < len(starts) && starts[i+1] <= line {
		i++
	}
	_, why, _ := strings.Cut(msg, ": ")
	return fmt.Sprintf("%s line %d: %s", names[i], line-starts[i]+1, why)
}

// whole is b through its last newline, leaving out a torn last line.
func whole(b []byte) []byte { return b[:bytes.LastIndexByte(b, '\n')+1] }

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
