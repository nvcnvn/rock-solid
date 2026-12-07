// Command gomut measures whether a package's tests catch planted bugs: it writes one mutant per site
// of the package's code, runs on each the package's tests outside scripts/seeds.sh's list at their own
// seeds, then its seeded tests over their per-commit seed counts, and prints a table of verdicts.
// Tests named after the package run alone, a seeded one over its per-commit seeds and any other at
// its own.
//
//	gomut [-jobs n] [-limit 600] [-part k/n] [-sites regexp] [-cache dir] [-list] <package dir> [test ...]
//
// The operators: a comparison flipped (< and <=, > and >=, == and !=); an if's condition replaced by
// true, or each conjunct of an && by true, each disjunct of an || by false; the return, break or
// continue that ends an if's body deleted; a slice bound moved by one; a call whose result is not
// used deleted. A site that mentions a plant (a test-only bug switch) is skipped: the seeded tests
// run with every plant off, so its mutant is the same program. -sites keeps the sites whose
// "file.go:Func" matches. A planted-bug test (TestPlanted…) never runs: it expects a failure under a
// plant, so its outcome says nothing of a mutant. The unit tests run first, -jobs at a time in one
// process that stops at the first failure, then the seeded tests cheapest first, each split across
// -jobs processes; a mutant stops at the first that fails. A mutant is KILLED when a test fails, even
// if another hangs, BUILD when it does not compile (not counted), TIMEOUT past three times the test's
// unmutated time (at least 60 s, at most -limit) with no test failed, and SURVIVED when every test
// passes. A test or build process ended by a signal gives no
// verdict and stops the run. Results are cached under the checkout's commit, the site, the operator
// and the test with its seed count; a checkout with changes caches nothing.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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

// Mutant replaces the source bytes [Off, End) of File by With.
type Mutant struct {
	File, Func, Op, Text, With string
	Line, Off, End             int
}

// Mutants lists the mutants of the Go source src of file, keeping those whose "file:Func" matches
// sites (nil keeps all).
func Mutants(file string, src []byte, sites *regexp.Regexp) ([]Mutant, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return nil, err
	}
	var muts []Mutant
	base := filepath.Base(file)
	text := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || sites != nil && !sites.MatchString(base+":"+fn.Name.Name) {
			continue
		}
		add := func(op string, at ast.Node, from, to token.Pos, with string) {
			t := text(at)
			if strings.Contains(strings.ToLower(t), "plant") {
				return
			}
			if i := strings.IndexByte(t, '\n'); i >= 0 {
				t = t[:i] + " …"
			}
			muts = append(muts, Mutant{File: base, Func: fn.Name.Name, Op: op, Text: t, With: with,
				Line: fset.Position(at.Pos()).Line, Off: fset.Position(from).Offset, End: fset.Position(to).Offset})
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if to, ok := flips[n.Op]; ok {
					add(n.Op.String()+" to "+to.String(), n, n.OpPos, n.OpPos+token.Pos(len(n.Op.String())), to.String())
				}
			case *ast.IfStmt:
				switch parts, op := chain(n.Cond); op {
				case token.LAND, token.LOR:
					with := map[token.Token]string{token.LAND: "true", token.LOR: "false"}[op]
					for _, p := range parts {
						add(op.String()+" term to "+with, p, p.Pos(), p.End(), with)
					}
				default:
					add("condition to true", n.Cond, n.Cond.Pos(), n.Cond.End(), "true")
				}
				if k := len(n.Body.List); k > 0 {
					switch last := n.Body.List[k-1].(type) {
					case *ast.ReturnStmt:
						add("drop return", last, last.Pos(), last.End(), "")
					case *ast.BranchStmt:
						if last.Tok == token.BREAK || last.Tok == token.CONTINUE {
							add("drop "+last.Tok.String(), last, last.Pos(), last.End(), "")
						}
					}
				}
			case *ast.SliceExpr:
				if n.Low != nil {
					add("low bound +1", n.Low, n.Low.Pos(), n.Low.End(), "("+text(n.Low)+")+1")
				}
				if n.High != nil {
					add("high bound -1", n.High, n.High.Pos(), n.High.End(), "("+text(n.High)+")-1")
				}
			case *ast.ExprStmt:
				if c, ok := n.X.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); !ok || id.Name != "panic" {
						add("drop call", n, n.Pos(), n.End(), "")
					}
				}
			}
			return true
		})
	}
	slices.SortStableFunc(muts, func(a, b Mutant) int { return a.Off - b.Off })
	return muts, nil
}

var flips = map[token.Token]token.Token{
	token.LSS: token.LEQ, token.LEQ: token.LSS, token.GTR: token.GEQ, token.GEQ: token.GTR,
	token.EQL: token.NEQ, token.NEQ: token.EQL,
}

// chain splits e into the terms of its top-level && or || chain, and names which; a single term
// gives token.ILLEGAL.
func chain(e ast.Expr) ([]ast.Expr, token.Token) {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.LAND && b.Op != token.LOR {
		return []ast.Expr{e}, token.ILLEGAL
	}
	var terms []ast.Expr
	var walk func(e ast.Expr)
	walk = func(e ast.Expr) {
		if c, ok := e.(*ast.BinaryExpr); ok && c.Op == b.Op {
			walk(c.X)
			walk(c.Y)
			return
		}
		terms = append(terms, e)
	}
	walk(b)
	return terms, b.Op
}

// Apply is src with m's bytes replaced.
func Apply(src []byte, m Mutant) []byte {
	return slices.Concat(src[:m.Off], []byte(m.With), src[m.End:])
}

// Seeded is a test and its per-commit seed count, 0 for the test's own seeds.
type Seeded struct {
	Name  string
	Seeds int
}

var seededRow = regexp.MustCompile(`(?m)^(\S+) (Test\w+) (\d+)$`)

// SeededTests is pkg's tests in scripts/seeds.sh's list, script its text.
func SeededTests(script, pkg string) []Seeded {
	var out []Seeded
	for _, m := range seededRow.FindAllStringSubmatch(script, -1) {
		if m[1] == pkg {
			n, _ := strconv.Atoi(m[3])
			out = append(out, Seeded{m[2], n})
		}
	}
	return out
}

// unitTests stands for the package's tests outside scripts/seeds.sh's list, run at their own seeds.
var unitTests = Seeded{Name: "unit tests"}

// planted is the name prefix of a planted-bug test: it expects a failure under a plant, so a
// mutant that changes its outcome says nothing of whether a test catches the mutant, and gomut
// never runs one.
const planted = "TestPlanted"

// Pick is the tests of pkg to run, script scripts/seeds.sh's text: names, a seeded one over its
// per-commit seeds and any other at its own, or with no names the unit tests then the seeded ones;
// never a planted-bug test.
func Pick(script, pkg string, names []string) ([]Seeded, error) {
	seeded := slices.DeleteFunc(SeededTests(script, pkg), func(t Seeded) bool { return strings.HasPrefix(t.Name, planted) })
	if len(names) == 0 {
		return append([]Seeded{unitTests}, seeded...), nil
	}
	var out []Seeded
	for _, n := range names {
		if strings.HasPrefix(n, planted) {
			return nil, fmt.Errorf("%s is a planted-bug test, which says nothing of a mutant", n)
		}
		t := Seeded{Name: n}
		if i := slices.IndexFunc(seeded, func(s Seeded) bool { return s.Name == n }); i >= 0 {
			t = seeded[i]
		}
		out = append(out, t)
	}
	return out, nil
}

// Result is a mutant's verdict on one test.
type Result struct {
	Verdict, Why string
	Secs         float64
}

type runner struct {
	pkg, cache, tree string
	seeded           []string
	jobs             int
	limit            time.Duration
	stop             context.Context
}

var errInterrupted = errors.New("interrupted")

var errNoTests = errors.New("no such test")

// build compiles pkg's test binary with files replaced (name to source) into dir, and returns its
// path, or the compiler's output when it does not build.
func (r *runner) build(dir string, files map[string][]byte) (string, string, error) {
	overlay := struct{ Replace map[string]string }{map[string]string{}}
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, src, 0o644); err != nil {
			return "", "", err
		}
		abs, err := filepath.Abs(filepath.Join(r.pkg, name))
		if err != nil {
			return "", "", err
		}
		overlay.Replace[abs] = p
	}
	b, _ := json.Marshal(overlay)
	if err := os.WriteFile(filepath.Join(dir, "overlay.json"), b, 0o644); err != nil {
		return "", "", err
	}
	bin := filepath.Join(dir, "pkg.test")
	cmd := exec.CommandContext(r.stop, "go", "test", "-c", "-overlay", filepath.Join(dir, "overlay.json"), "-o", bin, "./"+r.pkg)
	if out, err := cmd.CombinedOutput(); err != nil {
		if r.stop.Err() != nil {
			return "", "", errInterrupted
		}
		if signaled(err) || !compileError.Match(out) {
			return "", "", fmt.Errorf("go test -c gave no verdict: %v\n%s", err, out)
		}
		return "", strings.TrimSpace(string(out)), nil
	}
	return bin, "", nil
}

// compileError is a line of the compiler's that names a position in a file.
var compileError = regexp.MustCompile(`(?m)^\S+\.go:\d+:\d+: `)

// signaled reports whether err is a process's end by a signal, which the run's own stop, the fleet
// ending a slice or the kernel's OOM killer gives: no verdict on the mutant.
func signaled(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ws, ok := ee.Sys().(syscall.WaitStatus)
		return ok && ws.Signaled()
	}
	return false
}

// entry is the cache file of the mutant key's verdict on t.
func (r *runner) entry(key string, t Seeded) string {
	h := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%d", r.tree, key, t.Name, t.Seeds))
	return filepath.Join(r.cache, hex.EncodeToString(h[:]))
}

// lookup is the cached verdict of the mutant key on t, if one holds under limit.
func (r *runner) lookup(key string, t Seeded, limit time.Duration) (Result, bool) {
	if r.cache == "" {
		return Result{}, false
	}
	b, err := os.ReadFile(r.entry(key, t))
	if err != nil {
		return Result{}, false
	}
	return cached(string(b), limit)
}

func (r *runner) store(key string, t Seeded, res Result) {
	if r.cache == "" {
		return
	}
	_ = os.WriteFile(r.entry(key, t), fmt.Appendf(nil, "%s\t%.1f\t%s\n", res.Verdict, res.Secs, res.Why), 0o644)
}

// run runs t on the test binary, a seeded test's seeds split across r.jobs processes and the unit
// tests r.jobs at a time in one, cut at limit, and caches the verdict under key.
func (r *runner) run(key string, bin string, t Seeded, limit time.Duration) (Result, error) {
	ctx, cancel := context.WithTimeout(r.stop, limit)
	defer cancel()
	start := time.Now()
	// One process, or none with -jobs 0, which the tests use to show a cache miss as a pass.
	procs, args := min(r.jobs, 1), []string{"-test.count", "1"}
	switch {
	case t == unitTests:
		args = append(args, "-test.failfast", "-test.parallel", strconv.Itoa(max(r.jobs, 1)))
		args = append(args, "-test.skip", "^("+strings.Join(append(slices.Clip(r.seeded), planted+".*"), "|")+")$")
	case t.Seeds == 0:
		args = append(args, "-test.run", "^"+t.Name+"$")
	default:
		procs = r.jobs
		args = append(args, "-test.run", "^"+t.Name+"$", "-seeds", strconv.Itoa(t.Seeds))
	}
	outs := make([]bytes.Buffer, procs)
	errs := make([]error, procs)
	var wg sync.WaitGroup
	for i := range procs {
		a := args
		if t.Seeds > 0 {
			a = append(slices.Clip(args), "-seeds.shard", fmt.Sprintf("%d/%d", i, procs))
		}
		cmd := exec.CommandContext(ctx, bin, a...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = r.pkg, &outs[i], &outs[i]
		cmd.Env = append(os.Environ(), "GOMEMLIMIT=1GiB")
		wg.Go(func() { errs[i] = cmd.Run() })
	}
	wg.Wait()
	res := Result{Verdict: "pass", Secs: time.Since(start).Seconds()}
	switch {
	case r.stop.Err() != nil:
		return res, errInterrupted
	case ctx.Err() != nil:
		res.Verdict = "TIMEOUT"
		for _, out := range outs {
			if testFailed.Match(out.Bytes()) {
				res.Verdict, res.Why = "KILLED", why(out.String())
				break
			}
		}
	default:
		for i, err := range errs {
			switch {
			case signaled(err):
				return res, fmt.Errorf("%s: a test process ended by a signal, no verdict: %v", t.Name, err)
			case strings.Contains(outs[i].String(), "no tests to run"):
				return res, fmt.Errorf("%s: %w in %s", t.Name, errNoTests, r.pkg)
			case err != nil && res.Verdict == "pass":
				res.Verdict, res.Why = "KILLED", why(outs[i].String())
			}
		}
	}
	r.store(key, t, res)
	return res, nil
}

// testFailed is the line a test that failed ends with, in a process cut while another test hangs.
var testFailed = regexp.MustCompile(`(?m)^\s*--- FAIL: `)

var failLine = regexp.MustCompile(`(?m)^\s+\S+_test\.go:\d+: (.+)$|^(panic: .+)$`)

// why is the first failure message or panic of a test's output, past the headers of a dump
// ("state:").
func why(out string) string {
	s := "failed"
	for _, m := range failLine.FindAllStringSubmatch(out, -1) {
		if t := m[1] + m[2]; !strings.HasSuffix(t, ":") {
			s = t
			break
		}
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return strings.ReplaceAll(s, "|", `\|`)
}

// cached reads a cache entry; a TIMEOUT cut short of limit is run again.
func cached(entry string, limit time.Duration) (Result, bool) {
	f := strings.SplitN(strings.TrimSuffix(entry, "\n"), "\t", 3)
	if len(f) != 3 {
		return Result{}, false
	}
	secs, _ := strconv.ParseFloat(f[1], 64)
	res := Result{Verdict: f[0], Secs: secs, Why: f[2]}
	return res, res.Verdict != "TIMEOUT" || secs >= limit.Seconds()-1
}

// commit is the commit the checkout holds, "" when it is not a git checkout or has changes: the
// cache keys every verdict on it, since a mutant's verdict depends on every package its test imports.
func commit() string {
	head, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	if dirty, err := exec.Command("git", "status", "--porcelain").Output(); err != nil || len(dirty) > 0 {
		return ""
	}
	return strings.TrimSpace(string(head))
}

// row is a mutant's line of the table.
type row struct {
	res  Result
	test string
}

// Classify runs every mutant of muts on tests and returns each one's row and the tests it ran: the
// unit tests first unless the package has none, then the rest cheapest first.
func (r *runner) Classify(muts []Mutant, tests []Seeded) ([]row, []Seeded, error) {
	tmp, err := os.MkdirTemp("", "gomut")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	bin, out, err := r.build(tmp, nil)
	if err != nil {
		return nil, nil, err
	}
	if bin == "" {
		return nil, nil, fmt.Errorf("%s does not build unmutated:\n%s", r.pkg, out)
	}
	base := map[string]float64{}
	var ran []Seeded
	for _, t := range tests {
		res, ok := r.lookup("", t, r.limit)
		if !ok {
			res, err = r.run("", bin, t, r.limit)
			if t == unitTests && errors.Is(err, errNoTests) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
		}
		if res.Verdict != "pass" {
			return nil, nil, fmt.Errorf("%s fails unmutated: %s %s", t.Name, res.Verdict, res.Why)
		}
		base[t.Name] = res.Secs
		ran = append(ran, t)
		fmt.Fprintf(os.Stderr, "baseline %s: %.0fs\n", t.Name, res.Secs)
	}
	if len(ran) == 0 {
		return nil, nil, fmt.Errorf("%s has no test", r.pkg)
	}
	cost := func(t Seeded) float64 {
		if t == unitTests {
			return -1
		}
		return base[t.Name]
	}
	slices.SortStableFunc(ran, func(a, b Seeded) int { return cmp.Compare(cost(a), cost(b)) })
	tests = ran
	srcs := map[string][]byte{}
	rows := make([]row, len(muts))
	for i, m := range muts {
		if srcs[m.File] == nil {
			if srcs[m.File], err = os.ReadFile(filepath.Join(r.pkg, m.File)); err != nil {
				return nil, nil, err
			}
		}
		key := fmt.Sprintf("%s\x00%d\x00%d\x00%s\x00%s", m.File, m.Off, m.End, m.Op, m.With)
		rw, err := r.classify(tmp, key, Apply(srcs[m.File], m), m.File, tests, base)
		if err != nil {
			return nil, nil, err
		}
		rows[i] = rw
		fmt.Fprintf(os.Stderr, "%d/%d %s %s:%d %s\n", i+1, len(muts), rw.res.Verdict, m.File, m.Line, m.Op)
	}
	return rows, tests, nil
}

// classify runs one mutant, src the mutated text of file, on tests in order until one fails. Its
// test binary is built only when a test's verdict is not cached.
func (r *runner) classify(tmp, key string, src []byte, file string, tests []Seeded, base map[string]float64) (row, error) {
	built := Seeded{Name: "build"}
	if res, ok := r.lookup(key, built, 0); ok {
		return row{res: res}, nil
	}
	limitOf := func(t Seeded) time.Duration {
		return min(r.limit, max(60*time.Second, time.Duration(3*base[t.Name]*float64(time.Second))))
	}
	// A verdict cached from a run on other tests, such as one test first and the rest later, is
	// taken before any test runs.
	for _, t := range tests {
		if res, ok := r.lookup(key, t, limitOf(t)); ok && res.Verdict != "pass" {
			return row{res: res, test: t.Name}, nil
		}
	}
	bin := ""
	total := 0.0
	for _, t := range tests {
		limit := limitOf(t)
		res, ok := r.lookup(key, t, limit)
		if !ok {
			if bin == "" {
				dir, err := os.MkdirTemp(tmp, "m")
				if err != nil {
					return row{}, err
				}
				defer os.RemoveAll(dir)
				var out string
				if bin, out, err = r.build(dir, map[string][]byte{file: src}); err != nil {
					return row{}, err
				}
				if bin == "" {
					res := Result{Verdict: "BUILD", Why: buildError(out)}
					r.store(key, built, res)
					return row{res: res}, nil
				}
			}
			var err error
			if res, err = r.run(key, bin, t, limit); err != nil {
				return row{}, err
			}
		}
		total += res.Secs
		if res.Verdict != "pass" {
			return row{res: Result{Verdict: res.Verdict, Why: res.Why, Secs: total}, test: t.Name}, nil
		}
	}
	return row{res: Result{Verdict: "SURVIVED", Secs: total}}, nil
}

// filePath is the directories of the overlay file a compiler error names.
var filePath = regexp.MustCompile(`^[^\s:]*/`)

// buildError is the first error of the compiler's output, for the table.
func buildError(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			out = filePath.ReplaceAllString(l, "")
			break
		}
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return strings.ReplaceAll(out, "|", `\|`)
}

// Table prints the run's table: every mutant's row and the verdicts counted.
func Table(pkg string, muts []Mutant, tests []Seeded, rows []row) string {
	var b strings.Builder
	names := make([]string, len(tests))
	for i, t := range tests {
		names[i] = t.Name
		if t.Seeds > 0 {
			names[i] = fmt.Sprintf("%s(%d)", t.Name, t.Seeds)
		}
	}
	fmt.Fprintf(&b, "## %s: %d mutants on %s\n\n", pkg, len(muts), strings.Join(names, " "))
	b.WriteString("| Function | Site | Operator | Mutant | Verdict | By | Test | s |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	counts := map[string]int{}
	for i, m := range muts {
		rw := rows[i]
		counts[rw.res.Verdict]++
		with := m.With
		if with == "" {
			with = "nothing"
		}
		fmt.Fprintf(&b, "| %s | %s:%d | %s | `%s` -> `%s` | %s | %s | %s | %.0f |\n", m.Func, m.File, m.Line, m.Op,
			strings.ReplaceAll(m.Text, "|", `\|`), strings.ReplaceAll(with, "|", `\|`), rw.res.Verdict, rw.res.Why, rw.test, rw.res.Secs)
	}
	fmt.Fprintf(&b, "\nKILLED %d, BUILD %d, SURVIVED %d, TIMEOUT %d\n", counts["KILLED"], counts["BUILD"], counts["SURVIVED"], counts["TIMEOUT"])
	return b.String()
}

func main() {
	jobs := flag.Int("jobs", 4, "test processes per test")
	limit := flag.Int("limit", 600, "seconds a test may take on a mutant")
	part := flag.String("part", "1/1", "run only part k of n of the mutants, every n-th from the k-th, to split a run across machines")
	sites := flag.String("sites", "", "keep only the sites whose file.go:Func matches this regexp")
	cacheDir := flag.String("cache", filepath.Join(os.Getenv("HOME"), ".cache/rock-solid/gomut"), "result cache")
	list := flag.Bool("list", false, "list the mutants and exit")
	flag.Parse()
	var k, n int
	if _, err := fmt.Sscanf(*part, "%d/%d", &k, &n); err != nil || k < 1 || k > n || flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(stop, flag.Arg(0), flag.Args()[1:], *sites, *cacheDir, k-1, n, *jobs, time.Duration(*limit)*time.Second, *list); err != nil {
		fmt.Fprintln(os.Stderr, "gomut:", err)
		os.Exit(1)
	}
}

func run(stop context.Context, pkg string, names []string, sites, cache string, part, parts, jobs int, limit time.Duration, list bool) error {
	pkg = filepath.Clean(pkg)
	var re *regexp.Regexp
	if sites != "" {
		var err error
		if re, err = regexp.Compile(sites); err != nil {
			return err
		}
	}
	files, _ := filepath.Glob(filepath.Join(pkg, "*.go"))
	var all []Mutant
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		ms, err := Mutants(f, src, re)
		if err != nil {
			return err
		}
		all = append(all, ms...)
	}
	var muts []Mutant
	for i, m := range all {
		if i%parts == part {
			muts = append(muts, m)
		}
	}
	if list {
		for _, m := range muts {
			fmt.Printf("%s:%d\t%s\t%s\t%s -> %s\n", m.File, m.Line, m.Func, m.Op, m.Text, m.With)
		}
		return nil
	}
	script, err := os.ReadFile("scripts/seeds.sh")
	if err != nil {
		return err
	}
	var seeded []string
	for _, t := range SeededTests(string(script), pkg) {
		seeded = append(seeded, t.Name)
	}
	if jobs < 1 {
		return fmt.Errorf("-jobs %d: a test needs a process", jobs)
	}
	tree := commit()
	if tree == "" {
		fmt.Fprintln(os.Stderr, "gomut: the checkout has changes or is not a git checkout: nothing is cached")
		cache = ""
	} else if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	r := &runner{pkg: pkg, cache: cache, tree: tree, seeded: seeded, jobs: jobs, limit: limit, stop: stop}
	tests, err := Pick(string(script), pkg, names)
	if err != nil {
		return err
	}
	rows, tests, err := r.Classify(muts, tests)
	if err != nil {
		return err
	}
	fmt.Print(Table(pkg, muts, tests, rows))
	return nil
}
