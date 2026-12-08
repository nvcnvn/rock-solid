package main

import (
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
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
	u := testUI(t, "--kubectl", "none")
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
		{nil, http.StatusBadRequest},
		{[]string{"--listen", "127.0.0.1:9411"}, http.StatusNotFound},
		{[]string{"--listen", "127.0.0.1:9411", "--actions"}, http.StatusBadRequest},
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
	"m": ops.MountStatus{}, "c": ops.Capacity{}, "r": ops.Rebuild{}, "it": ops.Item{}, "v": ops.Violation{}, "cm": ops.MapSource{},
	"pl": ops.PoolState{}, "pd": ops.PoolDisk{}}

// Every field the page reads off a document is a field of that document's type in status -o json, so a
// field renamed or dropped there fails here rather than as a blank on a screen. A read this cannot
// check (optional chaining, indexing or destructuring a document variable, a field of a field) fails too.
func TestPageReadsDocumentFields(t *testing.T) {
	script := uiFile(t, "app.js")
	code := regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(script, "")
	for _, bad := range []*regexp.Regexp{regexp.MustCompile(`\?\.`), regexp.MustCompile(`\b(st|n|d|p|g|m|c|r|it|v|cm|pl|pd)\s*\[`),
		regexp.MustCompile(`[}\]]\s*=\s*[\w.]+\s*[;,)\n]`), regexp.MustCompile(`\(\s*\{[^}]*\}\s*\)\s*=>`),
		regexp.MustCompile(`\b(st|n|d|p|g|m|c|r|it|v|cm|pl|pd)\.[a-z_]+\.(?:[a-z_]+\b(?:[^(\w]|$))`)} {
		for _, m := range bad.FindAllString(code, -1) {
			if !strings.HasSuffix(strings.TrimRight(m, " ;,)\n"), ".length") {
				t.Errorf("app.js reads a document in a form the field check cannot follow: %q", m)
			}
		}
	}
	read := regexp.MustCompile(`\b(st|n|d|p|g|m|c|r|it|v|cm|pl|pd)\.([a-z_]+)`).FindAllStringSubmatch(script, -1)
	seen := map[string]bool{}
	for _, f := range read {
		ty := reflect.TypeOf(docVars[f[1]])
		found := false
		for i := 0; i < ty.NumField(); i++ {
			found = found || strings.Split(ty.Field(i).Tag.Get("json"), ",")[0] == f[2]
		}
		if !found {
			t.Errorf("the page reads %s.%s, which %s's status -o json does not hold", f[1], f[2], ty.Name())
		}
		seen[f[1]] = true
	}
	for name := range docVars {
		if !seen[name] {
			t.Errorf("the page reads nothing off %s: app.js's names and docVars have drifted apart", name)
		}
	}
}
