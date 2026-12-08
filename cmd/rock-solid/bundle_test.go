package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// fillNames sets every field of v: a string or number the name tags mark as a name to a sentinel,
// each slice to one element, so no name field of the schema is left empty.
func fillNames(v reflect.Value, name bool, n *int) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillNames(v.Elem(), name, n)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillNames(v.Index(0), name, n)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			fillNames(v.Field(i), f.Tag.Get("name") == "yes", n)
		}
	case reflect.String:
		*n++
		if name {
			v.SetString(fmt.Sprintf("SECRET-%d", *n))
		} else {
			v.SetString("plain")
		}
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		*n++
		if name {
			v.SetUint(918273645000 + uint64(*n))
		} else {
			v.SetUint(7)
		}
	}
}

const pods = `{"items":[{"kind":"Pod","metadata":{"name":"SECRET-POD","namespace":"SECRET-NS","annotations":{"tool":"LEAK-ANNOTATION"},"labels":{"app":"LEAK-LABEL"}},
"spec":{"nodeName":"SECRET-HOST","containers":[{"name":"LEAK-CONTAINER","image":"LEAK-IMAGE","args":["--token=LEAK-ARG"],"command":["LEAK-CMD"],
"env":[{"name":"PASSWORD","value":"LEAK-ENV"}]}],"volumes":[{"name":"SECRET-VOL","persistentVolumeClaim":{"claimName":"SECRET-CLAIM"}},{"name":"SECRET-CM","configMap":{"name":"LEAK-CONFIGMAP"}}]},
"status":{"phase":"Running","podIP":"LEAK-IP","conditions":[{"type":"Ready","status":"True","message":"LEAK-CONDITION"}]}}]}`

const events = `{"items":[{"metadata":{"name":"SECRET-EVENT","namespace":"SECRET-NS"},"involvedObject":{"kind":"Pod","name":"SECRET-POD","namespace":"SECRET-NS","uid":"LEAK-UID"},
"reason":"FailedMount","type":"Warning","message":"volume SECRET-CLAIM on SECRET-HOST","source":{"host":"LEAK-SOURCE"},"lastTimestamp":"2026-11-29T10:00:00Z"}]}`

// Every field the facts schema or the Kubernetes allowlist marks as a name is replaced by the same
// token across the bundle and none survives; no Kubernetes field off the allowlist, a pod's
// environment and arguments among them, is in it, redacted or not; and the rest is kept.
func TestBundleRedaction(t *testing.T) {
	var f ops.Facts
	n := 0
	fillNames(reflect.ValueOf(&f).Elem(), false, &n)
	f.Schema, f.Node.Hosts[0].Addr = ops.FactsV1, "SECRET-HOST"
	fb, err := json.Marshal(&f)
	if err != nil {
		t.Fatal(err)
	}
	man := ops.BundleManifest{Schema: ops.BundleV1, Nodes: []ops.BundleNode{{Addr: "SECRET-HOST", Node: 2, Dir: "nodes/2/", Error: "dial SECRET-HOST: refused"}}}
	trace := []byte("100 1 event pass=3 Resumed\n")
	// A newer daemon's facts: names in fields this build lacks, and a field of another shape.
	newer := `{"node":{"id":2,"nickname":"SECRET-NEW","flags":[{"name":"a","value":"v","extra":"SECRET-X"}],"hosts":"SECRET-SHAPE"},"zones":[{"name":"SECRET-Z"}]}`
	files := []bundleFile{
		{path: "nodes/2/facts.json", data: fb, typ: reflect.TypeFor[ops.Facts]()},
		{path: "nodes/3/facts.json", data: fb, typ: reflect.TypeFor[ops.Facts]()},
		{path: "nodes/2/rings.trace", data: trace},
		{path: "nodes/2/recorder/x.facts", data: append(append(append(bytes.Clone(fb), '\n'), fb...), "\n"+newer...), typ: reflect.TypeFor[ops.Facts](), lines: true},
		{path: "kube/Pod.json", data: []byte(pods), kube: "Pod"},
		{path: "kube/Event.json", data: []byte(events), kube: "Event"},
	}
	red := ops.NewRedactor([]byte("bundle key"))
	got := bundled(t, man, files, red)
	all := bytes.Join(slices.Collect(maps.Values(got)), nil)
	for _, s := range []string{"SECRET-", "LEAK-", "918273645"} {
		if i := bytes.Index(all, []byte(s)); i >= 0 {
			t.Fatalf("%q survived redaction: %.120s", s, all[max(i-60, 0):])
		}
	}
	host := red.Token("SECRET-HOST")
	for _, p := range []string{"manifest.json", "nodes/2/facts.json", "nodes/2/recorder/x.facts", "kube/Pod.json"} {
		if !bytes.Contains(got[p], []byte(`"`+host+`"`)) {
			t.Fatalf("%s lacks the host's token %s: %s", p, host, got[p])
		}
	}
	if !bytes.Equal(got["nodes/2/facts.json"], got["nodes/3/facts.json"]) || !bytes.Contains(got["nodes/2/facts.json"], []byte(`"schema":"`+ops.FactsV1+`"`)) ||
		!bytes.Equal(got["nodes/2/rings.trace"], trace) || bytes.Count(got["nodes/2/recorder/x.facts"], []byte("\n")) != 3 {
		t.Fatalf("the facts and trace lines were not kept apart from their names:\n%s\n%s", got["nodes/2/facts.json"], got["nodes/2/recorder/x.facts"])
	}
	dev := red.NumberToken(fmt.Sprint(f.Disks[0].Device), reflect.TypeFor[uint64]())
	if back, err := ops.DecodeFacts(got["nodes/2/facts.json"]); err != nil || fmt.Sprint(back.Disks[0].Device) != dev {
		t.Fatalf("redacted facts decode to %v with disks %+v, not the device's token %s", err, back.Disks, dev)
	}
	var pod []map[string]any
	if err := json.Unmarshal(got["kube/Pod.json"], &pod); err != nil || len(pod) != 1 || pod[0]["status"].(map[string]any)["phase"] != "Running" {
		t.Fatalf("the pod: %v %s", err, got["kube/Pod.json"])
	}
	if want := red.Token("volume SECRET-CLAIM on SECRET-HOST"); !strings.Contains(string(got["kube/Event.json"]), want) {
		t.Fatalf("the event's message is not its token: %s", got["kube/Event.json"])
	}

	kept := bytes.Join(slices.Collect(maps.Values(bundled(t, man, files, nil))), nil)
	if !bytes.Contains(kept, []byte("SECRET-POD")) || !bytes.Contains(kept, []byte("SECRET-1")) || bytes.Contains(kept, []byte("LEAK-")) {
		t.Fatalf("--no-redact must keep names and still cut objects to the allowlist:\n%s", kept)
	}
}

// support-bundle run against a node's admin port and kubectl types every file it collects, so no
// name a facts document, recorder file, manifest or kubectl error holds survives: not one in a
// field the collector's build lacks, nor in a torn last line, nor kubectl's path in its error,
// given or found on $PATH; the key file is its owner's alone, over an older one too; and
// support-bundle token gives a name's token under the bundle's key.
func TestBundleCollectionRedacts(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	facts, _ := json.Marshal(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 2, Roles: []string{"storage"}, Flags: []ops.Flag{{Name: "recorder", Value: "/SECRET-DIR"}}},
		Disks: []ops.Disk{{Path: "/dev/SECRET-DISK", Device: 66306}}})
	stem := time.Now().UTC().Add(-time.Minute).Format(stemLayout)
	files := map[string]string{
		"/facts":                          string(facts),
		"/rings":                          "100 1 event pass=3 Resumed\n",
		"/recorder/" + stem + factsSuffix: string(facts) + "\n" + `{"schema":"` + ops.FactsV1 + `","node":{"id":2,"nickname":"SECRET-NEW"}}` + "\n" + `{"node":{"hosts":[{"addr":"SECRET-TO`,
		"/recorder/" + stem + traceSuffix: "0 65535 output pass=0 Clock boot=0 raw=0 wall=1 run=1 stalled=0\n",
	}
	list, _ := json.Marshal([]recFile{{Name: stem + factsSuffix, Until: time.Now()}, {Name: stem + traceSuffix, Until: time.Now()}})
	files["/recorder"] = string(list)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Unanswered-Loops", "3")
		_, _ = io.WriteString(w, b)
	}))
	defer srv.Close()
	kubectl := filepath.Join(dir, "SECRET-BIN", "kubectl")
	if err := os.MkdirAll(filepath.Dir(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pods.json"), []byte(pods), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kubectl, []byte("#!/bin/sh\n[ \"$2\" = pods ] && exec cat "+filepath.Join(dir, "pods.json")+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	onPath := filepath.Join(dir, "SECRET-PATH")
	if err := os.MkdirAll(onPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(onPath, "kubectl"), []byte("not a program\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "b.tar.gz")
	if err := os.WriteFile(out+".key", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{kubectl, kubectl + "-missing", "kubectl"} {
		if k == "kubectl" {
			t.Setenv("PATH", onPath)
		}
		var stdout, stderr bytes.Buffer
		if code := runBundle([]string{"--nodes", srv.Listener.Addr().String(), "--kubectl", k, "-o", out}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		if info, err := os.Stat(out + ".key"); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("the key file over a 0644 one: %v %v", info.Mode(), err)
		}
		got, err := readBundle(out, nil, math.MaxInt64)
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range got {
			if i := bytes.Index(b, []byte("SECRET-")); i >= 0 {
				t.Fatalf("with kubectl %s, %s holds a name: %.120s", k, name, b[max(i-60, 0):])
			}
		}
		var man ops.BundleManifest
		if err := json.Unmarshal(got["manifest.json"], &man); err != nil || len(man.Nodes) != 1 || !slices.Equal(man.Nodes[0].Unanswered, []uint32{3}) ||
			man.Dropped != 2 || len(man.Kube) != map[bool]int{true: 4, false: 1}[k == kubectl] {
			t.Fatalf("with kubectl %s the manifest: %v %s", k, err, got["manifest.json"])
		}
		var sum struct {
			ByFile map[string]uint64 `json:"dropped_by_file"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil || len(sum.ByFile) == 0 {
			t.Fatalf("with kubectl %s the summary names no file redaction cut from: %v %s", k, err, stdout.String())
		}
		if _, ok := got["kube/Pod.json"]; ok == (k != kubectl) {
			t.Fatalf("with kubectl %s, kube/Pod.json is there: %v", k, ok)
		}
		stdout.Reset()
		if code := runBundle([]string{"token", "--key", out + ".key", "/dev/SECRET-DISK"}, &stdout, &stderr); code != 0 ||
			!bytes.Contains(got["nodes/2/facts.json"], []byte(`"`+strings.TrimSpace(stdout.String())+`"`)) {
			t.Fatalf("token exit %d gave %q, not the disk path's token in %s", code, stdout.String(), got["nodes/2/facts.json"])
		}
		stdout.Reset()
		if code := runBundle([]string{"token", "--key", out + ".key", "0x10302"}, &stdout, &stderr); code != 0 || len(strings.Fields(stdout.String())) != 2 ||
			!bytes.Contains(got["nodes/2/facts.json"], []byte(`"device":"`+strings.Fields(stdout.String())[1]+`"`)) {
			t.Fatalf("token exit %d gave %q, not the device's token in %s", code, stdout.String(), got["nodes/2/facts.json"])
		}
	}
}

// bundled is what writeBundle writes of man and files under red, read back.
func bundled(t *testing.T, man ops.BundleManifest, files []bundleFile, red *ops.Redactor) map[string][]byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "b.tar.gz")
	var buf bytes.Buffer
	if _, err := writeBundle(&buf, &man, files, red, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBundle(path, nil, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// debug replay reads the scenario of a bundle's storage nodes alone, from their recorder trace
// files in name order, leaving out and naming a node whose files do not parse, and debug check
// names a trace file that breaks a rule and the byte offset of its line; both skip a file's torn
// last line, which a crash leaves.
func TestDebugReadsABundle(t *testing.T) {
	facts := func(id int, role string) []byte {
		return fmt.Appendf(nil, `{"schema":%q,"node":{"id":%d,"roles":[%q]}}`, ops.FactsV1, id, role)
	}
	files := map[string][]byte{
		"nodes/1/facts.json":       facts(1, "control-plane"),
		"nodes/1/recorder/a.trace": []byte("0 65535 output pass=0 Clock boot=0 raw=0 wall=5000000 run=1 stalled=0\n9 0 event pass=1 Resumed\n"),
		"nodes/2/facts.json":       facts(2, "storage"),
		"nodes/2/recorder/a.trace": []byte("0 65535 output pass=0 Clock boot=0 raw=0 wall=1000000 run=1 stalled=0\n7 1 event pa"),
		"nodes/2/recorder/b.trace": []byte("0 65535 output pass=0 Clock boot=0 raw=0 wall=3000000 run=2 stalled=0\n500 1 event pass=2 PeerLost peer=1\n"),
		"nodes/2/rings.trace":      []byte("1 1 syscall pass=4 epoll_wait ready=0\n1 1 syscall pass=4 epoll_wait ready=1\n"),
		"nodes/3/facts.json":       facts(3, "storage"),
		"nodes/3/recorder/0.trace": []byte("0 65535 output pass=0 Clock boot=0 raw=0 wall=1000000 run=1 stalled=0\n"),
		"nodes/3/recorder/a.trace": []byte("0 65535 output pass=0 Clock boot=0 raw=0 wall=2000000 run=1 stalled=0\n9 0 event pass=1 Resumed\n7 1 event pass=1 7 65535\n"),
		"nodes/4/facts.json":       []byte(`{"node":`),
	}
	sc, skipped := bundleScenario(files)
	if want := (trace.Scenario{Nodes: []uint32{2}, Faults: []trace.Fault{{At: 0, Kind: trace.FaultRestart, Node: 2}, {At: 500, Kind: trace.FaultCut, Node: 2, Peer: 1}}}); !reflect.DeepEqual(sc, want) {
		t.Fatalf("scenario %+v, want %+v", sc, want)
	}
	if len(skipped) != 2 || !strings.HasPrefix(skipped[0], "nodes/3/recorder/a.trace line 3: ") || !strings.HasPrefix(skipped[1], "nodes/4/facts.json: ") {
		t.Fatalf("left out %q, want nodes 3 and 4 with their errors", skipped)
	}
	p := filepath.Join(t.TempDir(), "s.json")
	line, err := writeScenario(p, sc, skipped)
	b, _ := os.ReadFile(p)
	var back struct {
		Faults  []trace.Fault `json:"faults"`
		LeftOut []string      `json:"left_out"`
	}
	if err != nil || line != "scenario "+p+": nodes [2], 2 faults (1 cut, 1 restart), 2 left out" || json.Unmarshal(b, &back) != nil || len(back.Faults) != 2 || !slices.Equal(back.LeftOut, skipped) {
		t.Fatalf("%v %q: %s", err, line, b)
	}
	if _, err := writeScenario(p, trace.Scenario{}, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("null")) {
		t.Fatalf("an empty scenario holds a null: %s", b)
	}
	delete(files, "nodes/3/recorder/a.trace")
	var out bytes.Buffer
	if code := debugCheck(files, &out); code != 1 || !strings.Contains(out.String(), `"file": "nodes/2/rings.trace",
      "error": "line 2 breaks`) || strings.Count(out.String(), `"error"`) != 1 || !strings.Contains(out.String(), `"torn_bytes": 12`) ||
		!strings.Contains(out.String(), `"byte_offset": 38`) {
		t.Fatalf("exit %d: %s", code, out.String())
	}
}
