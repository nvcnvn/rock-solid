package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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

// Issue 462's log: a state of 150 lines stands between the invariant that broke and the end. The issue quotes the invariant's
// line above the log's end and names it in the title, and the next failure finds the issue by that title.
func TestAnIssueSaysWhatBrokeAboveALongState(t *testing.T) {
	log, err := os.ReadFile("testdata/issue-462.log")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	part := writePart(t, filepath.Join(dir, "part"), string(log), "60 4 1", "", "")
	record := []string{"record", "-ledger", filepath.Join(dir, "ledger.tsv"), "-commit", "24bfff1aac3a9de8", "-jobs", "1", "-run", "u"}
	const title = "sweep: TestTheTruncateRunKeepsItsInvariants fails at 24bfff1aac3a: an extension never exposes a byte a truncate cut off, nor loses one written unde"
	out := sweep(t, append(record, "-dry-run", "-range", "3", part)...)
	above, _, _ := strings.Cut(out, "<details>")
	for _, want := range []string{
		`--title "` + title + `" --label`,
		"What broke:\n\n```\ntruncrun_test.go:579: seed 322146334098: invariant \"an extension never exposes a byte a truncate cut off, nor loses one written under it\": client 22 read at 24944 of inode 0x46 ",
	} {
		if !strings.Contains(above, want) {
			t.Errorf("above the log's end the issue lacks %q:\n%s", want, above)
		}
	}
	// gh answers the search from a list of one closed issue, through sweep's own filter.
	stub := "#!/bin/bash\necho \"$1 $2\" >>\"$DIR/log\"\n[ \"$1 $2\" != \"issue list\" ] || jq -r \"${@: -1}\" <<<\"[{\\\"number\\\": 462, \\\"state\\\": \\\"CLOSED\\\", \\\"title\\\": \\\"$TITLE\\\"}]\"\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for i, old := range []string{title, "sweep: TestTheTruncateRunKeepsItsInvariants fails at 24bfff1aac3a"} {
		t.Setenv("TITLE", old)
		sweep(t, append(record, "-range", strconv.Itoa(4+i), part)...)
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "log")); strings.Contains(string(calls), "issue create") || strings.Count(string(calls), "issue comment") != 2 {
		t.Errorf("two repeats at the commit of a closed issue did not comment on it:\n%s", calls)
	}
}

// What broke is a line the test wrote: not the replay, not a subtest's header, and nothing when the log has none.
func TestWhatBrokeIsALineOfTheTest(t *testing.T) {
	const replay = "    seeds.go:70: replay: go test ./internal/x -run '^TestX$' -seed 5"
	for _, c := range []struct{ log, broke, why string }{
		{"--- FAIL: TestX (0.1s)\n    --- FAIL: TestX/a (0.1s)\n        x_test.go:9: block 8 is `gone`\n        more", "x_test.go:9: block 8 is `gone`", "block 8 is 'gone'"},
		{"--- FAIL: TestX (0.1s)\n" + replay + "\n    x_test.go:9: late", "x_test.go:9: late", "late"},
		{"--- FAIL: TestX (0.1s)\n    x_test.go:9: note\npanic: lost\n" + replay, "panic: lost", "panic: lost"},
		{"--- FAIL: TestX (0.1s)\n" + replay, "", noMessage},
		{"    x_test.go:9: a log of a test that passed", "", noMessage},
	} {
		if got := broke(strings.Split(c.log, "\n")); got != c.broke || why(got) != c.why {
			t.Errorf("%q broke %q (%q), want %q (%q)", c.log, got, why(got), c.broke, c.why)
		}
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
	hosted := writePart(t, filepath.Join(dir, "hosted"), "ok internal/x TestX: part 0/1 of 300 seeds in 1 s\n", "400 6 0", "")
	for _, lane := range [][]string{{"next", ledger}, {"next", "-night", ledger}} {
		k := strings.Fields(sweep(t, lane...))[0]
		sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", k, "-jobs", "1", "-run", "u", hosted)
	}
	// A hosted part of 40 CPU minutes, one of 16, makes a unit 10: 8 cores run 8 units in 10 minutes, 16 in 20.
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
	for _, lane := range []struct {
		args []string
		base int
	}{{[]string{"next", ledger}, hostedBase}, {[]string{"next", "-night", ledger}, nightBase}} {
		if got, want := strings.Fields(sweep(t, lane.args...))[0], strconv.Itoa(lane.base+1); got != want {
			t.Fatalf("fleet rows moved %v to %q, not %q", lane.args, got, want)
		}
	}
	for _, n := range []int{4, 300, 20000} {
		swept := map[int]int{}
		for i, r := range rows {
			lo, hi := r.rng*n, (r.rng+1)*n
			switch lane(r.rng) {
			case 0, 1:
				k, shard := partSeeds(r.rng)
				lo, hi = k*n+n*shard/laneParts, k*n+n*(shard+1)/laneParts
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
	row := fmt.Sprintf("2026-12-08T00:00:00Z\taaa\t%d\t100\t1\t1.0\tfail\tTestA@1,TestB@2\n", hostedBase)
	if err := os.WriteFile(ledger, []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sweep(t, "next", "-commit", "bbb", "-known", "TestA", ledger); !strings.HasPrefix(got, fmt.Sprintf("%d ", hostedBase)) {
		t.Fatalf("part 0 failed on TestB, which no open issue tracks, yet next picked %q", got)
	}
}

// A part that did not finish is swept again even when it failed on a known test.
func TestAPartCutShortBesideAKnownFailureIsSweptAgain(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.tsv")
	row := fmt.Sprintf("2026-12-08T00:00:00Z\taaa\t%d\t100\t1\t1.0\tincomplete\tTestX@1\n", hostedBase)
	if err := os.WriteFile(ledger, []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sweep(t, "next", "-commit", "bbb", "-known", "TestX", ledger); !strings.HasPrefix(got, fmt.Sprintf("%d ", hostedBase)) {
		t.Fatalf("part 0 was cut short, yet next picked %q", got)
	}
}

// A part that failed with no test failing did not run its seeds: its row is incomplete and no row settles it, even at
// its commit. So is a row of before scripts/sweep-part.sh left such a part unfinished, its failure named "?".
func TestAPartThatDiedWithNoTestFailingIsSweptAgain(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	part := writePart(t, filepath.Join(dir, "p"), "ok internal/a TestA: part 0/16 of 100 seeds in 1 s\n# internal/b\nb.go:1: undefined: x\n", "60 4 1", "")
	sweep(t, "record", "-dry-run", "-ledger", ledger, "-commit", "aaa", "-range", strconv.Itoa(hostedBase), "-jobs", "1", "-run", "u", part)
	got, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(got), "\tincomplete\t-\n") {
		t.Fatalf("the ledger is\n%s\nwant an incomplete row", got)
	}
	old := fmt.Sprintf("2026-12-17T00:00:00Z\taaa\t%d\t40\t1\t1.3\tfail\t?@?\n", hostedBase)
	for _, rows := range []string{string(got), old} {
		if err := os.WriteFile(ledger, []byte(rows), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := sweep(t, "next", "-commit", "aaa", ledger); !strings.HasPrefix(got, fmt.Sprintf("%d ", hostedBase)) {
			t.Errorf("after\n%s\nthe part is not swept again: next picked %q", rows, got)
		}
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
	if got := sweep(t, "next", "-commit", "bbb", ledger); !strings.HasPrefix(got, fmt.Sprintf("%d ", hostedBase)) {
		t.Fatalf("the regression lane's rows moved the hosted lane's next to %q", got)
	}
}

// A lane's fresh range is drawn at random from its band and redrawn while a row holds it, so two runs
// never sweep one; what no row settles of a range a row holds is swept again before any draw, and -fresh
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
	// Seeds range 9 of each band is begun, and rows of whole ranges, recorded before the hosted lane kept parts,
	// leave its choice alone.
	rows := fmt.Sprintf("2026-12-13T00:00:00Z\taaa\t%d\t100\t1\t1.0\tok\t-\n2026-12-13T00:00:00Z\taaa\t%d\t100\t1\t1.0\tok\t-\n2026-12-13T00:00:00Z\taaa\t9\t100\t6\t1.0\tincomplete\t-\n",
		hostedBase+9*laneParts, nightBase+9*laneParts)
	if err := os.WriteFile(ledger, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		seq  []int
		want int
		n    int
	}{
		{[]string{"next", "-commit", "bbb", ledger}, []int{9, 77}, hostedBase + 9*laneParts + 1, 31},
		{[]string{"next", "-fresh", "-commit", "bbb", ledger}, []int{9, 77}, hostedBase + 77*laneParts, 16},
		{[]string{"next", "-fresh", "-commit", "bbb", ledger}, []int{(canaryBase-hostedBase)/laneParts - 1}, canaryBase - laneParts, 16},
		{[]string{"next", "-night", "-commit", "bbb", ledger}, []int{9, 77}, nightBase + 9*laneParts + 1, 31},
		{[]string{"next", "-night", "-fresh", "-commit", "bbb", ledger}, []int{9, (hostedBase-nightBase)/laneParts - 1}, hostedBase - laneParts, 16},
	} {
		seq = c.seq
		var out bytes.Buffer
		if err := run(c.args, nil, &out); err != nil || !strings.HasPrefix(out.String(), fmt.Sprintf("%d ", c.want)) || strings.Count(out.String(), "\n") != c.n || len(seq) > 0 {
			t.Fatalf("sweep %v drawing %v printed %q (%v), not %d parts from %d", c.args, c.seq, out.String(), err, c.n, c.want)
		}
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

// The hosted and night lanes sweep a seeds range in parts, each recorded on its own: a run cut off keeps the
// parts it finished, and the next run sweeps the rest of that seeds range, a part that failed on a test no
// open issue tracks among them, before it draws a new one. Neither lane sees the other's rows.
func TestARunCutOffKeepsThePartsItFinished(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	pass := writePart(t, filepath.Join(dir, "pass"), "ok internal/x TestX: part 0/16 of 300 seeds in 1 s\n", "60 4 0", "")
	fail := writePart(t, filepath.Join(dir, "fail"), "FAIL internal/x TestX over part 2/16 of 300 seeds\n", "60 4 1", "")
	type part struct{ row, k, shard, shards int }
	for _, lane := range []struct {
		args []string
		base int
	}{{[]string{"next"}, hostedBase}, {[]string{"next", "-night"}, nightBase}} {
		// The band's first seeds range, which no other lane runs.
		k := nightBase + (lane.base-nightBase)/laneParts
		parts := func(args ...string) []part {
			var ps []part
			for _, l := range strings.Split(strings.TrimSpace(sweep(t, slices.Concat(lane.args, args, []string{ledger})...)), "\n") {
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
		if len(first) != laneParts || first[0] != (part{lane.base, k, 0, laneParts}) || first[15] != (part{lane.base + 15, k, 15, laneParts}) {
			t.Fatalf("an empty ledger's run is %v, not the %d parts of seeds range %d", first, laneParts, k)
		}
		record("aaa", first[0].row, pass)
		record("aaa", first[1].row, pass)
		record("aaa", first[1].row, pass) // a second record at one commit adds no row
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
			left := laneParts - c.first
			if got[0] != first[c.first] || len(got) != left+laneParts || got[left-1] != first[15] || got[left].k != k+1 {
				t.Fatalf("next %v after a run cut off in part 3 is %v, not parts %d to 15 of seeds range %d and the next range's", c.args, got, c.first, k)
			}
		}
		for _, p := range first[2:] {
			record("bbb", p.row, pass)
		}
		if got := parts("-commit", "bbb"); len(got) != laneParts || got[0] != (part{lane.base + laneParts, k + 1, 0, laneParts}) {
			t.Fatalf("with seeds range %d swept the run is %v, not every part of the next", k, got)
		}
	}
	rows, err := loadLedger(ledger)
	if err != nil || len(rows) != 2*(laneParts+1) {
		t.Fatalf("the ledger holds %d rows (%v), not %d", len(rows), err, 2*(laneParts+1))
	}
}

// A canary is due 6 days after the last one's rows, caught or not. Its planted failure is no failing test of the
// sweep's rate, settles no part, and counts in the Test health issue only once it was caught.
func TestACanaryIsDueWeeklyAndCountsOnlyForItself(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	caught := floorRow{source: "ledger", jobs: "canary", what: "caught", hours: 192}
	var rows []row
	for _, c := range []struct {
		after time.Duration
		add   []row
		next  int
		due   bool
		yield float64
	}{
		{0, nil, canaryBase, true, 0},
		{time.Hour, []row{{date: now, rng: canaryBase, jobs: 1, cpuMin: 60, result: "fail", failures: []string{"TestToy@1"}}}, 0, false, 0},
		{canaryEvery, nil, canaryBase + 2, true, 0}, // lost: not caught, and not tried again before its week
		{canaryEvery + time.Hour, []row{{date: now.Add(canaryEvery), rng: canaryBase + 2, jobs: 1, result: "fail", failures: []string{"TestToy@2"}},
			{date: now.Add(canaryEvery), rng: canaryBase + 3, jobs: 1, result: "caught", failures: []string{"TestToy@2"}}}, 0, false, 1},
		{2 * canaryEvery, nil, canaryBase + 4, true, 1},
	} {
		rows = append(rows, c.add...)
		at := now.Add(c.after)
		if k, due := nextCanary(rows, at); k != c.next || due != c.due {
			t.Errorf("%v on, the next canary is %d, due %v, not %d, %v", c.after, k, due, c.next, c.due)
		}
		if n, err := ledgerYield(caught, rows, at); n != c.yield || err != nil {
			t.Errorf("%v on, %v canaries count as caught (%v), not %v", c.after, n, err, c.yield)
		}
	}
	var out bytes.Buffer
	rate(rows, &out)
	if strings.Count(out.String(), "\n") != 1 {
		t.Errorf("the canary counts in the sweep's rate:\n%s", out.String())
	}
	draws = 0
	if ps := next(rows, hostedBase, canaryBase, false, "c", nil); ps[0] != hostedBase {
		t.Errorf("the canary's rows moved the hosted lane to %d", ps[0])
	}
}

// Every repeat of a failure on an open issue goes into one comment, edited, which keeps each seed and its replay; a
// comment near GitHub's limit is left as it is and another begun.
func TestRepeatedFailuresShareOneCommentThatKeepsEverySeed(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/bash
echo "$*" >>"$DIR/log"
case "$*" in
"issue list "*) echo 7 ;;
"issue comment "*) n=$(($(cat "$DIR/n" 2>/dev/null || echo 0) + 1)); echo $n >"$DIR/n"; cat >"$DIR/comment-$n" ;;
"api --paginate "*) for f in "$DIR"/comment-*; do [ ! -e "$f" ] || jq -Rsc --argjson id "${f##*-}" '{id: $id, body: .}' "$f"; done ;;
"api -X PATCH "*) cat >"$DIR/comment-$(sed -E 's,.*comments/([0-9]+) .*,\1,' <<<"$*")" ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	fail := func(seed int, commit string) {
		t.Helper()
		log := fmt.Sprintf("    x.go:1: replay: go test ./internal/x -run '^TestX$' -seed %d\nFAIL internal/x TestX over part 0/16 of 300 seeds\n", seed)
		part := writePart(t, filepath.Join(dir, "part"), log, "60 4 1", "", "TestX 2\n")
		sweep(t, "record", "-ledger", filepath.Join(dir, "ledger.tsv"), "-commit", commit, "-range", strconv.Itoa(hostedBase+seed), "-jobs", "1", "-run", "u", part)
	}
	fail(41, "aaa")
	fail(42, "bbb")
	fail(43, "bbb")
	if n := read("n"); n != "1\n" {
		t.Fatalf("three failures of one test made %s comments, not 1:\n%s", strings.TrimSpace(n), read("log"))
	}
	got := read("comment-1")
	for _, want := range []string{"**Seen again 3 times**", "| 41 | aaa |", "| 42 | bbb |", "| 43 | bbb |", "-seed 41`", "-seed 42`", "-seed 43`", "### part, seed 43"} {
		if !strings.Contains(got, want) {
			t.Errorf("the comment lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "### part, seed 42") {
		t.Errorf("the comment keeps more than the newest failure whole:\n%s", got)
	}
	long := strings.Repeat("| 2026-12-17 00:00 | 1 | c | 1 | 2 of 2 | `go test` | `no message` |\n", commentMax/60)
	if err := os.WriteFile(filepath.Join(dir, "comment-1"), []byte("**Seen again 9 times**\n"+long), 0o644); err != nil {
		t.Fatal(err)
	}
	fail(44, "ccc")
	if got := read("comment-2"); !strings.Contains(got, "**Seen again 1 times**") || !strings.Contains(got, "-seed 44`") || !strings.Contains(read("comment-1"), long) {
		t.Errorf("a full comment was not followed by a new one that begins its own count:\n%s", got)
	}
}

// A test with an open issue that breaks another invariant is another bug: it is told in a new comment, which notifies,
// not folded into the one that is edited.
func TestAnotherInvariantOfATrackedTestIsANewComment(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/bash
echo "$1 $2 $3" >>"$DIR/log"
case "$*" in
"issue list "*) echo 7 ;;
"issue comment "*) n=$(($(cat "$DIR/n" 2>/dev/null || echo 0) + 1)); echo $n >"$DIR/n"; cat >"$DIR/comment-$n" ;;
"api --paginate "*) for f in "$DIR"/comment-*; do [ ! -e "$f" ] || jq -Rsc --argjson id "${f##*-}" '{id: $id, body: .}' "$f"; done ;;
"api -X PATCH "*) cat >"$DIR/comment-$(sed -E 's,.*comments/([0-9]+) .*,\1,' <<<"$*")" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	fail := func(seed int, invariant string) {
		log := fmt.Sprintf("--- FAIL: TestX (0.1s)\n    x.go:1: invariant %q broken\n    x.go:1: replay: go test ./internal/x -run '^TestX$' -seed %d\nFAIL internal/x TestX over part 0/16 of 300 seeds\n", invariant, seed)
		part := writePart(t, filepath.Join(dir, "part"), log, "60 4 1", "", "TestX 2\n")
		sweep(t, "record", "-ledger", filepath.Join(dir, "ledger.tsv"), "-commit", "aaa", "-range", strconv.Itoa(hostedBase+seed), "-jobs", "1", "-run", "u", part)
	}
	fail(41, "no read of block 8 is stale")
	fail(42, "no read of block 9 is stale")
	fail(43, "no acknowledged write is lost")
	fail(44, "no read of block 7 is stale")
	n, _ := os.ReadFile(filepath.Join(dir, "n"))
	var all string
	cs, _ := filepath.Glob(filepath.Join(dir, "comment-*"))
	for _, c := range cs {
		b, _ := os.ReadFile(c)
		all += string(b)
	}
	if strings.TrimSpace(string(n)) != "2" {
		t.Errorf("two invariants, one broken over different blocks, made %s comments, not 2", bytes.TrimSpace(n))
	}
	if !strings.Contains(all, "no acknowledged write is lost") {
		t.Errorf("the issue no longer says anywhere that an acknowledged write was lost:\n%s", all)
	}
}

// One part that never finishes must not hold the lane to itself: a run still fills its jobs.
func TestAPartThatNeverFinishesDoesNotHoldTheLane(t *testing.T) {
	var rows []row
	for i := range laneParts {
		if i != 3 {
			rows = append(rows, row{rng: hostedBase + i, commit: "a", jobs: 1, result: "ok"})
		}
	}
	draws = 1
	if ps := next(rows, hostedBase, canaryBase, false, "b", nil); len(ps) < 6 {
		t.Errorf("with part 3 never finishing every run sweeps only %v, of 6 jobs", ps)
	}
}

// Each lane draws from its whole band and no further: the highest draw is the band's last range.
func TestTheHighestDrawIsTheBandsLastRange(t *testing.T) {
	defer func(d func(int) int) { drawRange = d }(drawRange)
	drawRange = func(n int) int { return n - 1 }
	ledger := filepath.Join(t.TempDir(), "none.tsv")
	for _, c := range []struct {
		lane []string
		end  int
	}{{[]string{"next", ledger}, canaryBase}, {[]string{"next", "-night", ledger}, hostedBase}} {
		if got := sweep(t, c.lane...); !strings.HasPrefix(got, fmt.Sprintf("%d ", c.end-laneParts)) {
			t.Errorf("the highest draw of %v is %q, not the last range below %d", c.lane, got, c.end)
		}
	}
}

// A ledger line cut short stops no lane: the sweep plans and records over the rows that can be read.
func TestABadLedgerLineStopsNoSweep(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	rows := "2026-12-17T09:00:00Z\tc\t53687\n"
	for i := range laneParts - 1 {
		rows += row{rng: hostedBase + i, commit: "a", seeds: 1, jobs: 1, result: "ok"}.String() + "\n"
	}
	if err := os.WriteFile(ledger, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sweep(t, "next", "-commit", "b", ledger); !strings.HasPrefix(got, fmt.Sprintf("%d ", hostedBase+laneParts-1)) {
		t.Errorf("past a line cut short, next picked %q", got)
	}
	part := writePart(t, filepath.Join(dir, "p"), "ok internal/a TestA: part 0/16 of 100 seeds in 1 s\n", "60 4 0", "")
	sweep(t, "record", "-ledger", ledger, "-commit", "b", "-range", strconv.Itoa(hostedBase+laneParts-1), "-jobs", "1", "-run", "u", part)
	if got, _ := os.ReadFile(ledger); !strings.HasSuffix(string(got), "\tok\t-\n") {
		t.Errorf("past a line cut short, the part is not recorded:\n%s", got)
	}
}
