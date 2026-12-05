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

func sweep(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(args, nil, &out); err != nil {
		t.Fatalf("sweep %v: %v", args, err)
	}
	return out.String()
}

func TestSweepRangesDoNotOverlap(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "ledger.tsv")
	pass := writePart(t, filepath.Join(dir, "pass"), "ok internal/x TestX: part 0/1 of 300 seeds in 1 s\n", "60 4 0", "")
	fail := writePart(t, filepath.Join(dir, "fail"), "FAIL internal/x TestX over part 0/1 of 300 seeds\n", "60 4 1", "")
	cancelled := filepath.Join(dir, "cancelled")
	commits := []string{"aaa", "bbb", "aaa", "aaa", "ccc", "bbb", "aaa"}
	parts := [][]string{{pass}, {fail}, {fail}, {cancelled}, {pass}, {pass}, {pass, pass}}
	for i, c := range commits {
		lane := []string{"next", ledger}
		if i%2 == 1 {
			lane = []string{"next", "-night", ledger}
		}
		k := strings.TrimSpace(sweep(t, lane...))
		sweep(t, append([]string{"record", "-dry-run", "-ledger", ledger, "-commit", c, "-range", k, "-jobs", strconv.Itoa(len(parts[i])), "-run", "u"}, parts[i]...)...)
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
	if len(rows) != len(commits) {
		t.Fatalf("the ledger holds %d ranges, not %d", len(rows), len(commits))
	}
	for _, n := range []int{4, 300, 20000} {
		swept := map[int]int{}
		for i, r := range rows {
			if r.rng < 1 {
				t.Fatalf("range %d of %s is the gate's range 0", r.rng, r.commit)
			}
			for s := r.rng * n; s < (r.rng+1)*n; s++ {
				if j, ok := swept[s]; ok {
					t.Fatalf("sweeps %d and %d both ran seed %d of a test of %d seeds", j, i, s, n)
				}
				swept[s] = i
			}
		}
	}
	if got := sweep(t, "next", ledger); got != "5\n" {
		t.Fatalf("next after four hosted ranges and three night ones is %q, not 5", got)
	}
	if got, want := sweep(t, "next", "-night", ledger), fmt.Sprintf("%d\n", nightBase+3); got != want {
		t.Fatalf("next -night after three night ranges is %q, not %q", got, want)
	}
	if got := sweep(t, "next", filepath.Join(dir, "none.tsv")); got != "1\n" {
		t.Fatalf("next with no ledger is %q, not 1", got)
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
		writePart(t, filepath.Join(dir, "sweep-part-1"), failing(1234), "600 4 1", "$ rock-solid status --from /tmp/TestPlanted-1234/t000020.000000\nNOT ENOUGH READ\n", "2"),
		writePart(t, filepath.Join(dir, "sweep-part-2"), failing(1250), "600 4 1", "", "1"),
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
		k := strings.TrimSpace(sweep(t, lane...))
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
	if got, want := sweep(t, "next", "-night", ledger), fmt.Sprintf("%d\n", nightBase+1); got != want {
		t.Fatalf("fleet rows moved the night lane's next to %q, not %q", got, want)
	}
	for _, n := range []int{4, 300, 20000} {
		swept := map[int]int{}
		for i, r := range rows {
			lo, hi := r.rng*n, (r.rng+1)*n
			if lane(r.rng) == 2 {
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
