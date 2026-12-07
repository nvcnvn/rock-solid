package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// On the fixture package the seeded test kills the mutants that change Max, the unit tests those
// that change Min (the planted-bug test, which fails if run, does not run, nor does the seeded test
// in the unit tier), the equivalent ones survive, one that does not compile is BUILD, and a second
// run reads every verdict from the cache.
func TestTheFixturesMutantsAreKilledSurviveOrDoNotBuild(t *testing.T) {
	src, err := os.ReadFile("testdata/fixture/fixture.go")
	if err != nil {
		t.Fatal(err)
	}
	muts, err := Mutants("fixture.go", src, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Max condition to true": "KILLED", "Max < to <=": "SURVIVED", "Max drop return": "KILLED", "Sum drop call": "BUILD",
		"Min condition to true": "KILLED", "Min > to >=": "SURVIVED", "Min drop return": "KILLED"}
	if len(muts) != len(want) {
		t.Fatalf("%d mutants, want %d: %+v", len(muts), len(want), muts)
	}
	r := &runner{pkg: "testdata/fixture", cache: t.TempDir(), tree: "fixture", seeded: []string{"TestMaxIsTheLarger"}, jobs: 2, limit: time.Minute, stop: context.Background()}
	for range 2 {
		rows, tests, err := r.Classify(muts, []Seeded{{"TestMaxIsTheLarger", 20}, unitTests})
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range muts {
			if got := rows[i].res.Verdict; got != want[m.Func+" "+m.Op] {
				t.Errorf("%s %s at line %d: %s, want %s", m.Func, m.Op, m.Line, got, want[m.Func+" "+m.Op])
			}
			if by := map[string]string{"Max": "TestMaxIsTheLarger", "Min": "unit tests"}[m.Func]; rows[i].res.Verdict == "KILLED" && rows[i].test != by {
				t.Errorf("%s %s killed by %s, want %s", m.Func, m.Op, rows[i].test, by)
			}
		}
		table := Table(r.pkg, muts, tests, rows)
		if !strings.Contains(table, "on unit tests TestMaxIsTheLarger(20)\n") ||
			!strings.Contains(table, "| Max | fixture.go:7 | < to <= | `a < b` -> `<=` | SURVIVED |  |  |") ||
			!strings.Contains(table, "| Max | fixture.go:8 | drop return | `return b` -> `nothing` | KILLED | Max(") ||
			!strings.Contains(table, "| Min | fixture.go:26 | drop return | `return b` -> `nothing` | KILLED | Min of 1 and 2 is not 1 | unit tests |") ||
			!strings.Contains(table, "| BUILD | fixture.go:16:2: declared and not used: add |") || !strings.HasSuffix(table, "KILLED 4, BUILD 1, SURVIVED 2, TIMEOUT 0\n") {
			t.Errorf("table:\n%s", table)
		}
		// With no test process a run that missed the cache would see every test pass.
		r.jobs = 0
	}
}

// A test named outside scripts/seeds.sh's list runs at its own seeds, and kills what it catches; a
// planted-bug test is never picked.
func TestANamedTestOutsideTheSeedsListRunsAtItsOwnSeeds(t *testing.T) {
	script := "tests=\"\ntestdata/fixture TestMaxIsTheLarger 20\ntestdata/fixture TestPlantedBugsFailTheRun 5\n\"\n"
	if got, err := Pick(script, "testdata/fixture", nil); err != nil || !slices.Equal(got, []Seeded{unitTests, {"TestMaxIsTheLarger", 20}}) {
		t.Errorf("with no names: %v %v", got, err)
	}
	if got, err := Pick(script, "testdata/fixture", []string{"TestPlantedBugsFailTheRun"}); err == nil {
		t.Errorf("a named planted-bug test was picked: %v", got)
	}
	tests, err := Pick(script, "testdata/fixture", []string{"TestMinIsTheSmaller", "TestMaxIsTheLarger"})
	if err != nil || !slices.Equal(tests, []Seeded{{"TestMinIsTheSmaller", 0}, {"TestMaxIsTheLarger", 20}}) {
		t.Fatalf("named: %v %v", tests, err)
	}
	src, err := os.ReadFile("testdata/fixture/fixture.go")
	if err != nil {
		t.Fatal(err)
	}
	muts, err := Mutants("fixture.go", src, regexp.MustCompile(`:Min$`))
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{pkg: "testdata/fixture", jobs: 2, limit: time.Minute, stop: context.Background()}
	rows, _, err := r.Classify(muts, tests[:1])
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range muts {
		if got := rows[i].res.Verdict; got != map[string]string{"> to >=": "SURVIVED"}[m.Op] && got != "KILLED" {
			t.Errorf("Min %s: %s", m.Op, got)
		}
	}
}

// A unit test that fails kills the mutant even when another test of the unit tier's process hangs
// on it: Min's dropped return fails TestMinIsTheSmaller at once and hangs TestMinStopsPastTheSmaller.
func TestAUnitTestsFailureKillsThoughAnotherOfTheTierHangs(t *testing.T) {
	src, err := os.ReadFile("testdata/fixture/fixture.go")
	if err != nil {
		t.Fatal(err)
	}
	muts, err := Mutants("fixture.go", src, regexp.MustCompile(`:Min$`))
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{pkg: "testdata/fixture", seeded: []string{"TestMaxIsTheLarger"}, jobs: 2, limit: 5 * time.Second, stop: context.Background()}
	rows, _, err := r.Classify(muts, []Seeded{unitTests})
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range muts {
		if m.Op == "drop return" && rows[i].res.Verdict != "KILLED" {
			t.Errorf("Min drop return: %s %s, want KILLED by TestMinIsTheSmaller", rows[i].res.Verdict, rows[i].res.Why)
		}
	}
}

func TestSeededTestsAreReadFromTheSeedsScriptsList(t *testing.T) {
	script, err := os.ReadFile("../../scripts/seeds.sh")
	if err != nil {
		t.Fatal(err)
	}
	got := SeededTests(string(script), "internal/fsclient")
	found := false
	for _, s := range got {
		found = found || s == Seeded{"TestTheTruncateRunKeepsItsInvariants", 150}
	}
	if !found || len(SeededTests(string(script), "internal/fsclient/x")) != 0 {
		t.Errorf("internal/fsclient's seeded tests: %v", got)
	}
}

func TestWhyIsTheFailurePastADumpsHeaders(t *testing.T) {
	out := "--- FAIL: TestX (1.0s)\n    run_test.go:12: state:\n    run_test.go:40: seed 3: invariant \"x\" broken\n"
	if got := why(out); got != `seed 3: invariant "x" broken` {
		t.Errorf("why %q", got)
	}
}

// A test process ended by a signal while gomut itself was not stopped, as when the fleet's SIGTERM
// to a slice's process group reaches the test processes before gomut's own handler has run, gives
// no verdict: it is not KILLED and nothing is cached (gomut review, blocker 1).
func TestATestProcessEndedBySignalIsNoVerdict(t *testing.T) {
	cache := t.TempDir()
	r := &runner{pkg: "testdata/signaled", cache: cache, tree: "signaled", jobs: 2, limit: time.Minute, stop: context.Background()}
	bin, out, err := r.build(t.TempDir(), nil)
	if err != nil || bin == "" {
		t.Fatalf("build: %v %s", err, out)
	}
	res, err := r.run("", bin, Seeded{"TestEndedBySignal", 4}, time.Minute)
	entries, _ := os.ReadDir(cache)
	if err == nil && res.Verdict == "KILLED" || len(entries) != 0 {
		t.Errorf("a signalled test process gave %+v, err %v, and %d cache entries", res, err, len(entries))
	}
}

// A change to a package the mutated one imports gives verdicts of its own: the cache does not
// answer with the verdict the old dependency gave (gomut review, blocker 2).
func TestADependencysChangeIsNotAnsweredFromTheCache(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n\ngo 1.27\n")
	write("scripts/seeds.sh", "tests=\"\nfix TestF 4\n\"\n")
	write("dep/dep.go", "package dep\n\nfunc Cut() int { return 10 }\n")
	write("fix/fix.go", "package fix\n\nimport \"example.com/m/dep\"\n\nfunc F(x int) int {\n\tif x > dep.Cut() {\n\t\treturn 1\n\t}\n\treturn 0\n}\n")
	write("fix/fix_test.go", `package fix

import (
	"flag"
	"testing"

	"example.com/m/dep"
)

var _, _ = flag.Int("seeds", 0, ""), flag.String("seeds.shard", "", "")

func TestF(t *testing.T) {
	for _, x := range []int{3, 4} {
		want := 0
		if x > dep.Cut() {
			want = 1
		}
		if F(x) != want {
			t.Fatalf("F(%d) = %d", x, F(x))
		}
	}
}
`)
	t.Chdir(dir)
	cache := filepath.Join(dir, "cache")
	verdict := func() string {
		f, err := os.CreateTemp(dir, "table")
		if err != nil {
			t.Fatal(err)
		}
		stdout := os.Stdout
		os.Stdout = f
		err = run(context.Background(), "fix", nil, "", cache, 0, 1, 1, time.Minute, false)
		os.Stdout = stdout
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		table, _ := os.ReadFile(f.Name())
		for _, l := range strings.Split(string(table), "\n") {
			if strings.Contains(l, "| > to >= |") {
				return cells(l)
			}
		}
		t.Fatalf("no > to >= row in:\n%s", table)
		return ""
	}
	if v := verdict(); v != "SURVIVED" {
		t.Fatalf("with Cut 10 the flip is %s, want SURVIVED", v)
	}
	write("dep/dep.go", "package dep\n\nfunc Cut() int { return 3 }\n")
	if v := verdict(); v != "KILLED" {
		t.Errorf("with Cut 3 the flip is %s, want KILLED: F(3) is 1", v)
	}
}

// cells is the Verdict cell of a table row.
func cells(row string) string {
	return strings.TrimSpace(strings.Split(row, "|")[5])
}

// A seeded test the binary does not hold is an error, not a pass every mutant survives.
func TestATestTheBinaryLacksIsAnError(t *testing.T) {
	r := &runner{pkg: "testdata/fixture", jobs: 1, limit: time.Minute, stop: context.Background()}
	bin, out, err := r.build(t.TempDir(), nil)
	if err != nil || bin == "" {
		t.Fatalf("build: %v %s", err, out)
	}
	if res, err := r.run("", bin, Seeded{"TestRenamedAway", 4}, time.Minute); err == nil {
		t.Errorf("a missing test gave %+v", res)
	}
}
