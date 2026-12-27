package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestJudgeTellsABrokenRunFromAMissedScanAndAFloor(t *testing.T) {
	const replay = "go test ./internal/x -run '^TestX$' -seed 7 -seeds.salt=3"
	for _, c := range []struct {
		name, out string
		want      failure
	}{
		{"a floor", "--- FAIL: TestX (0.1s)\n    x_test.go:9: 14 flushes refused\nFAIL\n", failure{kind: short, line: "x_test.go:9: 14 flushes refused"}},
		{"a seed's run", "--- FAIL: TestX (0.1s)\n    x_test.go:9: seed 7: lost write\n    x_test.go:5: replay: " + replay + "\nFAIL\n",
			failure{broken, "x_test.go:9: seed 7: lost write", replay}},
		{"a scan with no seed left", "--- FAIL: TestX (0.1s)\n    x_test.go:8: caught at seed 4, 1 past its first seed 3\n" +
			"    x_test.go:8: seed 3 passed; none of the scan's 5 seeds from it caught the plant: move its first seed to one that does\n",
			failure{kind: missed, line: "x_test.go:8: seed 3 passed; none of the scan's 5 seeds from it caught the plant: move its first seed to one that does"}},
		{"a scan with its budget spent, and the test's own word after it", "    --- FAIL: TestX/p (0.1s)\n" +
			"        x_test.go:8: seed 3 passed; the test's scan budget ran out after 2 of the scan's 5 seeds: move its first seed to 5 to scan on from there\n" +
			"        x_test.go:9: plant p went unseen\n", failure{kind: missed, line: "x_test.go:9: plant p went unseen"}},
		{"a panic", "--- FAIL: TestX (0.1s)\npanic: held twice [recovered]\n\nx_test.go:9: no log line\n", failure{kind: broken, line: "panic: held twice [recovered]"}},
	} {
		if got := judge(c.out); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestTheTableNamesBrokenRunsFirstAndCountsSalts(t *testing.T) {
	x, y, z := unit{pkg: "./p", test: "TestX"}, unit{pkg: "./p", test: "TestY"}, unit{pkg: "./p", test: "TestZ"}
	got := table([]result{
		{unit: x, failure: failure{kind: short, line: "a floor"}}, {unit: x, failure: failure{kind: short, line: "another"}},
		{unit: y, failure: failure{kind: broken, line: "lost", replay: "go test it"}}, {unit: y}, {unit: z}, {unit: z},
	}, 1, 2, 40, time.Second)
	want := []string{"1/2 ./p TestY [BROKEN]", "salt 0, BROKEN: lost", "go test it", "2/2 ./p TestX [check]", "salt 0, check: a floor",
		"salts: 3 tests at salts 1 to 2 (2 of the 40 asked for: WITHIN ended it) in 1s: 2 failed at some salt; runs failed: 1 BROKEN, 0 scan, 2 check, 0 late"}
	var lines []string
	for l := range strings.Lines(got) {
		lines = append(lines, strings.TrimSpace(l))
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("got\n%s", got)
	}
}

func TestSaltedTestsAreThoseThatReachARun(t *testing.T) {
	t.Chdir("../..")
	got, err := saltedTests("./internal/loop/nettest")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "TestSuiteOnTheSimulatedNetwork") {
		t.Fatalf("%v", got)
	}
}
