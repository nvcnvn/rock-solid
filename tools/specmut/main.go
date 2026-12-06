// Command specmut checks that each guard of a TLA+ model's actions is needed: it writes one mutant
// per guard with the guard replaced by TRUE (an IF's condition by TRUE and by FALSE), checks each
// with TLC on the model's ci configurations, and prints a table of verdicts.
//
//	specmut -jar tla2tools.jar [-jobs n] [-workers n] [-heap 2g] [-part k/n] [-limit 600] [-cache dir] [-list] models/<name> [cfg...]
//
// A guard is a conjunct of an action (an operator of action level) that mentions no primed
// variable and is not a guard on constants alone (a rule its negative configurations turn off), an IF's
// condition or a CASE arm's guard in an action; SANY's XML export finds them,
// with their exact source ranges. The cfgs default to the model's ci*.cfg, run cheapest first; a
// mutant is KILLED when TLC reports a violation, ERROR when TLC stops on an evaluation error (the
// guard keeps the spec defined; a full disk or another fault of the machine gives no verdict and is
// not cached), TIMEOUT past three times the configuration's own time (at least
// 60 s, at most -limit), and SURVIVED when every configuration passes. Results are cached under
// the hash of the mutant and the configuration, so a run with another limit or on another machine
// reuses them; a TIMEOUT is reused only under a limit no longer than its own.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type node struct {
	XMLName xml.Name
	Text    string `xml:",chardata"`
	Kids    []node `xml:",any"`
}

func (n *node) kid(name string) *node {
	for i := range n.Kids {
		if n.Kids[i].XMLName.Local == name {
			return &n.Kids[i]
		}
	}
	return nil
}

func (n *node) path(names ...string) *node {
	for _, name := range names {
		if n = n.kid(name); n == nil {
			return nil
		}
	}
	return n
}

func (n *node) has(name string) bool {
	for i := range n.Kids {
		if n.Kids[i].XMLName.Local == name || n.Kids[i].has(name) {
			return true
		}
	}
	return false
}

func (n *node) int(names ...string) int {
	k := n.path(names...)
	if k == nil {
		return -1
	}
	v, _ := strconv.Atoi(strings.TrimSpace(k.Text))
	return v
}

// span is a source range, lines and columns 1-based and inclusive.
type span struct{ l0, c0, l1, c1 int }

func spanOf(n *node) span {
	return span{n.int("location", "line", "begin"), n.int("location", "column", "begin"),
		n.int("location", "line", "end"), n.int("location", "column", "end")}
}

// Mutant replaces one guard of an action by a constant.
type Mutant struct {
	Op   string
	At   span
	With string
	Text string
}

func (m Mutant) Line() int { return m.At.l0 }

type spec struct {
	builtins map[string]string
	src      []string
	module   string
	muts     []Mutant
	seen     map[span]bool
}

// Mutants lists the guards of the actions defined in module's source, given SANY's XML export.
func Mutants(xmlData []byte, module, src string) ([]Mutant, error) {
	var root node
	if err := xml.Unmarshal(xmlData, &root); err != nil {
		return nil, err
	}
	ctx := root.kid("context")
	if ctx == nil {
		return nil, errors.New("no context in SANY's export")
	}
	s := &spec{builtins: map[string]string{}, src: strings.Split(src, "\n"), module: module, seen: map[span]bool{}}
	var defs []*node
	for i := range ctx.Kids {
		e := &ctx.Kids[i]
		uid := strings.TrimSpace(e.kid("UID").Text)
		if b := e.kid("BuiltInKind"); b != nil {
			s.builtins[uid] = strings.TrimSpace(b.kid("uniquename").Text)
		}
		if d := e.kid("UserDefinedOpKind"); d != nil && d.int("level") == 2 && d.kid("body") != nil &&
			strings.TrimSpace(d.path("location", "filename").Text) == module {
			defs = append(defs, d)
		}
	}
	for _, d := range defs {
		name := strings.TrimSpace(d.kid("uniquename").Text)
		for i := range d.kid("body").Kids {
			s.walk(name, &d.kid("body").Kids[i])
		}
	}
	slices.SortFunc(s.muts, func(a, b Mutant) int {
		if a.At.l0 != b.At.l0 {
			return a.At.l0 - b.At.l0
		}
		if a.At.c0 != b.At.c0 {
			return a.At.c0 - b.At.c0
		}
		return strings.Compare(b.With, a.With)
	})
	return s.muts, nil
}

func (s *spec) op(n *node) string {
	if r := n.path("operator", "BuiltInKindRef", "UID"); r != nil {
		return s.builtins[strings.TrimSpace(r.Text)]
	}
	return ""
}

func operands(n *node) []*node {
	o := n.kid("operands")
	if o == nil {
		return nil
	}
	var out []*node
	for i := range o.Kids {
		out = append(out, &o.Kids[i])
	}
	return out
}

func (s *spec) add(op string, n *node, with string) {
	at := spanOf(n)
	if at.l0 < 1 || strings.TrimSpace(n.path("location", "filename").Text) != s.module || s.seen[span{at.l0, at.c0, at.l1, -len(with)}] {
		return
	}
	s.seen[span{at.l0, at.c0, at.l1, -len(with)}] = true
	text := s.src[at.l0-1][at.c0-1:]
	if at.l1 == at.l0 {
		text = s.src[at.l0-1][at.c0-1 : at.c1]
	} else {
		text += " ..."
	}
	s.muts = append(s.muts, Mutant{Op: op, At: at, With: with, Text: strings.Join(strings.Fields(text), " ")})
}

// walk visits an expression of action level, adding a mutant for each guard in it.
func (s *spec) walk(op string, n *node) {
	switch n.XMLName.Local {
	case "LetInNode":
		if b := n.kid("body"); b != nil {
			for i := range b.Kids {
				s.walk(op, &b.Kids[i])
			}
		}
		return
	case "OpApplNode":
	default:
		return
	}
	if n.int("level") != 2 {
		return
	}
	args := operands(n)
	switch s.op(n) {
	case "$ConjList", "\\land":
		for _, a := range args {
			s.conjunct(op, a)
		}
	case "$DisjList", "\\lor", "$BoundedExists", "$UnboundedExists":
		for _, a := range args {
			s.walk(op, a)
		}
	case "$IfThenElse":
		if len(args) == 3 {
			if !isConstant(args[0]) {
				s.add(op, args[0], "TRUE")
				s.add(op, args[0], "FALSE")
			}
			s.walk(op, args[1])
			s.walk(op, args[2])
		}
	case "$Case":
		for _, arm := range args {
			if p := operands(arm); len(p) == 2 {
				if (p[0].XMLName.Local == "OpApplNode" || p[0].XMLName.Local == "LetInNode") && !isConstant(p[0]) {
					s.add(op, p[0], "TRUE")
				}
				s.walk(op, p[1])
			}
		}
	}
}

func (s *spec) conjunct(op string, a *node) {
	if a.XMLName.Local == "OpApplNode" && a.int("level") < 2 {
		if k := s.op(a); k == "$ConjList" || k == "\\land" {
			for _, b := range operands(a) {
				s.conjunct(op, b)
			}
			return
		}
	}
	if a.int("level") >= 0 && a.int("level") < 2 {
		if !isConstant(a) {
			s.add(op, a, "TRUE")
		}
		return
	}
	s.walk(op, a)
}

// isConstant tells a guard on constants alone, such as a rule its negative configurations turn off:
// one of level 0 that names no parameter of its action or bound variable.
func isConstant(n *node) bool {
	return n.int("level") == 0 && !n.has("FormalParamNodeRef")
}

// Apply returns src with m's range replaced by its constant, every other character kept in its
// line and column so that the layout of bulleted lists around it holds.
func Apply(src string, m Mutant) string {
	lines := strings.Split(src, "\n")
	first, last := lines[m.At.l0-1], lines[m.At.l1-1]
	rest := strings.Repeat(" ", m.At.c1) + last[m.At.c1:]
	if m.At.l0 == m.At.l1 {
		repl := first[:m.At.c0-1] + m.With
		return strings.Join(slices.Concat(lines[:m.At.l0-1], []string{repl + pad(len(repl), m.At.c1) + last[m.At.c1:]}, lines[m.At.l1:]), "\n")
	}
	mid := make([]string, m.At.l1-m.At.l0-1)
	return strings.Join(slices.Concat(lines[:m.At.l0-1], []string{first[:m.At.c0-1] + m.With}, mid, []string{rest}, lines[m.At.l1:]), "\n")
}

func pad(have, want int) string {
	return strings.Repeat(" ", max(0, want-have))
}

// Result is one TLC run's verdict.
type Result struct {
	Verdict string // pass, KILLED, ERROR, TIMEOUT, or none when TLC gave no verdict
	Why     string
	Secs    float64
}

var (
	violated = regexp.MustCompile(`(Invariant|Temporal property|Action property) (\S+) (is|was) violated`)
	tlcError = regexp.MustCompile(`(?m)^Error: (.*)$`)
	thrown   = regexp.MustCompile(`The exception was a (\S+)\s*:?\s*(.*)`)
)

// Classify reads a TLC run's output.
func Classify(out string, timedOut bool) Result {
	switch {
	case timedOut:
		return Result{Verdict: "TIMEOUT"}
	case strings.Contains(out, "OutOfMemoryError"):
		return Result{Verdict: "TIMEOUT", Why: "heap"}
	case strings.Contains(out, "Model checking completed. No error has been found."):
		return Result{Verdict: "pass"}
	}
	if m := violated.FindStringSubmatch(out); m != nil {
		return Result{Verdict: "KILLED", Why: m[2]}
	}
	switch {
	case strings.Contains(out, "Temporal properties were violated"):
		return Result{Verdict: "KILLED", Why: "liveness"}
	case strings.Contains(out, "Deadlock reached"):
		return Result{Verdict: "KILLED", Why: "deadlock"}
	}
	// An evaluation error is the guard's finding; a full disk or another fault of the machine
	// is none, and is never cached.
	switch {
	case strings.Contains(out, "when writing the disk") || strings.Contains(out, "No space left"):
		return Result{Verdict: "none", Why: "disk"}
	case strings.Contains(out, "Parsing or semantic analysis failed"):
		return Result{Verdict: "none", Why: "Parsing or semantic analysis failed"}
	case strings.Contains(out, "TLC threw an unexpected exception"):
		m := thrown.FindStringSubmatch(out)
		if m == nil || strings.HasPrefix(m[1], "java.io.") {
			return Result{Verdict: "none", Why: "exception"}
		}
		return Result{Verdict: "ERROR", Why: trim(m[2])}
	}
	why := ""
	if m := tlcError.FindAllStringSubmatch(out, -1); m != nil {
		why = m[len(m)-1][1]
		for _, e := range m {
			if !strings.HasPrefix(e[1], "The behavior up to") && !strings.HasPrefix(e[1], "The error occurred") {
				why = e[1]
				break
			}
		}
	}
	if why == "" {
		return Result{Verdict: "none", Why: "unknown"}
	}
	return Result{Verdict: "ERROR", Why: trim(why)}
}

func trim(why string) string {
	if len(why) > 80 {
		return why[:80]
	}
	return why
}

type runner struct {
	jar, heap, cache, dir, module string
	workers, part, parts          int
	limit                         time.Duration
	files                         map[string]string
	stop                          context.Context
}

func (r *runner) run(text, cfg string, limit time.Duration) (Result, error) {
	cfg = strings.TrimSuffix(cfg, ".cfg") + ".cfg"
	key := text + "\x00" + r.files[cfg] + "\x00" + filepath.Base(r.jar)
	if r.workers != 1 {
		key += fmt.Sprintf("\x00%d", r.workers)
	}
	h := sha256.Sum256([]byte(key))
	file := filepath.Join(r.cache, hex.EncodeToString(h[:]))
	if b, err := os.ReadFile(file); err == nil {
		if res, ok := cached(string(b), limit); ok {
			return res, nil
		}
	}
	tmp, err := os.MkdirTemp("", "specmut")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	for name, body := range r.files {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(body), 0o644); err != nil {
			return Result{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, r.module+".tla"), []byte(text), 0o644); err != nil {
		return Result{}, err
	}
	var res Result
	var out []byte
	// TLC runs started together sometimes fail to look up a standard module; such a run is
	// repeated, as the same spec parses on its own.
	for range 3 {
		ctx, cancel := context.WithTimeout(r.stop, limit)
		cmd := exec.CommandContext(ctx, "java", "-Xmx"+r.heap, "-XX:+UseParallelGC", "-cp", r.jar, "tlc2.TLC",
			"-workers", strconv.Itoa(r.workers), "-metadir", filepath.Join(tmp, "meta"), "-config", cfg, r.module+".tla")
		cmd.Dir = tmp
		start := time.Now()
		out, _ = cmd.CombinedOutput()
		res = Classify(string(out), ctx.Err() != nil)
		res.Secs = time.Since(start).Seconds()
		cancel()
		if r.stop.Err() != nil {
			return res, errInterrupted
		}
		if !strings.Contains(res.Why, "Parsing or semantic analysis failed") {
			break
		}
	}
	if res.Verdict == "none" {
		return res, fmt.Errorf("%s: TLC gave no verdict:\n%s", cfg, out)
	}
	_ = os.WriteFile(file, fmt.Appendf(nil, "%s\t%.1f\t%s\n", res.Verdict, res.Secs, res.Why), 0o644)
	return res, nil
}

// cached reads a cached result. Only a TIMEOUT depends on the limit: one cut short of limit is run
// again. An ERROR cached before an evaluation error was told from a machine's fault is run again.
func cached(entry string, limit time.Duration) (Result, bool) {
	f := strings.SplitN(entry, "\t", 3)
	if len(f) != 3 {
		return Result{}, false
	}
	secs, _ := strconv.ParseFloat(f[1], 64)
	res := Result{Verdict: f[0], Secs: secs, Why: strings.TrimSpace(f[2])}
	if res.Verdict == "ERROR" && (res.Why == "TLC threw an unexpected exception." || strings.Contains(res.Why, "writing the disk")) {
		return res, false
	}
	return res, res.Verdict != "TIMEOUT" || secs >= limit.Seconds()-1
}

// errInterrupted ends a run stopped by a signal, whose cut-short TLC runs are not cached.
var errInterrupted = errors.New("interrupted")

func (r *runner) mutantLimit(base float64) time.Duration {
	return min(r.limit, max(60*time.Second, time.Duration(3*base*float64(time.Second))))
}

func main() {
	jar := flag.String("jar", "", "tla2tools.jar")
	jobs := flag.Int("jobs", 1, "TLC runs at once")
	workers := flag.Int("workers", 1, "each TLC run's workers")
	heap := flag.String("heap", "2g", "each TLC run's heap")
	limit := flag.Int("limit", 600, "seconds a configuration may take on a mutant")
	cacheDir := flag.String("cache", filepath.Join(os.Getenv("HOME"), ".cache/rock-solid/specmut"), "result cache")
	list := flag.Bool("list", false, "list the mutants and exit")
	part := flag.String("part", "1/1", "run only part k of n of the mutants, every n-th from the k-th, to split a run across machines")
	flag.Parse()
	if flag.NArg() < 1 || *jar == "" {
		flag.Usage()
		os.Exit(2)
	}
	var k, n int
	if _, err := fmt.Sscanf(*part, "%d/%d", &k, &n); err != nil || k < 1 || k > n {
		fmt.Fprintln(os.Stderr, "specmut: -part must be k/n with 1 <= k <= n")
		os.Exit(2)
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	r := &runner{stop: stop, part: k - 1, parts: n, jar: *jar, heap: *heap, cache: *cacheDir, workers: *workers, limit: time.Duration(*limit) * time.Second, files: map[string]string{}}
	if err := run(r, flag.Arg(0), flag.Args()[1:], *jobs, *list); err != nil {
		fmt.Fprintln(os.Stderr, "specmut:", err)
		os.Exit(1)
	}
}

func run(r *runner, dir string, cfgs []string, jobs int, list bool) error {
	jar, limit := r.jar, r.limit
	module := filepath.Base(dir)
	srcBytes, err := os.ReadFile(filepath.Join(dir, module+".tla"))
	if err != nil {
		return err
	}
	src := string(srcBytes)
	sany := exec.Command("java", "-cp", jar, "tla2sany.xml.XMLExporter", "-o", module+".tla")
	sany.Dir = dir
	var xmlOut, xmlErr bytes.Buffer
	sany.Stdout, sany.Stderr = &xmlOut, &xmlErr
	if err := sany.Run(); err != nil {
		return fmt.Errorf("SANY: %v\n%s", err, xmlErr.String())
	}
	all, err := Mutants(xmlOut.Bytes(), module, src)
	if err != nil {
		return err
	}
	var muts []Mutant
	for i, m := range all {
		if i%r.parts == r.part {
			muts = append(muts, m)
		}
	}
	if list {
		for _, m := range muts {
			fmt.Printf("%s\t%s.tla:%d\t%s\t-> %s\n", m.Op, module, m.Line(), m.Text, m.With)
		}
		return nil
	}
	if len(cfgs) == 0 {
		cfgs, _ = filepath.Glob(filepath.Join(dir, "ci*.cfg"))
		for i := range cfgs {
			cfgs[i] = filepath.Base(cfgs[i])
		}
	}
	r.dir, r.module = dir, module
	if err := os.MkdirAll(r.cache, 0o755); err != nil {
		return err
	}
	others, _ := filepath.Glob(filepath.Join(dir, "*.cfg"))
	for _, f := range others {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		r.files[filepath.Base(f)] = string(b)
	}
	for i, cfg := range cfgs {
		cfgs[i] = strings.TrimSuffix(cfg, ".cfg") + ".cfg"
		if _, ok := r.files[cfgs[i]]; !ok {
			return fmt.Errorf("no configuration %s in %s", cfgs[i], dir)
		}
	}

	base := map[string]float64{}
	var mu sync.Mutex
	var firstErr error
	parallel(len(cfgs), jobs, func(i int) {
		res, err := r.run(src, cfgs[i], limit)
		mu.Lock()
		defer mu.Unlock()
		if err == nil && res.Verdict != "pass" {
			err = fmt.Errorf("%s fails unmutated: %s %s", cfgs[i], res.Verdict, res.Why)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		base[cfgs[i]] = res.Secs
		fmt.Fprintf(os.Stderr, "baseline %s: %.0fs\n", cfgs[i], res.Secs)
	})
	if firstErr != nil {
		return firstErr
	}
	slices.SortFunc(cfgs, func(a, b string) int { return int(base[a]*1000) - int(base[b]*1000) })

	type row struct {
		res Result
		cfg string
	}
	rows := make([]row, len(muts))
	parallel(len(muts), jobs, func(i int) {
		text := Apply(src, muts[i])
		rw := row{res: Result{Verdict: "SURVIVED"}}
		for _, cfg := range cfgs {
			res, err := r.run(text, cfg, r.mutantLimit(base[cfg]))
			if errors.Is(err, errInterrupted) {
				return
			}
			if err != nil {
				res = Result{Verdict: "ERROR", Why: "no verdict"}
				fmt.Fprintln(os.Stderr, err)
			}
			rw.res.Secs += res.Secs
			if res.Verdict != "pass" {
				rw = row{res: Result{Verdict: res.Verdict, Why: res.Why, Secs: rw.res.Secs}, cfg: cfg}
				break
			}
		}
		mu.Lock()
		rows[i] = rw
		fmt.Fprintf(os.Stderr, "%d/%d %s %s:%d %s\n", i+1, len(muts), rw.res.Verdict, module, muts[i].Line(), muts[i].Op)
		mu.Unlock()
	})

	if r.stop.Err() != nil {
		return errInterrupted
	}
	counts := map[string]int{}
	fmt.Printf("## %s: %d mutants on %s\n\n", module, len(muts), strings.Join(cfgs, " "))
	fmt.Println("| Action | Guard | Mutant | Verdict | By | Configuration | s |")
	fmt.Println("| --- | --- | --- | --- | --- | --- | --- |")
	for i, m := range muts {
		rw := rows[i]
		counts[rw.res.Verdict]++
		fmt.Printf("| %s | %s.tla:%d | `%s` -> %s | %s | %s | %s | %.0f |\n", m.Op, module, m.Line(),
			strings.ReplaceAll(m.Text, "|", "\\|"), m.With, rw.res.Verdict, strings.ReplaceAll(rw.res.Why, "|", "\\|"), rw.cfg, rw.res.Secs)
	}
	fmt.Printf("\nKILLED %d, ERROR %d, SURVIVED %d, TIMEOUT %d\n", counts["KILLED"], counts["ERROR"], counts["SURVIVED"], counts["TIMEOUT"])
	crossCheck(r.files, cfgs, muts, func(i int) string { return rows[i].res.Verdict })
	return nil
}

// crossCheck prints, for each negative configuration, the mutants whose guard names a rule constant
// it turns off (TRUE in a configuration run, FALSE in it), so the rules the hand-picked negatives
// remove can be read beside their mutants' verdicts.
func crossCheck(files map[string]string, cfgs []string, muts []Mutant, verdict func(int) string) {
	on := map[string]bool{}
	for _, cfg := range cfgs {
		for _, c := range constant(files[cfg], "TRUE") {
			on[c] = true
		}
	}
	var negs []string
	for name := range files {
		if strings.HasPrefix(name, "neg-") {
			negs = append(negs, name)
		}
	}
	slices.Sort(negs)
	fmt.Println("\n| Negative | Constant off | Guard mutants (line verdict) |")
	fmt.Println("| --- | --- | --- |")
	for _, f := range negs {
		for _, c := range constant(files[f], "FALSE") {
			if !on[c] {
				continue
			}
			word := regexp.MustCompile(`\b` + c + `\b`)
			var hits []string
			for i, m := range muts {
				if word.MatchString(m.Text) {
					hits = append(hits, fmt.Sprintf("%d %s", m.Line(), verdict(i)))
				}
			}
			if len(hits) == 0 {
				hits = []string{"none"}
			}
			fmt.Printf("| %s | %s | %s |\n", f, c, strings.Join(hits, ", "))
		}
	}
}

func constant(cfg, value string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^\s*(\w+)\s*=\s*`+value+`\s*$`).FindAllStringSubmatch(cfg, -1) {
		out = append(out, m[1])
	}
	return out
}

func parallel(n, jobs int, f func(int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for range max(1, jobs) {
		wg.Go(func() {
			for i := range next {
				f(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}
