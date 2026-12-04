// Command sweep keeps the seed sweep's ledger (.github/workflows/sweep.yml): a tab-separated file,
// one line per range of seeds swept, on the branch sweep-ledger. Range k is seeds k*n to k*n+n-1 of
// every seeded test, n its count in scripts/seeds.sh (SEEDS_RANGE=k); range 0 is the gate's.
//
//	sweep next [-night] ledger.tsv          the next range to sweep, at any commit, in the hosted or night lane
//	sweep record [-dry-run] -ledger ledger.tsv -commit <sha> -range k -jobs n -run <url> part...
//	                                        appends the range's line, and opens an issue per failing
//	                                        test or comments on the one open for it at that commit;
//	                                        -dry-run prints the gh commands and bodies instead
//	sweep rate < ledger.tsv                 seed-hours and new failing tests per ISO week
//
// A part is the directory one sweep job wrote: seeds.log, the output of scripts/seeds.sh; meta,
// "<seconds> <cpus> <exit status>"; and, when a failing node run left a facts dump, status.txt,
// its rock-solid status --from output.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const header = "date\tcommit\trange\tseeds\tjobs\tcpu_min\tresult\tfailures"

type row struct {
	date     time.Time
	commit   string
	rng      int
	seeds    int64
	jobs     int
	cpuMin   float64
	result   string
	failures []string // test@seed, seed "?" when the log named none
}

func (r row) String() string {
	f := "-"
	if len(r.failures) > 0 {
		f = strings.Join(r.failures, ",")
	}
	return fmt.Sprintf("%s\t%s\t%d\t%d\t%d\t%.1f\t%s\t%s", r.date.UTC().Format(time.RFC3339), r.commit,
		r.rng, r.seeds, r.jobs, r.cpuMin, r.result, f)
}

func readLedger(r io.Reader) ([]row, error) {
	var rows []row
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if line == "" || line == header {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 8 {
			return nil, fmt.Errorf("ledger line %d has %d fields, not 8", n, len(f))
		}
		var x row
		var err error
		x.date, err = time.Parse(time.RFC3339, f[0])
		x.commit = f[1]
		if err == nil {
			x.rng, err = strconv.Atoi(f[2])
		}
		if err == nil {
			x.seeds, err = strconv.ParseInt(f[3], 10, 64)
		}
		if err == nil {
			x.jobs, err = strconv.Atoi(f[4])
		}
		if err == nil {
			x.cpuMin, err = strconv.ParseFloat(f[5], 64)
		}
		if err != nil {
			return nil, fmt.Errorf("ledger line %d: %v", n, err)
		}
		x.result = f[6]
		if f[7] != "-" {
			x.failures = strings.Split(f[7], ",")
		}
		rows = append(rows, x)
	}
	return rows, sc.Err()
}

// nightBase is the first range of the night lane, swept on a self-hosted runner beside the hosted
// sweep: the two lanes pick ranges from the same ledger at the same time, so each counts only its own.
const nightBase = 1 << 20

// next is one past every range the ledger holds in the lane, whatever its commit, and never 0, the
// gate's: a seed replays the same run until its package or a dependency changes, so a range is never rerun.
func next(rows []row, night bool) int {
	k := 1
	if night {
		k = nightBase
	}
	for _, r := range rows {
		if (r.rng >= nightBase) == night && r.rng >= k {
			k = r.rng + 1
		}
	}
	return k
}

var (
	okLine     = regexp.MustCompile(`^ok \S+ \S+: (?:part (\d+)/(\d+) of )?(\d+) seeds`)
	failLine   = regexp.MustCompile(`^FAIL (\S+) (\S+) over`)
	replayLine = regexp.MustCompile(`replay: (go test .* -seed (\d+).*)$`)
)

// failure is one test failing in one part of a range.
type failure struct {
	pkg, test, seed, replay, replayed, status, part, tail string
}

// part reads one job's directory: the seeds it finished, its CPU minutes and its failure, if any.
// A job that left no meta did not finish.
func part(dir string) (seeds int64, cpuMin float64, f *failure, done bool, err error) {
	meta, err := os.ReadFile(filepath.Join(dir, "meta"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil, false, nil
	}
	if err != nil {
		return 0, 0, nil, false, err
	}
	var secs, cpus, status int
	if _, err := fmt.Sscan(string(meta), &secs, &cpus, &status); err != nil {
		return 0, 0, nil, false, fmt.Errorf("%s/meta: %v", dir, err)
	}
	cpuMin = float64(secs*cpus) / 60
	log, err := os.ReadFile(filepath.Join(dir, "seeds.log"))
	if err != nil {
		return 0, 0, nil, false, err
	}
	lines := strings.Split(strings.TrimRight(string(log), "\n"), "\n")
	var replay, seed string
	for _, l := range lines {
		if m := okLine.FindStringSubmatch(l); m != nil {
			n, _ := strconv.ParseInt(m[3], 10, 64)
			if m[1] != "" {
				i, _ := strconv.ParseInt(m[1], 10, 64)
				k, _ := strconv.ParseInt(m[2], 10, 64)
				n = n*(i+1)/k - n*i/k
			}
			seeds += n
		}
		if m := replayLine.FindStringSubmatch(l); m != nil && replay == "" {
			replay, seed = m[1], m[2]
		}
		if m := failLine.FindStringSubmatch(l); m != nil && f == nil {
			f = &failure{pkg: m[1], test: m[2]}
		}
	}
	if status == 0 {
		return seeds, cpuMin, nil, true, nil
	}
	if f == nil {
		f = &failure{test: "?"}
	}
	f.replay, f.seed, f.part = replay, seed, filepath.Base(dir)
	if f.seed == "" {
		f.seed = "?"
	}
	if st, err := os.ReadFile(filepath.Join(dir, "status.txt")); err == nil {
		f.status = string(st)
	}
	if r, err := os.ReadFile(filepath.Join(dir, "replayed")); err == nil {
		f.replayed = strings.TrimSpace(string(r))
	}
	f.tail = strings.Join(lines[max(0, len(lines)-40):], "\n")
	return seeds, cpuMin, f, true, nil
}

type recordArgs struct {
	ledger, commit, run string
	rng, jobs           int
	parts               []string
	dryRun              bool
	now                 time.Time
	out                 io.Writer
}

// record appends the range's line to the ledger before it touches an issue, so a range is never
// swept twice whatever gh does.
func record(a recordArgs) error {
	r := row{date: a.now, commit: a.commit, rng: a.rng, jobs: a.jobs, result: "ok"}
	var fails []*failure
	finished := 0
	for _, d := range a.parts {
		s, c, f, done, err := part(d)
		if err != nil {
			return err
		}
		if done {
			finished++
		}
		r.seeds += s
		r.cpuMin += c
		if f != nil {
			fails = append(fails, f)
			r.failures = append(r.failures, f.test+"@"+f.seed)
		}
	}
	switch {
	case len(fails) > 0:
		r.result = "fail"
	case finished < a.jobs:
		r.result = "incomplete"
	}
	if err := appendLine(a.ledger, r.String()); err != nil {
		return err
	}
	byTest := map[string][]*failure{}
	var tests []string
	for _, f := range fails {
		if f.test == "?" {
			continue
		}
		if byTest[f.test] == nil {
			tests = append(tests, f.test)
		}
		byTest[f.test] = append(byTest[f.test], f)
	}
	for _, t := range tests {
		if err := issue(a, t, byTest[t]); err != nil {
			return err
		}
	}
	return nil
}

func appendLine(path, line string) error {
	fi, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil || fi.Size() == 0 {
		line = header + "\n" + line
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func issue(a recordArgs, test string, fs []*failure) error {
	commit := a.commit[:min(12, len(a.commit))]
	title := fmt.Sprintf("sweep: %s fails at %s", test, commit)
	var b strings.Builder
	fmt.Fprintf(&b, "The seed sweep's range %d at %s failed `%s` in `%s` ([run](%s)).\n", a.rng, a.commit, test, fs[0].pkg, a.run)
	for _, f := range fs {
		fmt.Fprintf(&b, "\n### %s, seed %s\n\n", f.part, f.seed)
		if f.replay != "" {
			fmt.Fprintf(&b, "Replay, at the commit (a seed draws other events on other code):\n\n```\ngit worktree add --detach ../replay-%s %s && cd ../replay-%s\n%s\n```\n", commit, a.commit, commit, f.replay)
		} else {
			b.WriteString("The log names no replay command.\n")
		}
		switch f.replayed {
		case "":
		case "2":
			b.WriteString("\nReplayed twice on the same runner: failed both times.\n")
		default:
			fmt.Fprintf(&b, "\n**Replayed twice on the same runner, it failed %s of 2 times: suspect non-determinism in the test or the simulator, not only this bug.**\n", f.replayed)
		}
		if f.status != "" {
			fmt.Fprintf(&b, "\nThe facts dump is in the run's artifact %s (dump.tgz):\n\n```\n%s\n```\n", f.part, strings.TrimRight(f.status, "\n"))
		}
		fmt.Fprintf(&b, "\n<details><summary>The log's last lines</summary>\n\n```\n%s\n```\n</details>\n", f.tail)
	}
	if a.dryRun {
		fmt.Fprintf(a.out, "gh issue create --title %q\n%s\n", title, b.String())
		return nil
	}
	// The issue of this test at this commit, or else an open one of this test at another commit: an
	// unfixed bug comments where it is tracked instead of opening an issue per commit main moves to.
	prefix := fmt.Sprintf("sweep: %s fails at ", test)
	out, err := exec.Command("gh", "issue", "list", "--state", "all", "--search", fmt.Sprintf("%q in:title", prefix),
		"--json", "number,title,state", "-q", fmt.Sprintf(`[.[] | select(.title == %q)] + [.[] | select(.state == "OPEN" and (.title | startswith(%q)))] | .[].number`, title, prefix)).Output()
	if err != nil {
		return fmt.Errorf("gh issue list: %v", err)
	}
	cmd := exec.Command("gh", "issue", "create", "--title", title, "--body-file", "-")
	if n := strings.Fields(string(out)); len(n) > 0 {
		cmd = exec.Command("gh", "issue", "comment", n[0], "--body-file", "-")
	}
	cmd.Stdin = strings.NewReader(b.String())
	cmd.Stdout, cmd.Stderr = a.out, os.Stderr
	return cmd.Run()
}

// rate prints, per ISO week, the ranges swept, their seed-hours (CPU hours spent running seeds)
// and the tests that failed for the first time in the ledger, per thousand seed-hours.
func rate(rows []row, w io.Writer) {
	type week struct {
		name   string
		ranges int
		hours  float64
		fresh  int
	}
	var weeks []*week
	seen := map[string]bool{}
	slices.SortStableFunc(rows, func(a, b row) int { return a.date.Compare(b.date) })
	for _, r := range rows {
		y, n := r.date.UTC().ISOWeek()
		name := fmt.Sprintf("%d-W%02d", y, n)
		if len(weeks) == 0 || weeks[len(weeks)-1].name != name {
			weeks = append(weeks, &week{name: name})
		}
		wk := weeks[len(weeks)-1]
		wk.ranges++
		wk.hours += r.cpuMin / 60
		// ponytail: a test counts once, the first time it fails; a second bug in a test already
		// seen goes uncounted, which a per-issue count (closed, then failing again) would fix.
		for _, f := range r.failures {
			t, _, _ := strings.Cut(f, "@")
			if t != "?" && !seen[t] {
				seen[t] = true
				wk.fresh++
			}
		}
	}
	fmt.Fprintf(w, "%-9s %6s %10s %12s %22s\n", "week", "ranges", "seed-hours", "new failures", "per 1000 seed-hours")
	for _, wk := range weeks {
		per := 0.0
		if wk.hours > 0 {
			per = float64(wk.fresh) * 1000 / wk.hours
		}
		fmt.Fprintf(w, "%-9s %6d %10.1f %12d %22.2f\n", wk.name, wk.ranges, wk.hours, wk.fresh, per)
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "sweep:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: sweep next|record|rate")
	}
	switch args[0] {
	case "next":
		night := len(args) == 3 && args[1] == "-night"
		if len(args) != 2 && !night {
			return errors.New("usage: sweep next [-night] ledger.tsv")
		}
		b, err := os.ReadFile(args[len(args)-1])
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		rows, err := readLedger(bytes.NewReader(b))
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, next(rows, night))
		return nil
	case "record":
		fl := flag.NewFlagSet("record", flag.ContinueOnError)
		a := recordArgs{now: time.Now(), out: stdout}
		fl.StringVar(&a.ledger, "ledger", "", "the ledger file to append to")
		fl.StringVar(&a.commit, "commit", "", "the commit swept")
		fl.StringVar(&a.run, "run", "", "the workflow run's URL")
		fl.IntVar(&a.rng, "range", 0, "the range swept")
		fl.IntVar(&a.jobs, "jobs", 0, "the jobs the range was split across")
		fl.BoolVar(&a.dryRun, "dry-run", false, "print the issues instead of calling gh")
		if err := fl.Parse(args[1:]); err != nil {
			return err
		}
		if a.ledger == "" || a.commit == "" || a.rng < 1 || a.jobs < 1 {
			return errors.New("record needs -ledger, -commit, -range of at least 1 and -jobs")
		}
		a.parts = fl.Args()
		return record(a)
	case "rate":
		rows, err := readLedger(stdin)
		if err != nil {
			return err
		}
		rate(rows, stdout)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
