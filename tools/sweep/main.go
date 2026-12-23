// Command sweep keeps the seed sweep's ledger (.github/workflows/sweep.yml): a tab-separated file,
// one line per range of seeds swept, on the branch sweep-ledger. Range k is seeds k*n to k*n+n-1 of
// every seeded test, n its count in scripts/seeds.sh (SEEDS_RANGE=k); range 0 is the gate's.
//
//	sweep next [-night] [-fresh] [-commit sha] [-known test,...] ledger.tsv
//	                                        the parts the hosted (or night) lane sweeps at commit,
//	                                        "<range> <SEEDS_RANGE> <SHARD> <SHARDS>" per line: those left of
//	                                        the seeds ranges it started, a part left when no row of it
//	                                        passed, ran at commit or failed only on tests an open issue
//	                                        tracks (known), and, with fewer than 16 of them, or alone with
//	                                        -fresh, every part of one drawn at random from the lane's band
//	sweep next -fleet -cores n [-minutes m] [-busy range:units,...] ledger.tsv
//	                                        the fleet lane's next chunk for n cores and about m minutes:
//	                                        "<range> <units> <SEEDS_RANGE> <SHARD> <SHARDS>"
//	sweep next -canary ledger.tsv           the hosted lane's canary part, as above, when none ran for 6 days: a
//	                                        run with a bug planted, whose failure must come back as a row and
//	                                        an issue (scripts/sweep-canary.sh); rows of it settle no range
//	sweep next -main ledger.tsv             the regression lane's next range, run by seeds-main.yml
//	sweep regress ledger.tsv                the ranges a gate runs (regress): the lane's range, then
//	                                        "<test> <range>" for each test held back by a failure
//	sweep record [-dry-run] [-units u] [-note text] -ledger ledger.tsv -commit <sha> -range k -jobs n -run <url> part...
//	                                        appends the range's line (a fleet chunk's with its units in
//	                                        the jobs column), and opens an issue per failing
//	                                        test, labelled needs-triage, with note in its body, or
//	                                        adds its seed to the open one's "Seen again" comment for what broke; range 0
//	                                        is seeds-main.yml's full run of the gate's seeds on main;
//	                                        -dry-run prints the gh commands and bodies instead
//	sweep rate < ledger.tsv                 seed-hours and new failing tests per ISO week
//	sweep health -comment file [-at time] [-owner login] floors.tsv ledger.tsv body.md
//	                                        checks what each lane of scripts/test-health.tsv produced,
//	                                        rewriting the Test health issue's body, and the comment to add
//
// A part is the directory one sweep job wrote: seeds.log, the output of scripts/seeds.sh; meta,
// "<seconds> <cpus> <exit status>"; replayed, "<test> <failed replays of 2>" per failing test; and,
// when a failing node run left a facts dump, status.txt, its rock-solid status --from output.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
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

// readLedger is every row of r that can be read; err tells of the lines that cannot, as one cut short.
func readLedger(r io.Reader) ([]row, error) {
	var rows []row
	var bad []error
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<24)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if line == "" || line == header {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 8 {
			bad = append(bad, fmt.Errorf("ledger line %d has %d fields, not 8", n, len(f)))
			continue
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
			bad = append(bad, fmt.Errorf("ledger line %d: %v", n, err))
			continue
		}
		x.result = f[6]
		if f[7] != "-" {
			x.failures = strings.Split(f[7], ",")
		}
		rows = append(rows, x)
	}
	return rows, errors.Join(append(bad, sc.Err())...)
}

// readable is readLedger for what must go on past a bad line, which costs at most a part swept twice: it warns of it.
func readable(r io.Reader) []row {
	rows, err := readLedger(r)
	if err != nil {
		fmt.Fprintf(os.Stderr, "::warning::skipped: %v\n", strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	return rows
}

// nightBase is the first range of the night lane, swept on a self-hosted runner beside the hosted sweep,
// and hostedBase the hosted lane's: the two pick ranges from the same ledger at the same time, so each counts
// only its own. Both run and record a seeds range in laneParts parts, so a run cut off keeps the parts it
// finished: a row's range nightBase+j*laneParts+i, of either lane, is part i of seeds range nightBase+j. A
// hosted row below nightBase is a whole range, of when the lane recorded those.
const (
	nightBase  = 1 << 20
	hostedBase = 1 << 29
	// ponytail: a part is about 20 minutes on the lent laptop at JOBS=2 and 8 on a hosted runner; changing it
	// renumbers the rows already in the ledger, so start the lanes on fresh bands if it must change.
	laneParts = 16
	// canaryBase is the first range of the canary's rows, at the top of the hosted lane's band: each canary takes
	// two, its run's and, once its failure is found in the ledger and in an issue, the next with result "caught".
	canaryBase = fleetBase - 1<<16
)

// canaryEvery is how long after one canary the next is due.
const canaryEvery = 6 * 24 * time.Hour

// fleetBase is the first range of the fleet lane (tools/fleet), which sweeps in chunks sized to a
// host's idle cores. Its unit u is part u%fleetUnits of fleetUnits of seeds range fleetBase+u/fleetUnits;
// a fleet row's range is fleetBase+u, u its first unit, and its jobs column the units it covers.
const (
	fleetBase  = 1 << 30
	fleetUnits = 64
)

// regressBase is the first range of the regression lane, seeds-main.yml's runs of the gate's seeds over
// every seeded test on main, each one range past the last (sweep next -main); range 0, every test's own
// first seeds, is the lane's start. A gate runs each test's last range there that passed (sweep regress).
const regressBase = 1 << 32

func lane(rng int) int {
	switch {
	case rng == 0 || rng >= regressBase:
		return 3
	case rng >= fleetBase:
		return 2
	case rng >= canaryBase:
		return 4
	case rng >= hostedBase:
		return 0
	case rng >= nightBase:
		return 1
	}
	return 0
}

// drawRange draws a fresh range: each lane's next fresh range is a random one of its band, never one a
// row holds, so two lanes or two runs racing on a stale ledger rarely pick the same seeds.
var drawRange = rand.IntN

// settles reports whether a row settles its range: it passed, ran whole at commit, or every part finished and
// an open issue tracks every test it failed on (known), so swept again it would fail there again. A seed
// replays the same run until its package or a dependency changes, so a range is never swept twice at one
// commit.
func settles(r row, commit string, known map[string]bool) bool {
	return r.result == "ok" || r.commit == commit && finished(r) || r.result == "fail" && !slices.ContainsFunc(r.failures, func(f string) bool {
		t, _, _ := strings.Cut(f, "@")
		return !known[t]
	})
}

// next is the parts of ranges lo to hi, a lane's band, that no row settles in the seeds ranges a row holds a part
// of, the lowest range first, whether a row holds them or a cut-off run never reached them, and, while those are
// fewer than laneParts, every part of a seeds range drawn at random among those no row holds a part of: a part that
// never finishes is then never all that a run sweeps. With fresh, the draw alone.
func next(rows []row, lo, hi int, fresh bool, commit string, known map[string]bool) []int {
	started := map[int]bool{}
	settled := map[int]bool{}
	for _, r := range rows {
		if r.rng < lo || r.rng >= hi {
			continue
		}
		started[(r.rng-lo)/laneParts] = true
		if settles(r, commit, known) {
			settled[r.rng] = true
		}
	}
	parts := func(j int) []int {
		var ps []int
		for p := lo + j*laneParts; p < lo+(j+1)*laneParts; p++ {
			if !settled[p] {
				ps = append(ps, p)
			}
		}
		return ps
	}
	var ps []int
	if !fresh {
		for _, j := range slices.Sorted(maps.Keys(started)) {
			if ps = append(ps, parts(j)...); len(ps) >= laneParts {
				return ps
			}
		}
	}
	for {
		if j := drawRange((hi - lo) / laneParts); !started[j] {
			return append(ps, parts(j)...)
		}
	}
}

// partSeeds is the seeds.sh run of a hosted or night row: SEEDS_RANGE and SHARD, of laneParts SHARDS.
func partSeeds(rng int) (seedsRange, shard int) {
	return nightBase + (rng-nightBase)/laneParts, (rng - nightBase) % laneParts
}

// finished reports whether every part of a row's run ended and named what failed: a part that died
// with no failing test named ("?", in rows of before sweep-part.sh left those unfinished) ran few of its seeds.
func finished(r row) bool {
	return r.result == "ok" || r.result == "fail" && !slices.ContainsFunc(r.failures, func(f string) bool { return strings.HasPrefix(f, "?@") })
}

// regress is the range each test's gate seeds run: the regression lane's last finished range, but for a
// test that failed there, the last before it failed that it passed, or 0.
func regress(rows []row) (cur int, kept map[string]int) {
	kept = map[string]int{}
	for _, r := range rows {
		if lane(r.rng) != 3 || !finished(r) {
			continue
		}
		failed := map[string]bool{}
		for _, f := range r.failures {
			t, _, _ := strings.Cut(f, "@")
			failed[t] = true
		}
		for t := range kept {
			if !failed[t] {
				delete(kept, t)
			}
		}
		for t := range failed {
			if _, ok := kept[t]; !ok {
				kept[t] = cur
			}
		}
		cur = r.rng
	}
	return cur, kept
}

// nextCanary is the next canary's range at now, or false when the last ran less than canaryEvery ago, however
// it ended: one that is not caught is for the Test health issue to tell, not for a canary every half hour.
func nextCanary(rows []row, now time.Time) (int, bool) {
	k := canaryBase
	for _, r := range rows {
		if lane(r.rng) != 4 {
			continue
		}
		if now.Sub(r.date) < canaryEvery {
			return 0, false
		}
		k = max(k, r.rng+1)
	}
	return k + (k-canaryBase)%2, true
}

// nextRegress is the regression lane's next range, one past every range its rows hold.
func nextRegress(rows []row) int {
	k := regressBase
	for _, r := range rows {
		if r.rng >= regressBase {
			k = max(k, r.rng+1)
		}
	}
	return k
}

// fleetUnitMin is the CPU minutes of a fleet unit, from the median of the last ten hosted parts (or whole
// ranges) that passed.
func fleetUnitMin(rows []row) float64 {
	var mins []float64
	for i := len(rows) - 1; i >= 0 && len(mins) < 10; i-- {
		if lane(rows[i].rng) == 0 && rows[i].result == "ok" {
			m := rows[i].cpuMin
			if rows[i].rng >= hostedBase {
				m *= laneParts
			}
			mins = append(mins, m)
		}
	}
	if len(mins) == 0 {
		return 10
	}
	slices.Sort(mins)
	return mins[len(mins)/2] / fleetUnits
}

// fleetWidth is the most units, a power of two, that cores run in about minutes.
func fleetWidth(unitMin float64, cores int, minutes float64) int {
	w := 1
	for w < fleetUnits && float64(2*w)*unitMin <= minutes*float64(cores) {
		w *= 2
	}
	return w
}

// fleetRanges is how many seeds ranges the fleet lane draws from, so its rows' ranges, fleetBase plus a
// unit, stay below the regression lane's.
const fleetRanges = 1 << 24

// fleetNext is the fleet lane's first aligned block of w units that no row and no running chunk (busy,
// as range and units) holds, in a seeds range it has started, so the next chunk as wide refills a chunk
// killed early, and narrower ones fill the units wider ones left between them; else the first block of
// a seeds range drawn at random among those it has not started. An aligned block of a power of two is
// one part of seeds.sh's SHARDS.
func fleetNext(rows []row, busy [][2]int, w int) int {
	taken := map[int]bool{}
	mark := func(rng, n int) {
		for u := rng - fleetBase; u < rng-fleetBase+n; u++ {
			taken[u] = true
		}
	}
	for _, r := range rows {
		if lane(r.rng) == 2 {
			mark(r.rng, r.jobs)
		}
	}
	for _, b := range busy {
		mark(b[0], b[1])
	}
	started := map[int]bool{}
	for u := range taken {
		started[u/fleetUnits] = true
	}
	free := func(u, n int) bool {
		for i := u; i < u+n; i++ {
			if taken[i] {
				return false
			}
		}
		return true
	}
	for _, k := range slices.Sorted(maps.Keys(started)) {
		for u := k * fleetUnits; u < (k+1)*fleetUnits; u += w {
			if free(u, w) {
				return fleetBase + u
			}
		}
	}
	for {
		if k := drawRange(fleetRanges); !started[k] {
			return fleetBase + k*fleetUnits
		}
	}
}

// fleetSeeds is the seeds.sh run of a fleet chunk: SEEDS_RANGE, SHARD and SHARDS.
func fleetSeeds(rng, units int) (seedsRange, shard, shards int) {
	u := rng - fleetBase
	return fleetBase + u/fleetUnits, u % fleetUnits / units, fleetUnits / units
}

var (
	okLine     = regexp.MustCompile(`^ok \S+ \S+: (?:part (\d+)/(\d+) of )?(\d+) seeds`)
	failLine   = regexp.MustCompile(`^FAIL (\S+) (\S+) over`)
	replayLine = regexp.MustCompile(`replay: (go test .* -seed (\d+).*)$`)
)

// failure is one test failing in one part of a range.
type failure struct {
	pkg, test, seed, replay, replayed, status, part, tail, broke, why string
}

var (
	brokeLine = regexp.MustCompile(`invariant "[^"]*"|panic: .*`)
	fileLine  = regexp.MustCompile(`^\s*\S+\.go:\d+: `)
	digits    = regexp.MustCompile(`\d+`)
)

// broke returns the line of a failing test's log that says what broke: its first invariant or panic, else the first
// line under its FAIL that a test wrote and that names no replay; "" when there is none. A long state may follow it.
func broke(log []string) string {
	if i := slices.IndexFunc(log, brokeLine.MatchString); i >= 0 {
		return cut(strings.TrimSpace(log[i]), 2000)
	}
	fail := slices.IndexFunc(log, func(l string) bool { return strings.Contains(l, "--- FAIL") })
	for _, l := range log[fail+1:] {
		if fail >= 0 && fileLine.MatchString(l) && !replayLine.MatchString(l) {
			return cut(strings.TrimSpace(l), 2000)
		}
	}
	return ""
}

// why names what broke, as scripts/retriage.sh does: the invariant or panic of broke's line, else its text.
func why(line string) string {
	if line == "" {
		return noMessage
	}
	if m := brokeLine.FindString(line); m != "" {
		line = m
	}
	return cut(strings.ReplaceAll(strings.TrimSpace(fileLine.ReplaceAllString(line, "")), "`", "'"), 200)
}

const noMessage = "no message"

// cut returns the first n characters of s.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// readRegular reads a regular file and takes anything else for missing: a part may come from a host
// the Mac does not trust (tools/fleet), and a link there would post a file of the Mac's in an issue.
func readRegular(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file: %w", path, os.ErrNotExist)
	}
	return os.ReadFile(path)
}

// part reads one job's directory: the seeds it finished, its CPU minutes and its failing tests. A
// failing test's replay and log are those printed since the test before it; the dump, the first in the
// log, goes with the test it was printed for. A job that left no meta, or that failed with no test failing, did
// not finish.
func part(dir string) (seeds int64, cpuMin float64, fs []*failure, done bool, err error) {
	meta, err := readRegular(filepath.Join(dir, "meta"))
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
	log, err := readRegular(filepath.Join(dir, "seeds.log"))
	if err != nil {
		return 0, 0, nil, false, err
	}
	lines := strings.Split(strings.TrimRight(string(log), "\n"), "\n")
	f := &failure{}
	from, dumped := 0, -1
	for i, l := range lines {
		if m := okLine.FindStringSubmatch(l); m != nil {
			n, _ := strconv.ParseInt(m[3], 10, 64)
			if m[1] != "" {
				i, _ := strconv.ParseInt(m[1], 10, 64)
				k, _ := strconv.ParseInt(m[2], 10, 64)
				n = n*(i+1)/k - n*i/k
			}
			seeds += n
			f, from = &failure{}, i+1
		}
		if m := replayLine.FindStringSubmatch(l); m != nil && f.replay == "" {
			f.replay, f.seed = m[1], m[2]
		}
		if dumped < 0 && strings.Contains(l, "rock-solid status --from ") {
			dumped = len(fs)
		}
		if m := failLine.FindStringSubmatch(l); m != nil {
			f.pkg, f.test = m[1], m[2]
			f.broke = broke(lines[from:i])
			f.why = why(f.broke)
			f.tail = strings.Join(lines[max(from, i-39):i+1], "\n")
			fs = append(fs, f)
			f, from = &failure{}, i+1
		}
	}
	if status == 0 {
		return seeds, cpuMin, nil, true, nil
	}
	if len(fs) == 0 {
		return 0, 0, nil, false, nil
	}
	replayed := map[string]string{}
	if r, err := readRegular(filepath.Join(dir, "replayed")); err == nil {
		for _, l := range strings.Split(string(r), "\n") {
			if t, n, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
				replayed[t] = n
			}
		}
	}
	for _, f := range fs {
		f.part, f.replayed = filepath.Base(dir), replayed[f.test]
		if f.seed == "" {
			f.seed = "?"
		}
	}
	if st, err := readRegular(filepath.Join(dir, "status.txt")); err == nil {
		fs[min(max(dumped, 0), len(fs)-1)].status = string(st)
	}
	return seeds, cpuMin, fs, true, nil
}

type recordArgs struct {
	ledger, commit, run string
	note                string
	rng, jobs, units    int
	parts               []string
	dryRun              bool
	now                 time.Time
	out                 io.Writer
}

// record appends the range's line to the ledger before it touches an issue, so a range is never
// swept twice whatever gh does.
func record(a recordArgs) error {
	if held, err := recorded(a.ledger, a.commit, a.rng, max(a.units, 1)); err != nil || held {
		if held {
			fmt.Fprintf(a.out, "the ledger already holds range %d\n", a.rng)
		}
		return err
	}
	r := row{date: a.now, commit: a.commit, rng: a.rng, jobs: a.jobs, result: "ok"}
	if a.units > 0 {
		r.jobs = a.units
	}
	var fails []*failure
	finished := 0
	for _, d := range a.parts {
		s, c, fs, done, err := part(d)
		if err != nil {
			return err
		}
		if done {
			finished++
		}
		r.seeds += s
		r.cpuMin += c
		for _, f := range fs {
			fails = append(fails, f)
			r.failures = append(r.failures, f.test+"@"+f.seed)
		}
	}
	switch {
	case finished < a.jobs:
		r.result = "incomplete"
	case len(fails) > 0:
		r.result = "fail"
	}
	if err := appendLine(a.ledger, r.String()); err != nil {
		return err
	}
	byTest := map[string][]*failure{}
	var tests []string
	for _, f := range fails {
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

// recorded reports whether a row of the ledger already holds range rng at commit, or for the fleet lane
// any of the units rng to rng+units-1 at any commit, so a retried record neither counts its
// seed-hours twice nor comments its issues again.
func recorded(ledger, commit string, rng, units int) (bool, error) {
	f, err := os.Open(ledger)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	for _, r := range readable(f) {
		n := 1
		if lane(r.rng) == 2 {
			n = r.jobs
		} else if r.commit != commit {
			continue
		}
		if r.rng < rng+units && rng < r.rng+n {
			return true, nil
		}
	}
	return false, nil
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

// triageLabel marks a new issue for scripts/triage.sh, which the fleet loop runs on the Mac.
const triageLabel = "needs-triage"

// issueBody is the text of an issue, or of a repeat's comment, on fs, the failures of test.
func issueBody(a recordArgs, kind, commit, test string, fs []*failure) string {
	var b strings.Builder
	run := a.run
	if strings.HasPrefix(run, "http") {
		run = "[run](" + run + ")"
	}
	fmt.Fprintf(&b, "The seed sweep's range %d at %s failed `%s` in `%s` (%s).\n", a.rng, a.commit, test, fs[0].pkg, run)
	if a.note != "" {
		fmt.Fprintf(&b, "\n%s\n", a.note)
	}
	if kind == "canary" {
		b.WriteString("\nNot a bug: the weekly canary planted one (`RS_SWEEP_CANARY=1`, which its replay needs too) to prove that a failing seed reaches an issue. The run that opened this closes it.\n")
	}
	for _, f := range fs {
		fmt.Fprintf(&b, "\n### %s, seed %s\n\n", f.part, f.seed)
		if f.broke != "" {
			fmt.Fprintf(&b, "What broke:\n\n```\n%s\n```\n\n", f.broke)
		}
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
	return b.String()
}

func issue(a recordArgs, test string, fs []*failure) error {
	commit := a.commit[:min(12, len(a.commit))]
	kind, label := "sweep", triageLabel
	if lane(a.rng) == 4 {
		kind, label = "canary", "canary"
	}
	title := fmt.Sprintf("%s: %s fails at %s", kind, test, commit)
	named := title
	if fs[0].why != noMessage {
		// What broke, without the word invariant and its quotes, shows equal causes in the list of issues.
		named += ": " + cut(strings.TrimSuffix(strings.TrimPrefix(fs[0].why, `invariant "`), `"`), 80)
	}
	body := issueBody(a, kind, commit, test, fs)
	if a.dryRun {
		fmt.Fprintf(a.out, "gh issue create --title %q --label %s\n%s\n", named, label, body)
		return nil
	}
	// The issue of this test at this commit, or else an open one of this test at another commit: an
	// unfixed bug comments where it is tracked instead of opening an issue per commit main moves to. A canary
	// always opens its own, as the last one's, closed, may be of this commit.
	prefix := fmt.Sprintf("%s: %s fails at ", kind, test)
	var out []byte
	if kind != "canary" {
		var err error
		if out, err = exec.Command("gh", "issue", "list", "--state", "all", "--search", fmt.Sprintf("%q in:title", prefix),
			"--json", "number,title,state", "-q", fmt.Sprintf(`[.[] | select(.title == %q or (.title | startswith(%q)))] + [.[] | select(.state == "OPEN" and (.title | startswith(%q)))] | .[].number`, title, title+": ", prefix)).Output(); err != nil {
			return fmt.Errorf("gh issue list: %v", err)
		}
	}
	cmd := exec.Command("gh", "issue", "create", "--title", named, "--label", label, "--body-file", "-")
	if n := strings.Fields(string(out)); len(n) > 0 {
		// What broke is what tells two bugs of one test apart: each has a comment of its own.
		var err error
		for len(fs) > 0 {
			other := slices.DeleteFunc(slices.Clone(fs), func(f *failure) bool { return sameWhy(f.why, fs[0].why) })
			same := slices.DeleteFunc(slices.Clone(fs), func(f *failure) bool { return !sameWhy(f.why, fs[0].why) })
			err = errors.Join(err, seenAgain(a, n[0], same, issueBody(a, kind, commit, test, same)))
			fs = other
		}
		return err
	} else if err := exec.Command("gh", "label", "create", label, "--force").Run(); err != nil {
		// The ledger row is written already: the issue goes on, and fails on its own if the label is missing.
		fmt.Fprintf(os.Stderr, "sweep: gh label create %s: %v\n", label, err)
	}
	cmd.Stdin = strings.NewReader(body)
	cmd.Stdout, cmd.Stderr = a.out, os.Stderr
	return cmd.Run()
}

const (
	seenAgainHead = "**Seen again "
	// commentMax is under GitHub's 65,536 characters a comment.
	commentMax = 60_000
)

// sameWhy compares two reasons with their numbers masked, so that two seeds breaking one rule match.
func sameWhy(a, b string) bool {
	return digits.ReplaceAllString(a, "#") == digits.ReplaceAllString(b, "#")
}

// seenAgain tells issue n that fs, which broke the same thing, failed again, in newest: in the one comment on that,
// which keeps the count, a row with the replay of every seed and the newest failure whole, edited in place, as an edit
// notifies nobody. A new comment takes over once that one is full, or when it cannot be read or edited, and is the
// first on anything else that breaks.
func seenAgain(a recordArgs, n string, fs []*failure, newest string) error {
	out, err := exec.Command("gh", "api", "--paginate", "repos/{owner}/{repo}/issues/"+n+"/comments?per_page=100", "-q",
		fmt.Sprintf(`.[] | select(.user.login == "github-actions[bot]" or .author_association == "OWNER") | select(.body | startswith(%q)) | {id, body}`, seenAgainHead)).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sweep: cannot read issue %s's comments: %v\n", n, err)
	}
	cell := func(why string) string { return " | `" + strings.ReplaceAll(why, "|", `\|`) + "` |" }
	type comment struct {
		ID   int64
		Body string
	}
	var last int64
	var seeds []string
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var c comment
		if dec.Decode(&c) != nil {
			break
		}
		var rows []string
		for _, l := range strings.Split(c.Body, "\n") {
			if l = strings.TrimRight(l, "\r"); strings.HasPrefix(l, "| 2") {
				rows = append(rows, l)
			}
		}
		// The last cell: a | inside one is escaped, so " | " only parts two.
		if len(rows) > 0 && sameWhy(rows[0][max(0, strings.LastIndex(rows[0], " | ")):], cell(fs[0].why)) {
			last, seeds = c.ID, rows
		}
	}
	for _, f := range fs {
		replay, failed := "the log names none", f.replayed
		if f.replay != "" {
			replay = "`" + strings.ReplaceAll(f.replay, "|", `\|`) + "`"
		}
		if failed == "" {
			failed = "?"
		}
		seeds = append(seeds, fmt.Sprintf("| %s | %s | %s | %d | %s of 2 | %s%s", a.now.UTC().Format("2006-01-02 15:04"), f.seed, a.commit, a.rng, failed, replay, cell(f.why)))
	}
	text := func(seeds []string) string {
		return fmt.Sprintf("%s%d times**, newest last; each replay runs at its row's commit.\n\n| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |\n| --- | --- | --- | --- | --- | --- | --- |\n%s\n\nThe newest, whole:\n\n%s",
			seenAgainHead, len(seeds), strings.Join(seeds, "\n"), newest)
	}
	if body := text(seeds); last != 0 && len(body) <= commentMax {
		cmd := exec.Command("gh", "api", "-X", "PATCH", fmt.Sprintf("repos/{owner}/{repo}/issues/comments/%d", last), "-F", "body=@-", "--silent")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(body), a.out, os.Stderr
		if err := cmd.Run(); err == nil {
			return nil
		}
	}
	cmd := exec.Command("gh", "issue", "comment", n, "--body-file", "-")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(text(seeds[len(seeds)-len(fs):])), a.out, os.Stderr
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
		if lane(r.rng) == 4 {
			continue
		}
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

// loadLedger reads the ledger at path, a missing one empty.
func loadLedger(path string) ([]row, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return readable(bytes.NewReader(b)), nil
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "sweep:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: sweep next|regress|record|rate|health")
	}
	switch args[0] {
	case "next":
		fl := flag.NewFlagSet("next", flag.ContinueOnError)
		night := fl.Bool("night", false, "the night lane")
		commit := fl.String("commit", "", "the commit to sweep at")
		known := fl.String("known", "", "the tests open issues track, test,...")
		fleet := fl.Bool("fleet", false, "the fleet lane")
		cores := fl.Int("cores", 0, "the fleet chunk's cores")
		minutes := fl.Float64("minutes", 15, "the fleet chunk's minutes")
		busyArg := fl.String("busy", "", "the fleet's running chunks, range:units,...")
		regressLane := fl.Bool("main", false, "the regression lane")
		canary := fl.Bool("canary", false, "the hosted lane's canary")
		fresh := fl.Bool("fresh", false, "a fresh draw of the lane's band, no range swept before")
		if err := fl.Parse(args[1:]); err != nil {
			return err
		}
		if fl.NArg() != 1 || *night && *fleet || *fleet && *cores < 1 || *regressLane && (*night || *fleet) {
			return errors.New("usage: sweep next [-night] [-fresh] [-commit sha] [-known test,...] ledger.tsv, sweep next -main ledger.tsv, or sweep next -fleet -cores n [-minutes m] [-busy range:units,...] ledger.tsv")
		}
		rows, err := loadLedger(fl.Arg(0))
		if err != nil {
			return err
		}
		if *canary {
			if k, due := nextCanary(rows, time.Now()); due {
				fmt.Fprintln(stdout, k, k, 0, 1)
			}
			return nil
		}
		if *regressLane {
			fmt.Fprintln(stdout, nextRegress(rows))
			return nil
		}
		if !*fleet {
			knownTests := map[string]bool{}
			for _, t := range strings.Split(*known, ",") {
				knownTests[t] = t != ""
			}
			lo, hi := hostedBase, canaryBase
			if *night {
				lo, hi = nightBase, hostedBase
			}
			for _, p := range next(rows, lo, hi, *fresh, *commit, knownTests) {
				k, shard := partSeeds(p)
				fmt.Fprintln(stdout, p, k, shard, laneParts)
			}
			return nil
		}
		var busy [][2]int
		for _, s := range strings.FieldsFunc(*busyArg, func(r rune) bool { return r == ',' }) {
			var b [2]int
			if _, err := fmt.Sscanf(s, "%d:%d", &b[0], &b[1]); err != nil {
				return fmt.Errorf("-busy %q: %v", s, err)
			}
			busy = append(busy, b)
		}
		units := fleetWidth(fleetUnitMin(rows), *cores, *minutes)
		rng := fleetNext(rows, busy, units)
		k, shard, shards := fleetSeeds(rng, units)
		fmt.Fprintln(stdout, rng, units, k, shard, shards)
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
		fl.IntVar(&a.units, "units", 0, "a fleet chunk's units, written in place of -jobs")
		fl.StringVar(&a.note, "note", "", "a paragraph each issue's body adds after its first line")
		if err := fl.Parse(args[1:]); err != nil {
			return err
		}
		if a.ledger == "" || a.commit == "" || a.rng < 0 || a.jobs < 1 {
			return errors.New("record needs -ledger, -commit, -range of at least 0 and -jobs")
		}
		a.parts = fl.Args()
		return record(a)
	case "regress":
		if len(args) != 2 {
			return errors.New("usage: sweep regress ledger.tsv")
		}
		rows, err := loadLedger(args[1])
		if err != nil {
			return err
		}
		cur, kept := regress(rows)
		fmt.Fprintln(stdout, cur)
		for _, t := range slices.Sorted(maps.Keys(kept)) {
			fmt.Fprintln(stdout, t, kept[t])
		}
		return nil
	case "health":
		return runHealth(args[1:], stdout)
	case "rate":
		rate(readable(stdin), stdout)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
