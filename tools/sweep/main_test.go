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
		`--title "sweep: TestPlanted fails at 0123456789ab"`,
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
