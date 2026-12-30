package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// collector is the I/O of `rock-solid status` and `explain`: it reads every node it finds from its
// seeds, and Kubernetes through kubectl, and hands what it read to ops.
type collector struct {
	cluster, nodes, port, kubectl string
	// config is the directory the saved node list lives under, "" for $XDG_CONFIG_HOME or ~/.config.
	config  string
	timeout time.Duration
	// seeds are admin addresses read beside the saved list and Kubernetes', such as an admin command's voters.
	seeds []string
	// noLeader is when this collector first read the control plane without a leader, zero while it has one;
	// leaderless when it first read each metadata group without one while a majority of its voters was up.
	noLeader   time.Time
	leaderless map[uint64]time.Time
	// unanswered is when each node that should be up and does not answer first did not.
	unanswered map[uint32]core.Tick
	// clock and sleep stand in for time.Now and time.Sleep, nil for those; clockMu serializes the
	// clock's calls from the reads at once.
	clock   func() time.Time
	sleep   func(time.Duration)
	clockMu sync.Mutex
	// start is the instant reads are timed from; audited is the last read's audit, whose failures
	// the next read confirms, and last its reads.
	start   time.Time
	audited *ops.Audit
	last    []ops.Read
	// from are the directories of saved answers read in place of a cluster, oldest first, the
	// next read taking the next, and fromDir the last read's.
	from    []savedDir
	fromDir savedDir
}

// maxSavedBundle is the most bytes of a support bundle's tar.gz the UI keeps in memory: the facts,
// recorder trace files and Kubernetes events it reads over --from.
const maxSavedBundle = 4 << 30

// savedDir is a directory of saved answers and the modification time of its newest file.
type savedDir struct {
	dir string
	at  time.Time
	// files are a support bundle's files by path, read from its tar.gz; nil for a directory.
	files map[string][]byte
}

// read is the file at path name in d, a bundle's tar.gz or a directory.
func (d savedDir) read(name string) ([]byte, error) {
	if d.files == nil {
		return os.ReadFile(filepath.Join(d.dir, name))
	}
	if b, ok := d.files[filepath.ToSlash(name)]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("%s holds no %s", d.dir, name)
}

func (c *collector) tick(t time.Time) core.Tick { return core.Tick(t.Sub(c.start) / time.Microsecond) }

// timed is read, with when it was sent and answered on the clock discover started.
func (c *collector) timed(addr, loop string) ops.Read {
	sent := c.now()
	r := c.read(addr, loop)
	r.Sent, r.Got = c.tick(sent), c.tick(c.now())
	if r.Facts != nil {
		r.Node = r.Facts.Node.ID
	}
	return r
}

// audit checks reads against the last read's, and returns the violations of the last audit's
// failures that this one shows again from the same runs, as `rock-solid audit` confirms one: a
// one-shot read confirms none.
func (c *collector) audit(at time.Time, reads []ops.Read) []ops.Violation {
	au := ops.NewAudit(c.cluster, at, c.last, reads, ops.AnswerAge)
	var vs []ops.Violation
	if c.audited != nil {
		c.audited.Confirm(au)
		vs = c.audited.Violations()
	}
	c.audited, c.last = au, reads
	return vs
}

func (c *collector) now() time.Time {
	if c.clock == nil && len(c.from) > 0 {
		return c.fromDir.at
	}
	if c.clock == nil {
		return time.Now()
	}
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.clock()
}

func (c *collector) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.cluster, "cluster", "default", "the cluster's name, which names its saved node list")
	fs.StringVar(&c.nodes, "nodes", "", "comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes")
	fs.StringVar(&c.port, "admin-port", "9400", "the admin port of a seed given without one")
	fs.StringVar(&c.kubectl, "kubectl", "kubectl", "the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes")
	fs.DurationVar(&c.timeout, "timeout", 3*time.Second, "how long to wait for each node")
	fs.Func("from", "read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out", func(s string) error {
		c.from = nil
		for _, dir := range strings.Split(s, ",") {
			d := savedDir{dir: dir}
			if strings.HasSuffix(dir, ".tar.gz") {
				var err error
				if d.files, err = readBundle(dir, func(name string) bool {
					return name == "manifest.json" || path.Base(name) == "facts.json" || timelineFile(name)
				}, maxSavedBundle); err != nil {
					return err
				}
			} else {
				ents, err := os.ReadDir(dir)
				if err != nil {
					return err
				}
				for _, e := range ents {
					if info, err := e.Info(); err == nil && !e.IsDir() && !info.ModTime().Before(d.at) {
						d.at = info.ModTime()
					}
				}
			}
			var man ops.BundleManifest
			if b, err := d.read("manifest.json"); err == nil && json.Unmarshal(b, &man) == nil {
				if made, err := time.Parse(time.RFC3339, man.Made); err == nil {
					d.at = made
				}
			}
			if d.at.IsZero() {
				return fmt.Errorf("%s holds no saved answer", dir)
			}
			c.from = append(c.from, d)
		}
		slices.SortStableFunc(c.from, func(a, b savedDir) int { return a.at.Compare(b.at) })
		return nil
	})
}

// saved is the next directory of saved answers as reads, and the time of its newest file. A file
// that does not decode, or a node-<id>.down, is a read of node <id> with its error. A support
// bundle's directory, one holding manifest.json, gives each node's nodes/<id>/facts.json, and a
// node the bundle's collector could not read the error it got.
func (c *collector) saved() []ops.Read {
	d := c.from[0]
	if len(c.from) > 1 {
		c.from = c.from[1:]
	}
	c.fromDir = d
	if b, err := d.read("manifest.json"); err == nil {
		return bundleReads(d, b)
	}
	ents, err := os.ReadDir(d.dir)
	if err != nil {
		return []ops.Read{{Addr: d.dir, Err: err.Error()}}
	}
	var reads []ops.Read
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		var node uint32
		fmt.Sscanf(e.Name(), "node-%d.", &node)
		p := filepath.Join(d.dir, e.Name())
		b, err := os.ReadFile(p)
		if err == nil && strings.HasSuffix(e.Name(), ".down") {
			b, err = nil, errors.New(strings.TrimSpace(string(b)))
		}
		reads = append(reads, savedRead(p, node, b, err))
	}
	return reads
}

func bundleReads(d savedDir, manifest []byte) []ops.Read {
	var man ops.BundleManifest
	if err := json.Unmarshal(manifest, &man); err != nil {
		return []ops.Read{{Addr: filepath.Join(d.dir, "manifest.json"), Err: err.Error()}}
	}
	var reads []ops.Read
	for _, n := range man.Nodes {
		if n.Dir == "" {
			reads = append(reads, ops.Read{Addr: n.Addr, Node: n.Node, Err: n.Error})
			continue
		}
		if !filepath.IsLocal(n.Dir) {
			reads = append(reads, ops.Read{Addr: n.Addr, Node: n.Node, Err: fmt.Sprintf("the manifest's directory %q is outside the bundle", n.Dir)})
			continue
		}
		b, err := d.read(filepath.Join(n.Dir, "facts.json"))
		reads = append(reads, savedRead(filepath.Join(d.dir, n.Dir, "facts.json"), n.Node, b, err))
	}
	return reads
}

// savedRead is the read of node's saved answer b at p, or of err, its reading's error.
func savedRead(p string, node uint32, b []byte, err error) ops.Read {
	r := ops.Read{Addr: p, Node: node}
	var f ops.Facts
	if err == nil {
		f, err = ops.DecodeFacts(b)
	}
	if err != nil {
		r.Err, r.Answered, r.Body = err.Error(), b != nil, b
		return r
	}
	r.Facts, r.Body, r.Node, r.LoopPort, r.AdminPort = &f, b, f.Node.ID, true, true
	return r
}

func (c *collector) savedPath() string {
	dir := c.config
	if dir == "" {
		dir = os.Getenv("XDG_CONFIG_HOME")
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "rock-solid", c.cluster+".json")
}

// kube is what kubectl gives, or nil and why: with --kubectl none, without kubectl or with the
// API down. Over saved answers it is what kubectl gave of nodes, pods and persistent volumes,
// saved beside them as kube/Node.json, kube/Pod.json and kube/PersistentVolume.json, when all three are.
func (c *collector) kube() (*ops.Kube, string) {
	if len(c.from) > 0 {
		var out [3][]byte
		for i, kind := range []string{"Node", "Pod", "PersistentVolume"} {
			b, err := c.from[0].read("kube/" + kind + ".json")
			if err != nil {
				return nil, "read from saved answers, not a cluster"
			}
			out[i] = b
		}
		k, err := ops.DecodeKube(out[0], out[1], out[2])
		if err != nil {
			return nil, "saved Kubernetes answers unread (" + err.Error() + ")"
		}
		return k, ""
	}
	if c.kubectl == "none" {
		return nil, "not on Kubernetes"
	}
	var out [3][]byte
	for i, what := range [][]string{{"nodes"}, {"pods", "-A"}, {"pv"}} {
		b, err := c.kubeGet(what...)
		if err != nil {
			return nil, "no Kubernetes read (kubectl: " + kubectlErr(err) + ")"
		}
		out[i] = b
	}
	k, err := ops.DecodeKube(out[0], out[1], out[2])
	if err != nil {
		return nil, "no Kubernetes read (" + err.Error() + ")"
	}
	b, err := c.kubeGet("volumeattachments")
	if err == nil {
		k.Attachments, err = ops.DecodeAttachments(b)
	}
	if err != nil {
		k.AttachmentsErr = "kubectl get volumeattachments: " + kubectlErr(err)
	}
	b, err = c.kubeGet("controllerrevisions", "-A")
	if err == nil {
		k.Revisions, err = ops.DecodeRevisions(b)
	}
	if err != nil {
		k.RevisionsErr = "kubectl get controllerrevisions: " + kubectlErr(err)
	}
	return k, ""
}

func (c *collector) kubeGet(what ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, c.kubectl, append(append([]string{"get"}, what...), "-o", "json")...).Output()
}

// kubectlErr is err with the first line kubectl wrote to stderr, which says why.
func kubectlErr(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if line, _, _ := strings.Cut(strings.TrimSpace(string(ee.Stderr)), "\n"); line != "" {
			return err.Error() + ": " + line
		}
	}
	return err.Error()
}

const maxAnswer = 64 << 20

// read is one node's answer to GET /facts, or which of its ports accept a connection.
func (c *collector) read(addr, loop string) ops.Read {
	r := ops.Read{Addr: addr}
	cl := http.Client{Timeout: c.timeout}
	resp, err := cl.Get("http://" + addr + "/facts")
	if err == nil {
		var b []byte
		b, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
		resp.Body.Close()
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("%s answered %s", addr, resp.Status)
		}
		if err == nil {
			var f ops.Facts
			if f, err = ops.DecodeFacts(b); err == nil {
				r.Facts, r.Body, r.LoopPort, r.AdminPort = &f, b, true, true
				return r
			}
			if len(b) == maxAnswer {
				err = fmt.Errorf("its answer is cut at the %d MiB this collector reads: %w", maxAnswer>>20, err)
			}
			r.Answered, r.Body = true, b
		}
	}
	r.Err = err.Error()
	dials := func(a string) bool {
		if a == "" {
			return false
		}
		conn, err := net.DialTimeout("tcp", a, time.Second)
		if err == nil {
			conn.Close()
		}
		return err == nil
	}
	r.AdminPort, r.LoopPort = dials(addr), dials(loop)
	return r
}

// collect reads the cluster once and computes its status.
func (c *collector) collect() *ops.Status {
	in := c.input(c.kube())
	st := ops.Assess(&in)
	if g := st.Groups[0]; g.Leader != 0 || g.Up == 0 {
		c.noLeader = time.Time{}
	} else if c.noLeader.IsZero() {
		c.noLeader = in.At
	}
	since := c.leaderless
	c.leaderless = map[uint64]time.Time{}
	for _, g := range st.Groups {
		if g.Leaderless() {
			t, ok := since[g.Group]
			if !ok {
				t = in.At
			}
			c.leaderless[g.Group] = t
			in.Leaderless = append(in.Leaderless, ops.Leaderless{Group: g.Group, For: in.At.Sub(t)})
		}
	}
	last := c.unanswered
	c.unanswered = map[uint32]core.Tick{}
	if !in.Saved {
		for _, node := range st.Silent() {
			t, ok := last[node]
			if !ok {
				t = c.tick(in.At)
			}
			c.unanswered[node] = t
			in.Unanswered = append(in.Unanswered, ops.Unanswered{Node: node, Since: t})
		}
	}
	if c.noLeader.IsZero() && len(in.Leaderless)+len(in.Unanswered) == 0 {
		return st
	}
	if !c.noLeader.IsZero() {
		in.NoLeaderFor = in.At.Sub(c.noLeader)
	}
	return ops.Assess(&in)
}

// input reads every node it finds from its seeds and k's hosts once, beside k or why it is nil.
func (c *collector) input(k *ops.Kube, why string) ops.Input {
	reads := c.discover(k)
	at := c.now()
	_, err := os.Stat(c.upgradePath())
	return ops.Input{Cluster: c.cluster, At: at, Reads: reads, Kube: k, KubeErr: why, Violations: c.audit(at, reads), Upgrading: err == nil, Saved: len(c.from) > 0}
}

// discover reads every node it finds from its seeds, the saved list and k's hosts, and saves the
// list once it found them all.
func (c *collector) discover(k *ops.Kube) []ops.Read {
	if len(c.from) > 0 {
		c.start = time.Unix(0, 0)
		reads := c.saved()
		for i := range reads {
			reads[i].Sent, reads[i].Got = c.tick(c.fromDir.at), c.tick(c.fromDir.at)
		}
		return reads
	}
	if c.start.IsZero() {
		c.start = c.now()
	}
	var saved []string
	if b, err := os.ReadFile(c.savedPath()); err == nil {
		if s, err := ops.DecodeSaved(b); err == nil {
			saved = s.Nodes
		}
	}
	hosts := slices.Clone(c.seeds)
	if k != nil {
		hosts = append(hosts, k.Hosts()...)
	}
	d := ops.NewDiscovery(ops.Seeds(c.nodes, os.Getenv("ROCK_SOLID_NODES"), saved, hosts), c.port)
	for next := d.Next(); len(next) > 0; next = d.Next() {
		reads := make([]ops.Read, len(next))
		var wg sync.WaitGroup
		for i, a := range next {
			wg.Go(func() { reads[i] = c.timed(a, d.LoopAddr(a)) })
		}
		wg.Wait()
		for _, r := range reads {
			d.Took(r)
		}
	}
	if d.Full() {
		if b, err := json.Marshal(d.Saved(saved)); err == nil && os.MkdirAll(filepath.Dir(c.savedPath()), 0o755) == nil {
			_ = os.WriteFile(c.savedPath(), b, 0o644)
		}
	}
	return d.Reads()
}

// collectOnce is a one-shot read: a control plane, or a metadata group with a majority up, read
// without a leader is read again after a failover, since no node reports how long its group has had none; so is a cluster
// that only a node's missing answer keeps from Healthy, since by then the leader hears the node or counts it down.
func (c *collector) collectOnce() *ops.Status {
	st := c.collect()
	if !c.noLeader.IsZero() || len(c.leaderless) > 0 || st.OnlySilent() {
		c.wait(ops.Failover)
		st = c.collect()
	}
	return st
}

func (c *collector) wait(d time.Duration) {
	switch {
	case len(c.from) > 0:
	case c.sleep == nil:
		time.Sleep(d)
	default:
		c.sleep(d)
	}
}

// runStatus is `rock-solid status [mounts] [flags]`: its exit code is the state, 64 for a command
// line it cannot parse.
func runStatus(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := newFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.flags(fs)
	out := fs.String("o", "text", "the output: text or json")
	watch := fs.Bool("watch", false, "redraw every 2 s, with a line per change of state; with -o json, a document per line")
	pos, err := parseAnyOrder(fs, args)
	mounts := len(pos) == 1 && pos[0] == "mounts"
	if err != nil || len(pos) != 0 && !mounts || *out != "text" && *out != "json" {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid status [mounts] [-o text|json] [--watch] [flags]")
		}
		return ops.ExitUsage
	}
	print := func(st *ops.Status) {
		switch {
		case *out == "json":
			_, _ = stdout.Write(statusJSON(st))
		case mounts:
			fmt.Fprint(stdout, st.MountsText())
		default:
			fmt.Fprint(stdout, st.Text())
		}
	}
	if !*watch {
		st := c.collectOnce()
		print(st)
		return int(st.State)
	}
	text := (*ops.Status).Text
	if mounts {
		text = (*ops.Status).MountsText
	}
	redraw(stdout, *out == "json", c.collect, text, func(st *ops.Status) string { return st.At }, changes)
	return 0
}

// statusJSON is `status -o json`'s document of st, which the UI serves too.
func statusJSON(st *ops.Status) []byte {
	b, _ := json.MarshalIndent(st, "", "  ")
	return append(b, '\n')
}

// explainJSON is `explain -o json`'s document d, which the UI serves too.
func explainJSON(d *ops.ExplainDoc) []byte {
	b, _ := json.MarshalIndent(d, "", "  ")
	return append(b, '\n')
}

// parseAnyOrder parses args with flags before, between or after the arguments, and returns the arguments; a -- ends the flags.
func parseAnyOrder(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			return pos, nil
		}
		pos, args = append(pos, rest[0]), rest[1:]
	}
}

// redraw reads every 2 s for good: with asJSON it prints a document per read, otherwise the first
// read's text, then a line per change, each after the time of the read that saw it.
func redraw[T any](stdout io.Writer, asJSON bool, read func() T, text func(T) string, at func(T) string, changes func(was, now T) []string) {
	v := read()
	if asJSON {
		for enc := json.NewEncoder(stdout); ; v = read() {
			_ = enc.Encode(v)
			time.Sleep(2 * time.Second)
		}
	}
	fmt.Fprint(stdout, text(v))
	for {
		time.Sleep(2 * time.Second)
		next := read()
		for _, l := range changes(v, next) {
			fmt.Fprintf(stdout, "%s  %s\n", at(next), l)
		}
		v = next
	}
}

// changes is a line per change between two statuses: the state, and each item that came or went.
func changes(was, now *ops.Status) []string {
	var out []string
	if was.State != now.State {
		out = append(out, fmt.Sprintf("%s: %s", now.Name, now.Summary))
	}
	texts := func(its []ops.Item) []string {
		var t []string
		for _, it := range its {
			t = append(t, it.Text)
		}
		return t
	}
	w, n := texts(was.Now), texts(now.Now)
	for _, t := range n {
		if !slices.Contains(w, t) {
			out = append(out, t)
		}
	}
	for _, t := range w {
		if !slices.Contains(n, t) {
			out = append(out, "no longer: "+t)
		}
	}
	return out
}

// runExplain is `rock-solid explain pg|pool|mount|node|disk|group|volume <name> [-o text|json] [flags]`.
func runExplain(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := newFlagSet("explain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.flags(fs)
	out := fs.String("o", "text", "the output: text, or json, a rock-solid.io/explain/v1 document with the text's lines and the status object behind them")
	pos, err := parseAnyOrder(fs, args)
	if err != nil || len(pos) != 2 || *out != "text" && *out != "json" {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid explain pg|pool|mount|node|disk|group|volume <name> [-o text|json] [flags]")
		}
		return ops.ExitUsage
	}
	kind, name := pos[0], pos[1]
	st := c.collectOnce()
	s, err := st.Explain(kind, name)
	if err == nil && *out == "json" {
		d, _ := st.ExplainDoc(kind, name)
		s = string(explainJSON(d))
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, ops.ErrExplain) && !slices.Contains([]string{"pg", "pool", "mount", "node", "disk", "group", "volume"}, kind) {
			return ops.ExitUsage
		}
		return 1
	}
	fmt.Fprint(stdout, s)
	return 0
}
