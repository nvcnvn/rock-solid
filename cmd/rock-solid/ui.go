package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

//go:embed ui
var uiEmbed embed.FS

var (
	uiFiles, _ = fs.Sub(uiEmbed, "ui")
	uiTemplate = template.Must(template.ParseFS(uiFiles, "index.html"))
)

// uiCSP keeps the page to its own scripts and styles, so a name the cluster reports cannot run as one.
const uiCSP = "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// ui is `rock-solid ui`: the collector read every 2 s, as `status --watch` reads, and its documents
// served to the operator's browser.
type ui struct {
	poll  exporter
	token string
	// cookie names the cookie the page holds the token in, one per port, as cookies ignore ports.
	cookie string
	// hosts are the Host headers the UI answers to, its own address and, bound to loopback, localhost's.
	hosts []string
	// learn is where the Learn links open the posts: the repository at this binary's release.
	learn string
	// actions are the flags an action's command line gets from the UI's own, nil while actions are off.
	actions []string
	// reads are the timeline documents being read.
	reads timelineReads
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
	mux.HandleFunc("GET /api/timeline", u.timeline)
	mux.Handle("GET /app.js", http.FileServerFS(uiFiles))
	mux.Handle("GET /style.css", http.FileServerFS(uiFiles))
	if u.actions != nil {
		mux.HandleFunc("POST /api/action", u.action)
	}
	return u.guard(mux)
}

// guard refuses a request without the token, in its query or the page's cookie, naming another
// host, or sent from another origin, so neither another page in the browser nor a name rebound to
// this address reaches the UI.
func (u *ui) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		token := r.URL.Query().Get("token")
		if c, err := r.Cookie(u.cookie); err == nil && token == "" {
			token = c.Value
		}
		w.Header().Set("Content-Security-Policy", uiCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		switch {
		case !containsFold(u.hosts, r.Host):
			http.Error(w, "this UI answers only at its own address", http.StatusForbidden)
		case origin != "" && !containsFold(u.hosts, strings.TrimPrefix(origin, "http://")):
			http.Error(w, "a request from another origin", http.StatusForbidden)
		case subtle.ConstantTimeCompare([]byte(token), []byte(u.token)) != 1:
			http.Error(w, "the token is missing or wrong: open the URL rock-solid ui printed", http.StatusForbidden)
		default:
			w.Header().Set("Cache-Control", "no-store")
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

// page serves the overview; opened with the token in its URL, it moves the token into a cookie
// scripts cannot read and sends the browser on to the URL without it, so history and a copied
// link never hold it.
func (u *ui) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("token") {
		http.SetCookie(w, &http.Cookie{Name: u.cookie, Value: u.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = uiTemplate.Execute(w, struct {
		Learn   string
		Actions bool
	}{u.learn, u.actions != nil})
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

// explain serves `explain <kind> <name>`'s text of the newest read, or with o=json its document.
func (u *ui) explain(w http.ResponseWriter, r *http.Request) {
	st := u.last()
	if st == nil {
		http.Error(w, "no read of the cluster yet", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	d, err := st.ExplainDoc(q.Get("kind"), q.Get("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("X-Read-At", st.At)
	if q.Get("o") == "json" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(explainJSON(d))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, strings.Join(d.Lines, "\n")+"\n")
}

// actionFlags are the flags a node action takes from the page, each with whether it takes a value;
// where to send it and what to read come from the UI's own flags alone.
var actionFlags = map[string]bool{"for": true, "kube-node": true, "end": false, "force": false, "yes": false, "dry-run": false}

// actionArgs is the arguments of `rock-solid node <action>` that cmd, a node action's command line
// after `rock-solid`, gives, or why the UI refuses it.
func actionArgs(cmd string) ([]string, error) {
	words := strings.Fields(cmd)
	if len(words) < 3 || words[0] != "node" || nodeActions[words[1]] == 0 {
		return nil, errors.New("an action is node maintenance|refill|hold|out-of-service <node> [flags]")
	}
	if _, err := strconv.ParseUint(words[2], 10, 32); err != nil {
		return nil, fmt.Errorf("node %q is not a number", words[2])
	}
	args := slices.Clone(words[1:3])
	for i := 3; i < len(words); i++ {
		name, value, valued := strings.Cut(strings.TrimLeft(words[i], "-"), "=")
		takes, ok := actionFlags[name]
		if !ok || !strings.HasPrefix(words[i], "-") || takes && !valued && i+1 == len(words) {
			return nil, fmt.Errorf("%q: an action from the UI takes -for, -end, -force, -yes, -dry-run and -kube-node alone", words[i])
		}
		args = append(args, words[i])
		if takes && !valued {
			i++
			value = words[i]
			args = append(args, value)
		}
		if takes && strings.HasPrefix(value, "-") {
			return nil, fmt.Errorf("-%s %q: a value from the UI does not start with -", name, value)
		}
	}
	return args, nil
}

// action runs a node action's command line, its form's cmd, as the command line runs it with the
// UI's own --ctl, --group and collector flags and no terminal to confirm on: its answer is the
// command's output and exit code.
func (u *ui) action(w http.ResponseWriter, r *http.Request) {
	args, err := actionArgs(r.FormValue("cmd"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var out bytes.Buffer
	code := runNodeAction(append(args, u.actions...), strings.NewReader(""), &out, &out)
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
	ctls := fs.String("ctl", "", "the control-plane group's voters the node actions go to, as node=host:port, comma-separated; without it the actions are off")
	group := fs.Uint64("group", 1, "the control-plane group's ID")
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
	if (!listenSet || *actions) && len(u.poll.c.from) == 0 && *ctls == "" {
		fmt.Fprintln(stderr, "rock-solid ui: node actions off: no --ctl names the control-plane voters to send them to")
	} else if (!listenSet || *actions) && len(u.poll.c.from) == 0 {
		c := &u.poll.c
		u.actions = []string{"--ctl", *ctls, "--group", strconv.FormatUint(*group, 10),
			"--cluster", c.cluster, "--nodes", c.nodes, "--admin-port", c.port, "--kubectl", c.kubectl, "--timeout", c.timeout.String()}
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
	u.hosts, u.cookie = []string{net.JoinHostPort(host, port)}, "rock-solid-ui-"+port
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
