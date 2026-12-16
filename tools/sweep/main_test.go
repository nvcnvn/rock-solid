package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func writePart(t *testing.T, dir, log, meta, status string, replayed ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"seeds.log": log, "meta": meta, "status.txt": status}
	if len(replayed) > 0 {
		files["replayed"] = replayed[0]
	}
	for name, body := range files {
		if body == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// draws counts the draws of one sweep next: the tests draw 0, 1, 2... each time, so a lane's fresh range is
// the lowest of its band no row holds.
var draws int

func init() {
	drawRange = func(int) int {
		draws++
		return draws - 1
	}
}

func sweep(t *testing.T, args ...string) string {
	t.Helper()
	draws = 0
	var out bytes.Buffer
	if err := run(args, nil, &out); err != nil {
		t.Fatalf("sweep %v: %v", args, err)
	}
	return out.String()
}

// A range is swept again, at the head of a later commit, until a row of it passes or failed on a test
// an open issue tracks; never twice at one commit, and the lanes never share a range.
func TestARangeIsSweptAgainUntilItPassesOrItsFailureIsKnown(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	pass := writePart(t, filepath.Join(dir, "pass"), "ok internal/x TestX: part 0/1 of 300 seeds in 1 s\n", "60 4 0", "")
	fail := writePart(t, filepath.Join(dir, "fail"), "FAIL internal/x TestX over part 0/1 of 300 seeds\n", "60 4 1", "")
	steps := []struct {
		commit string
		parts  []string
		want   int
	}{
		{"aaa", []string{pass}, 1},
		{"aaa", []string{fail}, 2},
		{"ccc", []string{pass}, 2},       // failed at aaa: swept again
		{"aaa", []string{pass, pass}, 3}, // ranges 1 and 2 passed
	}
	for _, s := range steps {
		args := []string{"next", "-commit", s.commit, ledger}
		k, err := strconv.Atoi(strings.TrimSpace(sweep(t, args...)))
		if err != nil || k != s.want {
			t.Fatalf("sweep %v picked %d (%v), not %d", args, k, err, s.want)
		}
		sweep(t, append([]string{"record", "-dry-run", "-ledger", ledger, "-commit", s.commit, "-range", strconv.Itoa(k),
			"-jobs", strconv.Itoa(len(s.parts)), "-run", "u"}, s.parts...)...)
	}
	sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", "3", "-jobs", "2", "-run", "u", pass, pass)
	f, err := os.Open(ledger)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := readLedger(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(steps) {
		t.Fatalf("the ledger holds %d rows, not %d: a range recorded twice at one commit adds no row", len(rows), len(steps))
	}
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"next", "-commit", "ddd", ledger}, 4},
		{[]string{"next", "-commit", "ddd", "-known", "TestX", ledger}, 4},
		{[]string{"next", filepath.Join(dir, "none.tsv")}, 1},
	} {
		if got := sweep(t, c.args...); got != fmt.Sprintf("%d\n", c.want) {
			t.Fatalf("sweep %v is %q, not %d", c.args, got, c.want)
		}
	}
}

// seeds.sh under KEEP_GOING runs every test of a part past a failing one: each failing test is
// recorded and gets its own issue, with its own replay, replay count, dump and log.
func TestEveryFailingTestOfAPartIsRecorded(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	log := `    a_test.go:1: replay: go test ./internal/a -run '^TestA$' -seed 11
    a_test.go:1: replay: go test ./internal/a -run '^TestA$' -seed 12
A-ONLY
FAIL internal/a TestA over part 0/2 of 100 seeds
ok internal/x TestX: part 0/2 of 300 seeds in 1 s
    b_test.go:1: replay: go test ./internal/b -run '^TestB$' -seed 22
rock-solid status --from /tmp/TestB-22/t000001.000000
B-ONLY
FAIL internal/b TestB over part 0/2 of 100 seeds
ok internal/y TestY: part 0/2 of 40 seeds in 1 s
part 0/2 of 540 seeds in 3 s
`
	part := writePart(t, filepath.Join(dir, "sweep-part-0"), log, "60 4 1", "$ rock-solid status --from /tmp/TestB-22/t000001.000000\nNOT ENOUGH READ\n", "TestA 2\nTestB 1\n")
	out := sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "0123456789abcdef", "-range", "3", "-jobs", "1", "-run", "u", part)
	issues := strings.Split(out, "gh issue create")
	if len(issues) != 3 {
		t.Fatalf("two failing tests opened %d issues:\n%s", len(issues)-1, out)
	}
	a, b := issues[1], issues[2]
	for _, c := range []struct {
		issue, has, lacks string
	}{
		{a, "-seed 11", "-seed 22"},
		{a, "failed both times", "1 of 2"},
		{a, "A-ONLY", "B-ONLY"},
		{a, "TestA", "NOT ENOUGH READ"},
		{b, "-seed 22", "-seed 11"},
		{b, "it failed 1 of 2 times", "both times"},
		{b, "B-ONLY", "A-ONLY"},
		{b, "NOT ENOUGH READ", "TestA"},
	} {
		if !strings.Contains(c.issue, c.has) || strings.Contains(c.issue, c.lacks) {
			t.Fatalf("an issue should hold %q and not %q:\n%s", c.has, c.lacks, c.issue)
		}
	}
	got, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\t3\t170\t1\t4.0\tfail\tTestA@11,TestB@22\n"; !strings.HasSuffix(string(got), want) {
		t.Fatalf("the ledger is\n%s\nwant a line ending %q", got, want)
	}
}

func TestASweepFailureOpensAnIssue(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	const replay = "go test ./internal/node -run '^TestPlanted$' -seed 1234"
	failing := func(seed int) string {
		return fmt.Sprintf(`ok internal/sim/toy TestToy: part 1/3 of 10000 seeds in 9 s
--- FAIL: TestPlanted (2.00s)
    seeds.go:62: replay: go test ./internal/node -run '^TestPlanted$' -seed %d
FAIL
FAIL internal/node TestPlanted over part 1/3 of 300 seeds
`, seed)
	}
	parts := []string{
		writePart(t, filepath.Join(dir, "sweep-part-0"), "ok internal/sim/toy TestToy: part 0/3 of 10000 seeds in 9 s\nok internal/node TestPlanted: part 0/3 of 300 seeds in 9 s\n", "600 4 0", ""),
		writePart(t, filepath.Join(dir, "sweep-part-1"), failing(1234), "600 4 1", "$ rock-solid status --from /tmp/TestPlanted-1234/t000020.000000\nNOT ENOUGH READ\n", "TestPlanted 2\n"),
		writePart(t, filepath.Join(dir, "sweep-part-2"), failing(1250), "600 4 1", "", "TestPlanted 1\n"),
	}
	out := sweep(t, append([]string{"record", "-dry-run", "-ledger", ledger, "-commit", "0123456789abcdef", "-range", "3", "-jobs", "3", "-run", "https://example.invalid/run/1"}, parts...)...)
	if n := strings.Count(out, "gh issue create"); n != 1 {
		t.Fatalf("one failing test opened %d issues:\n%s", n, out)
	}
	for _, want := range []string{
		`--title "sweep: TestPlanted fails at 0123456789ab" --label needs-triage`,
		replay,
		"NOT ENOUGH READ",
		"artifact sweep-part-1",
		"failed both times",
		"it failed 1 of 2 times",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the issue lacks %q:\n%s", want, out)
		}
	}
	b, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	want := "\t0123456789abcdef\t3\t10099\t3\t120.0\tfail\tTestPlanted@1234,TestPlanted@1250\n"
	if !strings.HasPrefix(string(b), header+"\n") || !strings.HasSuffix(string(b), want) {
		t.Fatalf("the ledger is\n%s\nwant a line ending %q", b, want)
	}
}

// seeds-main.yml records its full run of the gate's seeds at main as range 0, and its issue names the landings.
func TestAFullRunOfTheGatesSeedsRecordsRangeZeroAndItsLandings(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	part := writePart(t, filepath.Join(dir, "full-part-0"), "--- FAIL: TestPlanted (2.00s)\n    seeds.go:62: replay: go test ./internal/node -run '^TestPlanted$' -seed 7\nFAIL\nFAIL internal/node TestPlanted over part 0/1 of 300 seeds\n", "600 4 1", "", "TestPlanted 2\n")
	out := sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "0123456789abcdef", "-range", "0", "-jobs", "1", "-run", "u",
		"-note", "10 landings in aaaa..0123456789abcdef", part)
	if !strings.Contains(out, "range 0 at 0123456789abcdef") || !strings.Contains(out, "10 landings in aaaa..0123456789abcdef") {
		t.Fatalf("the issue does not name range 0 and its landings:\n%s", out)
	}
	if b, _ := os.ReadFile(ledger); !strings.Contains(string(b), "\t0123456789abcdef\t0\t") {
		t.Fatalf("the ledger holds no range 0 row:\n%s", b)
	}
}

func TestRateCountsATestsFirstFailureOnce(t *testing.T) {
	ledger := header + `
2026-12-01T00:00:00Z	a	1	1000	3	3000.0	fail	TestA@5
2026-12-02T00:00:00Z	a	2	1000	3	3000.0	fail	TestA@9,TestB@1
2026-12-08T00:00:00Z	b	1	1000	3	6000.0	fail	TestA@2
`
	rows, err := readLedger(strings.NewReader(ledger))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rate(rows, &out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{
		"2026-W49       2      100.0            2                  20.00",
		"2026-W50       1      100.0            0                   0.00",
	}
	if len(lines) != 3 || lines[1] != want[0] || lines[2] != want[1] {
		t.Fatalf("rate printed\n%s\nwant\n%s", out.String(), strings.Join(want, "\n"))
	}
}

func TestFleetChunksFillGapsAndShareNoSeed(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	hosted := writePart(t, filepath.Join(dir, "hosted"), "ok internal/x TestX: part 0/1 of 300 seeds in 1 s\n", "6400 6 0", "")
	for _, lane := range [][]string{{"next", ledger}, {"next", "-night", ledger}} {
		k := strings.Fields(sweep(t, lane...))[0]
		sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", k, "-jobs", "1", "-run", "u", hosted)
	}
	// A hosted range of 640 CPU minutes makes a unit 10: 8 cores run 8 units in 10 minutes, 16 in 20.
	type chunk struct{ rng, units int }
	pick := func(cores int, busy ...chunk) chunk {
		args := []string{"next", "-fleet", "-cores", strconv.Itoa(cores)}
		var b []string
		for _, c := range busy {
			b = append(b, fmt.Sprintf("%d:%d", c.rng, c.units))
		}
		if len(b) > 0 {
			args = append(args, "-busy", strings.Join(b, ","))
		}
		var c chunk
		var k, shard, shards int
		if _, err := fmt.Sscan(sweep(t, append(args, ledger)...), &c.rng, &c.units, &k, &shard, &shards); err != nil {
			t.Fatal(err)
		}
		if wk, ws, wss := fleetSeeds(c.rng, c.units); k != wk || shard != ws || shards != wss {
			t.Fatalf("chunk %v prints seeds range %d part %d/%d, not %d %d/%d", c, k, shard, shards, wk, ws, wss)
		}
		return c
	}
	record := func(c chunk) {
		sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "bbb", "-range", strconv.Itoa(c.rng), "-jobs", "1",
			"-units", strconv.Itoa(c.units), "-run", "fleet", hosted)
	}
	a := pick(8)
	if a != (chunk{fleetBase, 8}) {
		t.Fatalf("the first chunk for 8 cores is %v, not 8 units from the lane's base", a)
	}
	b := pick(1, a)
	killed := pick(8, a, b)
	if b != (chunk{fleetBase + 8, 1}) || killed != (chunk{fleetBase + 16, 8}) {
		t.Fatalf("chunks beside a running one are %v and %v", b, killed)
	}
	record(a)
	record(b)
	if c := pick(8); c != killed {
		t.Fatalf("after the chunk at unit 16 was killed the next for 8 cores is %v, not %v", c, killed)
	}
	if c := pick(1); c != (chunk{fleetBase + 9, 1}) {
		t.Fatalf("the next for 1 core is %v, not unit 9 between the chunks of 8", c)
	}
	var chunks []chunk
	for _, cores := range []int{8, 8, 2, 16, 32, 1, 100, 3} {
		c := pick(cores)
		record(c)
		chunks = append(chunks, c)
	}
	if c := chunks[6]; c.units != fleetUnits || (c.rng-fleetBase)%fleetUnits != 0 {
		t.Fatalf("100 cores got %v, not a whole seeds range", c)
	}
	f, err := os.Open(ledger)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := readLedger(f)
	if err != nil {
		t.Fatal(err)
	}
	if got := sweep(t, "next", ledger); got != "2\n" {
		t.Fatalf("fleet rows moved the hosted lane's next to %q", got)
	}
	if got, want := strings.Fields(sweep(t, "next", "-night", ledger))[0], strconv.Itoa(nightBase+1); got != want {
		t.Fatalf("fleet rows moved the night lane's next to %q, not %q", got, want)
	}
	for _, n := range []int{4, 300, 20000} {
		swept := map[int]int{}
		for i, r := range rows {
			lo, hi := r.rng*n, (r.rng+1)*n
			switch lane(r.rng) {
			case 1:
				k, shard := nightSeeds(r.rng)
				lo, hi = k*n+n*shard/nightParts, k*n+n*(shard+1)/nightParts
			case 2:
				k, shard, shards := fleetSeeds(r.rng, r.jobs)
				lo, hi = k*n+n*shard/shards, k*n+n*(shard+1)/shards
			}
			for s := lo; s < hi; s++ {
				if j, ok := swept[s]; ok {
					t.Fatalf("rows %d and %d both ran seed %d of a test of %d seeds", j, i, s, n)
				}
				swept[s] = i
			}
		}
	}
}

// A fleet chunk's part comes back from a host the Mac does not control: a link in it to a file on the
// Mac must not carry that file into a public issue.
func TestRecordPostsNoFileAPartLinksTo(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("A-FILE-ONLY-THE-MAC-HOLDS\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	part := writePart(t, filepath.Join(dir, "chunk"), "    x_test.go:1: replay: go test ./internal/x -run ^TestB$ -seed 5\nFAIL internal/x TestB over part 0/64 of 64 seeds\n", "60 2 1", "")
	if err := os.Symlink(secret, filepath.Join(part, "status.txt")); err != nil {
		t.Fatal(err)
	}
	out := sweep(t, "record", "-dry-run", "-ledger", filepath.Join(dir, "ledger.tsv"), "-commit", "aaa", "-range", strconv.Itoa(fleetBase),
		"-jobs", "1", "-units", "1", "-run", "the fleet's chunk", part)
	if strings.Contains(out, "A-FILE-ONLY-THE-MAC-HOLDS") {
		t.Fatalf("the issue carries the file the part's status.txt links to:\n%s", out)
	}
}

// `fleet record <chunk>` retries a chunk whose record failed, and sweep-record.sh pushes its row even
// when an issue then fails: a second record of units the ledger holds must add no row.
func TestRecordingAFleetChunkTwiceAddsOneRow(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	part := writePart(t, filepath.Join(dir, "chunk"), "ok internal/x TestX: part 0/64 of 64 seeds in 1 s\n", "60 2 0", "")
	for range 2 {
		var out bytes.Buffer
		run([]string{"record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", strconv.Itoa(fleetBase), "-jobs", "1",
			"-units", "1", "-run", "the fleet's chunk", part}, nil, &out)
	}
	f, err := os.Open(ledger)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := readLedger(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("recording one chunk twice left %d rows for its units", len(rows))
	}
}

// A row settles its range only when every failing test of it is tracked: a range that failed on a
// known test and on one whose issue is closed is swept again.
func TestARangeWithAnUntrackedFailureIsSweptAgain(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.tsv")
	row := "2026-12-08T00:00:00Z\taaa\t1\t100\t2\t1.0\tfail\tTestA@1,TestB@2\n"
	if err := os.WriteFile(ledger, []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sweep(t, "next", "-commit", "bbb", "-known", "TestA", ledger); got != "1\n" {
		t.Fatalf("range 1 failed on TestB, which no open issue tracks, yet next picked %q", got)
	}
}

// A range cut short is swept again even when a part that finished failed on a known test: the
// parts cut short never ran.
func TestARangeCutShortBesideAKnownFailureIsSweptAgain(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	fail := writePart(t, filepath.Join(dir, "fail"), "FAIL internal/x TestX over part 0/2 of 300 seeds\n", "60 4 1", "")
	cancelled := filepath.Join(dir, "cancelled")
	sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", "1", "-jobs", "2", "-run", "u", fail, cancelled)
	if got := sweep(t, "next", "-commit", "bbb", "-known", "TestX", ledger); got != "1\n" {
		t.Fatalf("range 1's second part was cut short, yet next picked %q", got)
	}
}

// A run that dies past a failing test, as a later build failure ends it, keeps both failures.
func TestARunThatDiesPastAFailureRecordsBoth(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	part := writePart(t, filepath.Join(dir, "p"), "FAIL internal/a TestA over 100 seeds\n# internal/b\nb.go:1: undefined: x\n", "60 4 1", "")
	sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", "1", "-jobs", "1", "-run", "u", part)
	got, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\tfail\tTestA@?,?@?\n"; !strings.HasSuffix(string(got), want) {
		t.Fatalf("the ledger is\n%s\nwant a line ending %q", got, want)
	}
}

// The regression lane moves every test's gate range to each finished run's range on main, but holds a
// test that failed there at the last range it passed until it passes again; a run whose part died with
// no test named moves nothing, and the lane's next range is one past every range it holds.
func TestAGatesRegressionRangeIsTheLastMainPassed(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.tsv")
	if got := sweep(t, "regress", ledger); got != "0\n" {
		t.Fatalf("with no ledger a gate runs %q, not range 0", got)
	}
	if got := sweep(t, "next", "-main", ledger); got != fmt.Sprintf("%d\n", regressBase) {
		t.Fatalf("with no ledger the regression lane's next range is %q, not %d", got, regressBase)
	}
	const b = regressBase
	steps := []struct {
		rng      int
		result   string
		failures string
		want     string
	}{
		{0, "ok", "-", "0\n"},
		{5, "ok", "-", "0\n"}, // the hosted sweep's
		{b, "ok", "-", fmt.Sprintf("%d\n", b)},
		{b + 1, "fail", "TestA@9", fmt.Sprintf("%d\nTestA %d\n", b+1, b)},
		{b + 2, "fail", "TestB@3,?@?", fmt.Sprintf("%d\nTestA %d\n", b+1, b)},
		{b + 3, "incomplete", "-", fmt.Sprintf("%d\nTestA %d\n", b+1, b)},
		{b + 4, "fail", "TestA@4,TestB@7", fmt.Sprintf("%d\nTestA %d\nTestB %d\n", b+4, b, b+1)},
		{b + 5, "fail", "TestB@1", fmt.Sprintf("%d\nTestB %d\n", b+5, b+1)},
		{b + 6, "ok", "-", fmt.Sprintf("%d\n", b+6)},
	}
	for _, s := range steps {
		row := fmt.Sprintf("2026-12-13T00:00:00Z\taaa\t%d\t100\t6\t1.0\t%s\t%s\n", s.rng, s.result, s.failures)
		if err := appendLine(ledger, strings.TrimSuffix(row, "\n")); err != nil {
			t.Fatal(err)
		}
		if got := sweep(t, "regress", ledger); got != s.want {
			t.Fatalf("after range %d %s %s a gate runs %q, not %q", s.rng, s.result, s.failures, got, s.want)
		}
	}
	if got := sweep(t, "next", "-main", ledger); got != fmt.Sprintf("%d\n", b+7) {
		t.Fatalf("the regression lane's next range is %q, not %d", got, b+7)
	}
	if got := sweep(t, "next", "-commit", "bbb", ledger); got != "1\n" {
		t.Fatalf("the regression lane's rows moved the hosted lane's next to %q", got)
	}
}

// A lane's fresh range is drawn at random from its band and redrawn while a row holds it, so two runs
// never sweep one; a range a row holds and nothing settles is swept again before any draw, and -fresh
// skips that. The fleet draws a seeds range it has not started once those it started are full.
func TestFreshRangesAreDrawnAtRandomWithinTheirBand(t *testing.T) {
	defer func(d func(int) int) { drawRange = d }(drawRange)
	var seq []int
	drawRange = func(n int) int {
		k := seq[0]
		seq = seq[1:]
		if k >= n {
			t.Fatalf("drew %d from a band of %d", k, n)
		}
		return k
	}
	ledger := filepath.Join(t.TempDir(), "ledger.tsv")
	rows := "2026-12-13T00:00:00Z\taaa\t700\t100\t6\t1.0\tok\t-\n2026-12-13T00:00:00Z\taaa\t9\t100\t6\t1.0\tincomplete\t-\n"
	if err := os.WriteFile(ledger, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		seq  []int
		want int
	}{
		{[]string{"next", "-commit", "bbb", ledger}, nil, 9},
		{[]string{"next", "-commit", "aaa", ledger}, []int{699, 8, 41}, 42},
		{[]string{"next", "-fresh", "-commit", "bbb", ledger}, []int{8, 77}, 78},
	} {
		seq = c.seq
		var out bytes.Buffer
		if err := run(c.args, nil, &out); err != nil || out.String() != fmt.Sprintf("%d\n", c.want) || len(seq) > 0 {
			t.Fatalf("sweep %v drawing %v printed %q (%v), not %d", c.args, c.seq, out.String(), err, c.want)
		}
	}
	seq = []int{5}
	if got := strings.Fields(sweep(t, "next", "-night", "-commit", "bbb", ledger)); got[0] != strconv.Itoa(nightBase+5*nightParts) {
		t.Fatalf("the night lane drawing seeds range 5 of its band printed %v first", got)
	}
	full := fmt.Sprintf("2026-12-13T00:00:00Z\taaa\t%d\t100\t%d\t1.0\tok\t-\n", fleetBase+3*fleetUnits, fleetUnits)
	if err := os.WriteFile(ledger, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}
	seq = []int{3, fleetRanges - 1}
	var out bytes.Buffer
	if err := run([]string{"next", "-fleet", "-cores", "1", ledger}, nil, &out); err != nil ||
		!strings.HasPrefix(out.String(), fmt.Sprintf("%d ", fleetBase+(fleetRanges-1)*fleetUnits)) {
		t.Fatalf("with seeds range 3 full the fleet's chunk is %q (%v), not the first of range %d", out.String(), err, fleetRanges-1)
	}
}

// The night lane sweeps a seeds range in parts, each recorded on its own: a run cut off keeps the parts it
// finished, and the next run sweeps the rest of that seeds range, a part that failed on a test no open
// issue tracks among them, before it draws a new one.
func TestANightRunCutOffKeepsThePartsItFinished(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	pass := writePart(t, filepath.Join(dir, "pass"), "ok internal/x TestX: part 0/16 of 300 seeds in 1 s\n", "60 4 0", "")
	fail := writePart(t, filepath.Join(dir, "fail"), "FAIL internal/x TestX over part 2/16 of 300 seeds\n", "60 4 1", "")
	type part struct{ row, k, shard, shards int }
	parts := func(args ...string) []part {
		var ps []part
		for _, l := range strings.Split(strings.TrimSpace(sweep(t, append(append([]string{"next", "-night"}, args...), ledger)...)), "\n") {
			var p part
			if _, err := fmt.Sscan(l, &p.row, &p.k, &p.shard, &p.shards); err != nil {
				t.Fatalf("line %q: %v", l, err)
			}
			ps = append(ps, p)
		}
		return ps
	}
	record := func(commit string, row int, dir string) {
		sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", commit, "-range", strconv.Itoa(row), "-jobs", "1", "-run", "u", dir)
	}
	first := parts("-commit", "aaa")
	if len(first) != nightParts || first[0] != (part{nightBase, nightBase, 0, nightParts}) || first[15] != (part{nightBase + 15, nightBase, 15, nightParts}) {
		t.Fatalf("an empty ledger's night run is %v, not the %d parts of seeds range %d", first, nightParts, nightBase)
	}
	record("aaa", first[0].row, pass)
	record("aaa", first[1].row, pass)
	record("aaa", first[2].row, fail)
	for _, c := range []struct {
		args  []string
		first int
	}{
		{[]string{"-commit", "bbb"}, 2},
		{[]string{"-commit", "bbb", "-known", "TestX"}, 3},
		{[]string{"-commit", "aaa"}, 3},
	} {
		got := parts(c.args...)
		if got[0] != first[c.first] || len(got) != nightParts-c.first {
			t.Fatalf("next %v after a run cut off in part 3 is %v, not parts %d to 15 of seeds range %d", c.args, got, c.first, nightBase)
		}
	}
	for _, p := range first[2:] {
		record("bbb", p.row, pass)
	}
	if got := parts("-commit", "bbb"); len(got) != nightParts || got[0] != (part{nightBase + nightParts, nightBase + 1, 0, nightParts}) {
		t.Fatalf("with seeds range %d swept the night run is %v, not every part of the next", nightBase, got)
	}
}
