package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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

// get is the UI's answer to method on path, with the token unless path holds one, at the UI's own Host.
func (u *ui) get(method, path string, header ...string) *httptest.ResponseRecorder {
	if !strings.Contains(path, "token=") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		path += sep + "token=" + u.token
	}
	r := httptest.NewRequest(method, "http://"+u.hosts[0]+path, nil)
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
		{"no token", "GET", "/api/status?token=", nil, http.StatusForbidden},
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
	page := u.get("GET", "/").Body.String()
	if !strings.Contains(page, `const TOKEN = "`+u.token+`",`) {
		t.Errorf("the page does not hold its token")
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

var actionsOn = regexp.MustCompile(`ACTIONS = \s*true\b`)

var learnLink = regexp.MustCompile(`"(\d\d[\w-]*\.md)", "([\w-]+)"`)

// Every Learn link the UI holds names a heading of its post, and opens it at the binary's release.
func TestLearnAnchorsResolve(t *testing.T) {
	links := learnLink.FindAllStringSubmatch(uiPage, -1)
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
	body := uiPage[strings.Index(uiPage, "function capacity("):]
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
