package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

//go:embed ui/index.html
var uiPage string

var uiTemplate = template.Must(template.New("ui").Parse(uiPage))

// ui is `rock-solid ui`: the collector read every 2 s, as `status --watch` reads, and its documents
// served to the operator's browser.
type ui struct {
	poll  exporter
	token string
	// hosts are the Host headers the UI answers to, its own address and, bound to loopback, localhost's.
	hosts []string
	// learn is where the Learn links open the posts: the repository at this binary's release.
	learn string
	// actions are the collector flags an action's command line gets, nil while actions are off.
	actions []string
}

// learnBase is the posts' root in the repository at the commit or release tag build names (a
// release's version, the image's sha-<commit> or <branch>-<commit>, a revision or a pseudo-version),
// else at main.
func learnBase(build string) string {
	ref := strings.TrimSuffix(build, "+dirty")
	switch m := commitSuffix.FindStringSubmatch(ref); {
	case m != nil:
		ref = m[1]
	case ref != "" && ref[0] >= '0' && ref[0] <= '9':
		ref = "v" + ref
	case !strings.HasPrefix(ref, "v"):
		ref = "main"
	}
	return "https://github.com/nvcnvn/rock-solid/blob/" + ref + "/"
}

var commitSuffix = regexp.MustCompile(`(?:^|-)([0-9a-f]{8,40})$`)

func (u *ui) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", u.page)
	mux.HandleFunc("GET /api/status", u.status)
	mux.HandleFunc("GET /api/explain", u.explain)
	if u.actions != nil {
		mux.HandleFunc("POST /api/action", u.action)
	}
	return u.guard(mux)
}

// guard refuses a request without the token, naming another host, or sent from another origin, so
// neither another page in the browser nor a name rebound to this address reaches the UI.
func (u *ui) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		switch {
		case !containsFold(u.hosts, r.Host):
			http.Error(w, "this UI answers only at its own address", http.StatusForbidden)
		case origin != "" && !containsFold(u.hosts, strings.TrimPrefix(origin, "http://")):
			http.Error(w, "a request from another origin", http.StatusForbidden)
		case subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(u.token)) != 1:
			http.Error(w, "the token is missing or wrong: open the URL rock-solid ui printed", http.StatusForbidden)
		default:
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Frame-Options", "DENY")
			next.ServeHTTP(w, r)
		}
	})
}

func containsFold(hosts []string, h string) bool {
	for _, x := range hosts {
		if strings.EqualFold(x, h) {
			return true
		}
	}
	return false
}

func (u *ui) page(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = uiTemplate.Execute(w, struct {
		Token, Learn string
		Actions      bool
	}{u.token, u.learn, u.actions != nil})
}

// last is the newest read's status, nil before the first.
func (u *ui) last() *ops.Status {
	u.poll.mu.Lock()
	defer u.poll.mu.Unlock()
	return u.poll.last
}

// status serves `status -o json`'s document.
func (u *ui) status(w http.ResponseWriter, _ *http.Request) {
	st := u.last()
	if st == nil {
		http.Error(w, "no read of the cluster yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(statusJSON(st))
}

// explain serves `explain <kind> <name>`'s text of the newest read.
func (u *ui) explain(w http.ResponseWriter, r *http.Request) {
	st := u.last()
	if st == nil {
		http.Error(w, "no read of the cluster yet", http.StatusServiceUnavailable)
		return
	}
	s, err := st.Explain(r.URL.Query().Get("kind"), r.URL.Query().Get("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, s)
}

// action runs a node action's command line, its form's cmd after `rock-solid`, as the command line
// runs it with this UI's collector flags and no terminal to confirm on: its answer is the command's
// output and exit code.
func (u *ui) action(w http.ResponseWriter, r *http.Request) {
	words := strings.Fields(r.FormValue("cmd"))
	if len(words) < 2 || words[0] != "node" || nodeActions[words[1]] == 0 {
		http.Error(w, "an action is a node action's command line: node maintenance|refill|hold|out-of-service <node> [flags]", http.StatusBadRequest)
		return
	}
	var out bytes.Buffer
	code := runNodeAction(append(words[1:], u.actions...), strings.NewReader(""), &out, &out)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Code   int    `json:"code"`
		Output string `json:"output"`
	}{code, out.String()})
}

// newUI is the UI the command line asks for and the address it listens on, or nil and the exit code.
func newUI(args []string, stderr io.Writer) (*ui, string, int) {
	u := &ui{learn: learnBase(binaryBuild)}
	fs := newFlagSet("ui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	u.poll.c.flags(fs)
	listen := fs.String("listen", "127.0.0.1:9411", "the address to serve on, the host:port the browser names; given, the node actions are off unless --actions")
	actions := fs.Bool("actions", false, "serve the node actions on the --listen address, to anyone there who holds the URL")
	if err := fs.Parse(args); err != nil {
		return nil, "", ops.ExitUsage
	}
	host, _, err := net.SplitHostPort(*listen)
	if ip := net.ParseIP(host); err == nil && (host == "" || ip != nil && ip.IsUnspecified()) {
		err = errors.New("--listen names the address the browser opens, not every address")
	}
	if err != nil || fs.NArg() != 0 {
		if err != nil {
			fmt.Fprintln(stderr, "rock-solid ui:", err)
		}
		fmt.Fprintln(stderr, "usage: rock-solid ui [--listen host:port [--actions]] [flags]")
		return nil, "", ops.ExitUsage
	}
	listenSet := false
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	if (!listenSet || *actions) && len(u.poll.c.from) == 0 {
		c := &u.poll.c
		u.actions = []string{"--cluster", c.cluster, "--nodes", c.nodes, "--admin-port", c.port, "--kubectl", c.kubectl, "--timeout", c.timeout.String()}
	}
	var tok [16]byte
	_, _ = rand.Read(tok[:])
	u.token = hex.EncodeToString(tok[:])
	return u, *listen, 0
}

// bind is the UI's address on ln, listening at listen, which its hosts become.
func (u *ui) bind(ln net.Listener, listen string) string {
	host, _, _ := net.SplitHostPort(listen)
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	u.hosts = []string{net.JoinHostPort(host, port)}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		u.hosts = append(u.hosts, net.JoinHostPort("localhost", port))
	}
	return u.hosts[0]
}

// runUI is `rock-solid ui`.
func runUI(args []string, stdout, stderr io.Writer) int {
	u, listen, code := newUI(args, stderr)
	if u == nil {
		return code
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Fprintln(stderr, "rock-solid ui:", err)
		return 1
	}
	addr := u.bind(ln, listen)
	u.poll.interval = 2 * time.Second
	go u.poll.run()
	fmt.Fprintf(stdout, "rock-solid ui: open http://%s/?token=%s\n", addr, u.token)
	srv := &http.Server{Handler: u.handler(), ReadHeaderTimeout: 5 * time.Second}
	fmt.Fprintln(stderr, "rock-solid ui:", srv.Serve(ln))
	return 1
}
