package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// testUI is the UI args ask for, bound to a loopback port and read once.
func testUI(t *testing.T, args ...string) *ui {
	t.Helper()
	u, listen, code := newUI(args, io.Discard)
	if u == nil {
		t.Fatalf("rock-solid ui %q exits %d", args, code)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	u.bind(ln, strings.Replace(listen, "9411", "0", 1))
	return u
}

// get is the UI's answer to method on path at the UI's own Host, with the page's cookie unless path
// gives a token; header names further headers, Host among them, as name, value pairs.
func (u *ui) get(method, path string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+u.hosts[0]+path, nil)
	if !strings.Contains(path, "token=") {
		r.AddCookie(&http.Cookie{Name: u.cookie, Value: u.token})
	}
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			r.Host = header[i+1]
			continue
		}
		r.Header.Set(header[i], header[i+1])
	}
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	u.handler().ServeHTTP(w, r)
	return w
}

// uiFile is one of the page's embedded files.
func uiFile(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(uiFiles, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The overview's document is `status -o json`'s and each item's explain is the command's text, read from the same saved answers.
func TestScreensReadCommandDocuments(t *testing.T) {
	for _, dir := range []string{"testdata/operator/healthy", "testdata/operator/node-down", "testdata/bundle-group2"} {
		u := testUI(t, "--from", dir, "--kubectl", "none")
		if w := u.get("GET", "/api/status"); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: the overview before a read answers %d", dir, w.Code)
		}
		u.poll.last = u.poll.c.collect()
		var cli strings.Builder
		runStatus([]string{"--from", dir, "--kubectl", "none", "-o", "json"}, &cli, &cli)
		w := u.get("GET", "/api/status")
		if w.Code != http.StatusOK || w.Body.String() != cli.String() {
			t.Fatalf("%s: the overview's document is not status -o json's:\n%.600s\nnot\n%.600s", dir, w.Body, cli.String())
		}
		items := append(u.poll.last.Now, u.poll.last.Coming...)
		if len(items) == 0 && dir != "testdata/operator/healthy" {
			t.Fatalf("%s: no item to explain", dir)
		}
		for _, it := range items {
			kind, name, ok := strings.Cut(strings.TrimPrefix(it.Explain, "rock-solid explain "), " ")
			if !ok {
				continue
			}
			cli.Reset()
			runExplain([]string{kind, name, "--from", dir, "--kubectl", "none"}, &cli, &cli)
			w := u.get("GET", "/api/explain?kind="+url.QueryEscape(kind)+"&name="+url.QueryEscape(name))
			if w.Code != http.StatusOK || w.Body.String() != cli.String() {
				t.Fatalf("%s: the UI's %s is not the command's:\n%s\nnot\n%s", dir, it.Explain, w.Body, cli.String())
			}
		}
	}
}

// A request without the token, naming another Host or sent from another origin is refused, and so
// is a state change by GET or a read by POST.
func TestUIRejectsForeignOrigin(t *testing.T) {
	u := testUI(t, "--kubectl", "none", "--ctl", "1=127.0.0.1:1")
	u.poll.last = &ops.Status{Schema: ops.StatusV1}
	port := strings.TrimPrefix(u.hosts[0], "127.0.0.1")
	for _, c := range []struct {
		why, method, path string
		header            []string
		want              int
	}{
		{"its own page", "GET", "/", nil, http.StatusOK},
		{"its own document", "GET", "/api/status", nil, http.StatusOK},
		{"localhost names the loopback UI too", "GET", "/api/status", []string{"Host", "localhost" + port}, http.StatusOK},
		{"from its own origin", "GET", "/api/status", []string{"Origin", "http://" + u.hosts[0]}, http.StatusOK},
		{"its script", "GET", "/app.js", nil, http.StatusOK},
		{"the start URL", "GET", "/?token=" + u.token, nil, http.StatusSeeOther},
		{"the token in the query, as curl gives it", "GET", "/api/status?token=" + u.token, nil, http.StatusOK},
		{"no token", "GET", "/api/status?token=", nil, http.StatusForbidden},
		{"no token for its script", "GET", "/app.js?token=", nil, http.StatusForbidden},
		{"a wrong cookie", "GET", "/api/status", []string{"Cookie", u.cookie + "=" + strings.Repeat("0", len(u.token))}, http.StatusForbidden},
		{"a wrong token", "GET", "/?token=" + strings.Repeat("0", len(u.token)), nil, http.StatusForbidden},
		{"a name rebound to the UI's address", "GET", "/api/status", []string{"Host", "attacker.example" + port}, http.StatusForbidden},
		{"another port", "GET", "/api/status", []string{"Host", "127.0.0.1:1"}, http.StatusForbidden},
		{"another page's origin", "GET", "/api/status", []string{"Origin", "http://attacker.example"}, http.StatusForbidden},
		{"another page's action", "POST", "/api/action", []string{"Origin", "http://attacker.example"}, http.StatusForbidden},
		{"an opaque origin", "POST", "/api/action", []string{"Origin", "null"}, http.StatusForbidden},
		{"an action by GET", "GET", "/api/action?cmd=node+refill+3", nil, http.StatusMethodNotAllowed},
		{"a read by POST", "POST", "/api/status", nil, http.StatusMethodNotAllowed},
		{"an action that is not a node action", "POST", "/api/action?cmd=disk+remove+3", []string{"Origin", "http://" + u.hosts[0]}, http.StatusBadRequest},
	} {
		if w := u.get(c.method, c.path, c.header...); w.Code != c.want {
			t.Errorf("%s: %s %s answers %d, not %d: %s", c.why, c.method, c.path, w.Code, c.want, w.Body)
		}
	}
	start := u.get("GET", "/?token="+u.token)
	c := start.Result().Cookies()
	if loc := start.Header().Get("Location"); loc != "/" || len(c) != 1 || c[0].Name != u.cookie || c[0].Value != u.token || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Errorf("the start URL sends the browser to %q with cookies %v, not to / with the token in an HttpOnly, SameSite=Strict cookie", loc, c)
	}
	for _, path := range []string{"/", "/app.js", "/api/status", "/api/explain?kind=pg&name=1.1"} {
		w := u.get("GET", path)
		if strings.Contains(w.Body.String(), u.token) || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Security-Policy") != uiCSP {
			t.Errorf("GET %s holds the token or lacks nosniff and the CSP: %v", path, w.Header())
		}
	}
	if !strings.HasPrefix(uiCSP, "default-src 'self';") || strings.Contains(uiCSP, "unsafe") {
		t.Errorf("the CSP %q lets the page run what it does not serve", uiCSP)
	}
	if page := uiFile(t, "index.html"); strings.Contains(page, "<script>") || strings.Contains(page, "<style>") || strings.Contains(page, "style=") {
		t.Errorf("the page holds inline script or style, which its CSP refuses")
	}
}

// An action from the page names the node action and its own flags alone: where it is sent and what
// is read come from the UI's flags, so a holder of the URL cannot aim it at another host.
func TestActionTakesNoCollectorFlags(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	u := testUI(t, "--kubectl", "none", "--ctl", "1=127.0.0.1:1")
	for _, cmd := range []string{"node refill 3 --ctl 9=10.0.0.9:7000", "node refill 3 -ctl=9=10.0.0.9:7000", "node refill 3 --group 2",
		"node refill 3 --from /tmp", "node refill 3 --nodes evil:9400", "node refill --ctl=9=10.0.0.9:7000 3", "node refill 3 --", "node refill 3 extra",
		"node maintenance 3 --for", "node refill -3", "node out-of-service 3 --kube-node=--server=http://x", "node out-of-service 3 --kube-node --kubeconfig=x",
		"node out-of-service 3 -kube-node -x"} {
		if w := u.get("POST", "/api/action?cmd="+url.QueryEscape(cmd)); w.Code != http.StatusBadRequest {
			t.Errorf("%q: the action answers %d: %s", cmd, w.Code, w.Body)
		}
	}
	args, err := actionArgs("node maintenance 3 --for 1h -force --kube-node=k3 --dry-run --yes")
	if err != nil || strings.Join(args, " ") != "maintenance 3 --for 1h -force --kube-node=k3 --dry-run --yes" {
		t.Fatalf("an action with its own flags gives %q, %v", args, err)
	}
	if !slices.Equal(u.actions[:4], []string{"--ctl", "1=127.0.0.1:1", "--group", "1"}) {
		t.Fatalf("the UI's action flags %q are not its own --ctl and --group", u.actions)
	}
}

// On --listen the node actions are off unless --actions; on the loopback default, on; over saved
// answers, which no action can change, off. A --listen on every address is refused.
func TestListenWithoutActions(t *testing.T) {
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"--ctl", "1=127.0.0.1:9401"}, http.StatusBadRequest},
		{nil, http.StatusNotFound},
		{[]string{"--listen", "127.0.0.1:9411", "--ctl", "1=127.0.0.1:9401"}, http.StatusNotFound},
		{[]string{"--listen", "127.0.0.1:9411", "--actions", "--ctl", "1=127.0.0.1:9401"}, http.StatusBadRequest},
		{[]string{"--from", "testdata/operator/healthy"}, http.StatusNotFound},
	} {
		u := testUI(t, append(c.args, "--kubectl", "none")...)
		if w := u.get("POST", "/api/action?cmd=node+bogus+3"); w.Code != c.want {
			t.Errorf("ui %q: an action answers %d, not %d", c.args, w.Code, c.want)
		}
		if served := actionsOn.MatchString(u.get("GET", "/").Body.String()); served != (c.want != http.StatusNotFound) {
			t.Errorf("ui %q: the page says actions are served: %v", c.args, served)
		}
	}
	for _, listen := range []string{":9411", "0.0.0.0:9411", "[::]:9411"} {
		if _, _, code := newUI([]string{"--listen", listen}, io.Discard); code != ops.ExitUsage {
			t.Errorf("ui --listen %s exits %d", listen, code)
		}
	}
}

var actionsOn = regexp.MustCompile(`data-actions="true"`)

var learnLink = regexp.MustCompile(`"(\d\d[\w-]*\.md)", "([\w-]+)"`)

// Every Learn link the UI holds names a heading of its post, and opens it at the binary's release.
func TestLearnAnchorsResolve(t *testing.T) {
	links := learnLink.FindAllStringSubmatch(uiFile(t, "app.js"), -1)
	if len(links) < 5 {
		t.Fatalf("the UI holds %d Learn links", len(links))
	}
	for _, l := range links {
		b, err := os.ReadFile(filepath.Join("..", "..", "blogs", l[1]))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, line := range strings.Split(string(b), "\n") {
			if h := strings.TrimLeft(line, "#"); len(h) < len(line) && strings.HasPrefix(h, " ") && headingSlug(h) == l[2] {
				found = true
			}
		}
		if !found {
			t.Errorf("Learn link %s#%s names no heading of the post", l[1], l[2])
		}
	}
	for build, ref := range map[string]string{"1.2.0": "v1.2.0", "sha-1b2a3c13": "1b2a3c13", "webui1-1b2a3c13": "1b2a3c13",
		"1b2a3c13e05f+dirty": "1b2a3c13e05f", "v0.0.0-20261208034821-1b2a3c13e05f": "1b2a3c13e05f", "v1.3.0": "v1.3.0", "": "main"} {
		if got := learnBase(build); got != "https://github.com/nvcnvn/rock-solid/blob/"+ref+"/" {
			t.Errorf("build %q opens the posts at %s", build, got)
		}
	}
}

// headingSlug is GitHub's anchor of a Markdown heading's text.
func headingSlug(h string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(h)) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Every field the capacity cards read off a pool is a field of status -o json's capacity entries.
func TestCapacityReadsDocumentFields(t *testing.T) {
	script := uiFile(t, "app.js")
	body := script[strings.Index(script, "function capacity("):]
	body = body[:strings.Index(body, "\n}\n")]
	fields := map[string]bool{}
	ct := reflect.TypeOf(ops.Capacity{})
	for i := 0; i < ct.NumField(); i++ {
		fields[strings.Split(ct.Field(i).Tag.Get("json"), ",")[0]] = true
	}
	for _, m := range regexp.MustCompile(`\bc\.(\w+)`).FindAllStringSubmatch(body, -1) {
		if !fields[m[1]] {
			t.Errorf("the capacity card reads c.%s, which no capacity entry holds", m[1])
		}
	}
}

// docVars are the variables the page reads each document type off, as app.js's header names them.
var docVars = map[string]any{"st": ops.Status{}, "n": ops.NodeStatus{}, "d": ops.DiskStatus{}, "p": ops.PGStatus{}, "g": ops.GroupStatus{},
	"m": ops.MountStatus{}, "c": ops.Capacity{}, "pio": ops.PoolIO{}, "r": ops.Rebuild{}, "it": ops.Item{}, "v": ops.Violation{}, "cm": ops.MapSource{},
	"pl": ops.PoolState{}, "pd": ops.PoolDisk{}, "x": ops.ExplainDoc{}, "pm": ops.PGMember{}, "src": ops.Source{}, "pn": ops.PGName{},
	"wd": ops.WaitedDisk{}, "gr": ops.GroupReplica{}, "vo": ops.Voter{}, "vc": ops.VoterChange{}, "hl": ops.DiskHealth{}, "lf": ops.LogFill{},
	"sg": ops.Segments{}, "au": ops.AuditRecord{}, "vl": ops.VolumeStatus{}, "lc": ops.LeaderChange{},
	"tl": ops.Timeline{}, "ev": ops.TimelineEvent{}, "inc": ops.Incident{}, "rr": ops.RecorderReach{}}

// Every field the page reads off a document is a field of that document's type in status -o json or
// explain -o json, so a field renamed or dropped there fails here rather than as a blank on a screen.
// A read this cannot check (optional chaining, indexing or destructuring a document variable, a
// field of a field) fails too, and so does reading explain's lines, which are the command line's text.
func TestPageReadsDocumentFields(t *testing.T) {
	script := uiFile(t, "app.js")
	code := regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(script, "")
	vars := strings.Join(slices.Sorted(maps.Keys(docVars)), "|")
	for _, bad := range []*regexp.Regexp{regexp.MustCompile(`\?\.`), regexp.MustCompile(`\b(` + vars + `)\s*\[`),
		regexp.MustCompile(`[}\]]\s*=\s*[\w.]+\s*[;,)\n]`), regexp.MustCompile(`\(\s*\{[^}]*\}\s*\)\s*=>`),
		regexp.MustCompile(`\b(` + vars + `)\.[a-z0-9_]+\.(?:[a-z0-9_]+\b(?:[^(\w]|$))`), regexp.MustCompile(`\.lines\b`)} {
		for _, m := range bad.FindAllString(code, -1) {
			if !strings.HasSuffix(strings.TrimRight(m, " ;,)\n"), ".length") {
				t.Errorf("app.js reads a document in a form the field check cannot follow: %q", m)
			}
		}
	}
	read := regexp.MustCompile(`\b(`+vars+`)\.([a-z0-9_]+)`).FindAllStringSubmatch(code, -1)
	seen := map[string]bool{}
	for _, f := range read {
		ty := reflect.TypeOf(docVars[f[1]])
		found := false
		for i := 0; i < ty.NumField(); i++ {
			found = found || strings.Split(ty.Field(i).Tag.Get("json"), ",")[0] == f[2]
		}
		if !found {
			t.Errorf("the page reads %s.%s, which %s's document does not hold", f[1], f[2], ty.Name())
		}
		seen[f[1]] = true
	}
	for name := range docVars {
		if !seen[name] {
			t.Errorf("the page reads nothing off %s: app.js's names and docVars have drifted apart", name)
		}
	}
}

// screenFunc is the body of app.js's function name.
func screenFunc(t *testing.T, name string) string {
	t.Helper()
	script := uiFile(t, "app.js")
	i := strings.Index(script, "function "+name+"(")
	if i < 0 {
		t.Fatalf("app.js has no %s", name)
	}
	body := script[i:]
	return body[:strings.Index(body, "\n}\n")]
}

// screenDocs checks that the UI serves each named thing's explain document as `explain -o json`
// gives it, over the saved answers of dirs, and returns the documents.
func screenDocs(t *testing.T, kind string, names func(*ops.Status) []string, dirs ...string) []ops.ExplainDoc {
	t.Helper()
	var docs []ops.ExplainDoc
	for _, dir := range dirs {
		u := testUI(t, "--from", dir, "--kubectl", "none")
		u.poll.last = u.poll.c.collect()
		for _, name := range names(u.poll.last) {
			var cli strings.Builder
			runExplain([]string{kind, name, "--from", dir, "--kubectl", "none", "-o", "json"}, &cli, &cli)
			w := u.get("GET", "/api/explain?o=json&kind="+kind+"&name="+url.QueryEscape(name))
			if w.Code != http.StatusOK || w.Body.String() != cli.String() || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%s: the UI's explain %s %s document is not the command's:\n%.400s\nnot\n%.400s", dir, kind, name, w.Body, cli.String())
			}
			var d ops.ExplainDoc
			if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			docs = append(docs, d)
		}
	}
	return docs
}

// screenFixtures are the saved answers the screens are checked over; screens is rep3 with node-1 serving a
// mount that names its pool, its PG 1.3 peering and waiting on disk 3, and its disk filled near its write
// limit with segments and write amplification reported; rep2 is rep3 as a healthy rep2 pool,
// unread-up is operator/healthy with node-6, which the map still marks up, not read, and volumes is
// screens with Kubernetes' answers saved beside it, node-1's mount of web/shared cut off with lost
// writes, node-2's working, and db/data not mounted; timeline is volumes as an unredacted support bundle
// with three nodes' recorder files, two audit entries and Kubernetes' events: node-1 cut off from its
// peers in the last hour, and node-3 in maintenance and PG 1.0 peering again the day before.
var screenFixtures = []string{"testdata/operator/healthy", "testdata/operator/node-down", "testdata/bundle-group2", "testdata/rep3", "testdata/screens",
	"testdata/rep2", "testdata/unread-up", "testdata/volumes", "testdata/timeline"}

// The PG screen renders `explain pg -o json`'s document, the UI's equal to the command's: the volumes
// and pods it serves, each copy up to date or behind with its recovery source, what happens next,
// what its peering waits on, the raw numbers behind a toggle and Learn on placement groups.
func TestPGScreen(t *testing.T) {
	docs := screenDocs(t, "pg", func(st *ops.Status) (out []string) {
		for _, p := range st.PGs {
			out = append(out, fmt.Sprintf("%d.%d", p.Pool, p.PG))
		}
		return out
	}, screenFixtures...)
	behind, serves, waits := false, false, false
	for _, d := range docs {
		if d.PG == nil || len(d.Sources) != len(d.PG.Members) {
			t.Fatalf("explain pg %s: %+v", d.Name, d)
		}
		behind = behind || slices.ContainsFunc(d.PG.Members, func(m ops.PGMember) bool { return m.Short || m.Mark != "up" })
		serves, waits = serves || len(d.Mounts) > 0, waits || len(d.PeeringWaited) > 0
	}
	if !behind || !serves || !waits {
		t.Errorf("no fixture's PG to render with a copy behind or down (%v), serving a mount (%v) or with a peering wait (%v)", behind, serves, waits)
	}
	body := screenFunc(t, "pgScreen")
	for _, want := range []string{"x.mounts", `"up to date"`, `"behind"`, "pm.short", `"behind by "`, "pm.lacking", "x.sources", "x.now", "itemsOf(x)", "x.peering_waited_disks", "wd.log_full",
		"x.primary_has_no_address_for", `h("details"`, "Raw numbers", `"placement-groups-hash-chunks-into-buckets"`} {
		if !strings.Contains(body, want) && !strings.Contains(screenFunc(t, "itemsOf"), want) {
			t.Errorf("the PG screen lacks %s", want)
		}
	}
}

// The groups screen lists `status -o json`'s metadata groups worst first, a halted one first of
// all, with status's count short a voter and the groups that lose their majority if one more node
// stops; a group's screen renders `explain group -o json`, each voter up to date, catching up or cut off.
func TestGroupsScreen(t *testing.T) {
	docs := screenDocs(t, "group", func(st *ops.Status) (out []string) {
		for _, g := range st.Groups {
			out = append(out, map[bool]string{true: "control-plane", false: strconv.FormatUint(g.Group, 10)}[g.Control])
		}
		return out
	}, screenFixtures...)
	lost, changes := false, false
	for _, d := range docs {
		lost = lost || d.Group != nil && !d.Group.Spare
		changes = changes || d.Group != nil && len(d.Group.LeaderChanges) > 0
	}
	if !lost || !changes {
		t.Errorf("no fixture's group lacks a spare voter (%v) or has leader changes (%v) to render", lost, changes)
	}
	if !regexp.MustCompile(`groupRank = \(g\) => g\.halted > 0 \? 10 : g\.health;`).MatchString(uiFile(t, "app.js")) ||
		!strings.Contains(screenFunc(t, "groupsScreen"), "sort((a, b) => groupRank(b) - groupRank(a))") {
		t.Errorf("the groups screen does not order halted groups first, then by health")
	}
	for name, wants := range map[string][]string{
		"groupsScreen": {"st.groups_short_a_voter", "st.groups_losing_majority_if_one_more_node_stops", "Halted: ", "it.action", `"what-metadata-is-and-why-it-is-not-chunk-data"`},
		"groupScreen":  {`"up to date"`, `"catching up"`, `"cut off"`, "gr.entries_behind", "g.keeps_majority_losing_one_more", "g.halted", "itemsOf(x)", "g.leader_changes", "lc.term", "lc.age_us"}} {
		for _, want := range wants {
			if !strings.Contains(screenFunc(t, name), want) {
				t.Errorf("%s lacks %s", name, want)
			}
		}
	}
}

// The disk screen renders `explain disk -o json`: its health, the PGs left with one copy if it
// fails or whose copies are unknown, while down what is short now and when its rebuild starts, its fill against write_limit, its segments by live share, write amplification with its
// verdict, wear against its rating, the drain command and Learn on blocks and segments.
func TestDiskScreen(t *testing.T) {
	docs := screenDocs(t, "disk", func(st *ops.Status) (out []string) {
		for _, d := range st.Disks {
			out = append(out, strconv.Itoa(int(d.Disk)))
		}
		return out
	}, screenFixtures...)
	if len(docs) == 0 || !slices.ContainsFunc(docs, func(d ops.ExplainDoc) bool { return len(d.Disks) == 1 && d.Disks[0].Mark == "down" }) {
		t.Errorf("no fixture's disk is down to render")
	}
	if !slices.ContainsFunc(docs, func(d ops.ExplainDoc) bool {
		return d.WriteAmp > 0 && d.Disks[0].Segments.Used > 0 && d.Disks[0].LogFill.LimitBlocks > 0
	}) {
		t.Errorf("no fixture's disk has segments, write amplification and a write limit to render")
	}
	body := screenFunc(t, "diskScreen")
	for _, want := range []string{"x.pgs_left_one_copy_if_lost", "x.pgs_copies_unknown", `"rebuild_pending"`, `"While it is down"`, "lf.limit_blocks", "d.fill_blocks", "sg.used_by_live_tenth", "x.write_amplification_verdict",
		"x.write_amplification_why", "hl.wear_percent", `"rock-solid disk drain "`, `"rock-solid disk remove "`, "d.class_drain", "x.cause", "x.rejoin", `"the-layout-superblock-segments-records"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the disk screen lacks %s", want)
		}
	}
}

// The nodes screen renders `status -o json`'s nodes and disks: the cluster map's mark, Kubernetes
// and this UI's read apart, release and errors; each disk's verdict, fill, acknowledgment latency,
// errors, SMART wear and temperature, a row to its screen; the node actions and the audit log.
func TestNodesScreen(t *testing.T) {
	var down, unread, latency, temperature, audit bool
	for _, dir := range screenFixtures {
		u := testUI(t, "--from", dir, "--kubectl", "none")
		u.poll.last = u.poll.c.collect()
		var st ops.Status
		if err := json.Unmarshal(u.get("GET", "/api/status").Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		for _, n := range st.Nodes {
			down, unread = down || n.Mark == "down", unread || !n.Read
		}
		for _, d := range st.Disks {
			latency, temperature = latency || d.AckP99Us > 0, temperature || d.Health.TemperatureK > 0
			unreadUp := slices.ContainsFunc(st.Nodes, func(n ops.NodeStatus) bool { return n.Node == d.Node && !n.Read }) && d.Mark == "up"
			if dir == "testdata/rep2" && d.State != ops.Healthy || unreadUp && !d.Unreported || d.State > st.State {
				t.Errorf("%s: disk %d %s %q under %s: a rep2 pool's clean disk is healthy, an up disk on a node not read says so, and no disk is worse than the cluster", dir, d.Disk, d.StateName, d.Concerns, st.Name)
			}
		}
		for _, g := range st.Groups {
			audit = audit || g.Control && len(g.AuditLog) > 0
		}
	}
	if !down || !unread || !latency || !temperature || !audit {
		t.Errorf("the fixtures lack a node down %v, a node unread %v, a disk's latency %v, its temperature %v or an audit entry %v to render", down, unread, latency, temperature, audit)
	}
	body := screenFunc(t, "nodesScreen")
	for _, want := range []string{"n.mark", "n.kubernetes", "n.read", "n.cant_reach", "n.release", "n.build", "n.error", "n.unanswered_loops",
		"diskState(d)", "d.concerns", "d.member_ack_p99_us", "d.not_reported_by_its_node", "d.over_temperature", "d.failing", "hl.io_errors", "hl.checksum_errors", "hl.media_errors", "hl.wear_percent", "hl.temperature_kelvin",
		`screenLink("disk"`, "openAction(n.node", `"maintenance"`, `"hold"`, `"refill"`, `"out-of-service"`, "g.audit_log", "au.operator"} {
		if !strings.Contains(body, want) {
			t.Errorf("nodesScreen lacks %s", want)
		}
	}
	if !regexp.MustCompile(`if \(!ACTIONS\) return null;`).MatchString(body) {
		t.Errorf("nodesScreen offers actions while they are off")
	}
	for _, want := range []string{`" -dry-run"`, `" -yes"`, `"/api/action"`, "closeAction"} {
		if !strings.Contains(uiFile(t, "app.js"), want) {
			t.Errorf("the action panel lacks %s: preview, run after it, and cancel", want)
		}
	}
}

// The volumes screen renders `status -o json`'s volumes and mounts: each volume's claim, size,
// pool's free bytes and verdict from its pool's PGs and its mounts, and each mount's pods and
// node, state, p99 latency, throughput, open handles, buffered bytes and failing handles; a
// cut-off mount names its pod and its failed writes, and a volume no node mounts shows.
func TestVolumesScreen(t *testing.T) {
	var cutOff, unmounted bool
	for _, dir := range screenFixtures {
		u := testUI(t, "--from", dir, "--kubectl", "none")
		u.poll.last = u.poll.c.collect()
		var st ops.Status
		if err := json.Unmarshal(u.get("GET", "/api/status").Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		for _, v := range st.Volumes {
			unmounted = unmounted || v.Mounts == 0 && v.Claim != "" && v.Size > 0
			if v.Mounts > 0 && slices.ContainsFunc(st.Mounts, func(m ops.MountStatus) bool { return m.Volume == v.Volume && m.State == "cut off" }) && v.State == ops.Healthy {
				t.Errorf("%s: volume %d has a cut-off mount and reads healthy", dir, v.Volume)
			}
		}
		for _, m := range st.Mounts {
			if m.State == "cut off" && m.Pod != "" && m.PendingErrors > 0 && m.LatencyRequests > 0 {
				i := slices.IndexFunc(st.Volumes, func(v ops.VolumeStatus) bool { return v.Volume == m.Volume })
				cutOff = i >= 0 && slices.ContainsFunc(st.Volumes[i].Concerns, func(c string) bool {
					return strings.Contains(c, m.Pod+"'s mount on "+ops.NodeName(m.Node)+" is cut off")
				}) && slices.ContainsFunc(st.Volumes[i].Concerns, func(c string) bool { return strings.Contains(c, "whose next request fails") })
			}
		}
	}
	if !cutOff || !unmounted {
		t.Errorf("the fixtures lack a cut-off mount naming its pod and failed writes in its volume's verdict (%v) or a volume no node mounts (%v)", cutOff, unmounted)
	}
	body := screenFunc(t, "volumesScreen")
	for _, want := range []string{"vl.claim", "vl.size_bytes", "vl.pool_free_bytes", "vl.state_name", "vl.concerns", "vl.latency_p99_us", "vl.answered_per_s",
		"m.pods", "m.state", "m.why", "mountP99(m)", "mountRate(m)", "m.open_handles", "m.buffered_bytes", "m.pending_errors", "m.lost_files", "st.kubernetes_read", "rock-solid explain mount "} {
		if !strings.Contains(body, want) {
			t.Errorf("volumesScreen lacks %s", want)
		}
	}
	for _, want := range []string{"m.latency_p99_us", "m.latency_requests", "m.answered_per_s_known"} {
		if !strings.Contains(uiFile(t, "app.js"), want) {
			t.Errorf("the volumes screen lacks %s", want)
		}
	}
}

// Without a control-plane leader the nodes screen disables its actions, and an action sent anyway
// is refused by the command line it runs, before anything is sent.
func TestActionsDisabledWithoutLeader(t *testing.T) {
	body := screenFunc(t, "nodesScreen")
	if !strings.Contains(body, `const g = st.groups.find((g) => g.control_plane)`) || !strings.Contains(body, "const noLeader = !g || !g.leader;") ||
		!strings.Contains(body, "disabled: noLeader") {
		t.Errorf("nodesScreen does not disable its actions on the control-plane group's leader")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	ln.Close()
	u := testUI(t, "--nodes", closed, "--kubectl", "none", "--timeout", "1s", "--ctl", "1="+closed)
	w := u.get("POST", "/api/action?cmd="+url.QueryEscape("node maintenance 1 -for 1h -dry-run"))
	var an struct {
		Code   int    `json:"code"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &an); err != nil || an.Code != 1 || !strings.Contains(an.Output, "no control-plane leader") {
		t.Errorf("an action with no leader answers %d %v: %+v", w.Code, err, an)
	}
}

// Each mount row of the volumes screen opens explain mount with the name the page builds for it,
// and that name must find the mount, with or without Kubernetes' pods to name it by.
func TestVolumesScreenMountLinksResolve(t *testing.T) {
	const link = `explainLink("rock-solid explain mount " + (`
	body := screenFunc(t, "volumesScreen")
	i := strings.Index(body, link)
	if i < 0 {
		t.Fatal("volumesScreen has no explain mount link")
	}
	expr := body[i+len(link):]
	expr = expr[:strings.Index(expr, ")")]
	for _, dir := range screenFixtures {
		u := testUI(t, "--from", dir, "--kubectl", "none")
		u.poll.last = u.poll.c.collect()
		for _, m := range u.poll.last.Mounts {
			b, _ := json.Marshal(m)
			var fields map[string]any
			_ = json.Unmarshal(b, &fields)
			name := ""
			for _, term := range strings.Split(expr, "||") {
				if v := fields[strings.TrimPrefix(strings.TrimSpace(term), "m.")]; v != nil && v != "" && v != float64(0) {
					name = fmt.Sprint(v)
					break
				}
			}
			w := u.get("GET", "/api/explain?kind=mount&name="+url.QueryEscape(name))
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "nothing to explain") {
				t.Errorf("%s: the mount of volume %d on node-%d links to explain mount %q, which answers %d %s", dir, m.Volume, m.Node, name, w.Code, w.Body)
			}
		}
	}
}
