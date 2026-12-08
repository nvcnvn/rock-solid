package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/testenv"
)

const tiny = `---- MODULE tiny ----
EXTENDS Naturals
CONSTANT Rule
VARIABLE x
Init == x = 0
Small(n) == n < 3
Step ==
    /\ Small(x) /\ Rule
    /\ \/ x = 0
       \/ x = 1
    /\ x' = IF x = 0 THEN 1 ELSE x + 1
Jump ==
    /\ x > 0
    /\ IF x = 2
       THEN x' = 0
       ELSE IF Rule THEN x' = x ELSE x' = 1
Next == Step \/ \E k \in {1} : Jump /\ k = 1
====
`

// fetchJar runs scripts/models.sh fetch once, which downloads the TLC jar if it is not cached.
var fetchJar = sync.OnceValues(func() ([]byte, error) {
	return exec.Command("../../scripts/models.sh", "fetch").CombinedOutput()
})

// tlcJar is the TLC jar scripts/models.sh runs, fetched by it if missing; the test needs java.
func tlcJar(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("java"); err != nil {
		testenv.Skip(t, "no java to run TLC: %v", err)
	}
	cache := os.Getenv("XDG_CACHE_HOME")
	if cache == "" {
		cache = filepath.Join(os.Getenv("HOME"), ".cache")
	}
	jar := filepath.Join(cache, "rock-solid/tla2tools-1.7.4.jar")
	if out, err := fetchJar(); err != nil {
		testenv.Skip(t, "no TLC jar: scripts/models.sh fetch: %v\n%s", err, out)
	}
	return jar
}

func TestMutantsAreTheGuardsOfEachAction(t *testing.T) {
	jar := tlcJar(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tiny.tla"), []byte(tiny), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("java", "-cp", jar, "tla2sany.xml.XMLExporter", "-o", "tiny.tla")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	muts, err := Mutants(out, "tiny", tiny)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range muts {
		got = append(got, m.Op+" "+m.Text+" -> "+m.With)
	}
	want := []string{
		"Step Small(x) -> TRUE",
		"Step \\/ x = 0 ... -> TRUE",
		"Jump x > 0 -> TRUE",
		"Jump x = 2 -> TRUE",
		"Jump x = 2 -> FALSE",
		"Next k = 1 -> TRUE",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("mutants:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestApplyKeepsTheLayout(t *testing.T) {
	src := "Step ==\n    /\\ a /\\ bb\n    /\\ \\/ c\n       \\/ d\n    /\\ x' = 1"
	one := Apply(src, Mutant{At: span{2, 13, 2, 14}, With: "TRUE"})
	if want := "Step ==\n    /\\ a /\\ TRUE\n    /\\ \\/ c\n       \\/ d\n    /\\ x' = 1"; one != want {
		t.Fatalf("one line:\n%s", one)
	}
	two := Apply(src, Mutant{At: span{3, 8, 4, 11}, With: "TRUE"})
	if want := "Step ==\n    /\\ a /\\ bb\n    /\\ TRUE\n           \n    /\\ x' = 1"; two != want {
		t.Fatalf("two lines:\n%q", two)
	}
}

func TestClassifyReadsTLC(t *testing.T) {
	for out, want := range map[string]Result{
		"Model checking completed. No error has been found.":                           {Verdict: "pass"},
		"Error: Invariant VerdictsJust is violated.\nError: The behavior up to":        {Verdict: "KILLED", Why: "VerdictsJust"},
		"Error: Temporal properties were violated.":                                    {Verdict: "KILLED", Why: "liveness"},
		"Error: The behavior up to this point is:\nError: Attempted to apply function": {Verdict: "ERROR", Why: "Attempted to apply function"},
		"java.lang.OutOfMemoryError: Java heap space":                                  {Verdict: "TIMEOUT", Why: "heap"},
		"Error: TLC threw an unexpected exception.\nThe exception was a java.lang.RuntimeException\n: Attempted to apply function\nError: The behavior up to": {Verdict: "ERROR", Why: "Attempted to apply function"},
		"Error: TLC threw an unexpected exception.\nThe exception was a java.io.IOException: No space left on device":                                         {Verdict: "none", Why: "disk"},
		"Error: when writing the disk (StatePoolWriter.run):":                                                                                                 {Verdict: "none", Why: "disk"},
		"Error: TLC threw an unexpected exception.":                                                                                                           {Verdict: "none", Why: "exception"},
		"Parsing or semantic analysis failed.":                                                                                                                {Verdict: "none", Why: "Parsing or semantic analysis failed"},
		"":                                                                                                                                                    {Verdict: "none", Why: "unknown"},
	} {
		if got := Classify(out, false); got != want {
			t.Errorf("%q: %+v, want %+v", out, got, want)
		}
	}
	if got := Classify("", true); got.Verdict != "TIMEOUT" {
		t.Errorf("timed out: %+v", got)
	}
}

func TestCachedTimeoutOnlyUnderItsOwnLimit(t *testing.T) {
	for _, c := range []struct {
		entry string
		limit time.Duration
		ok    bool
	}{
		{"KILLED\t12.0\tInv\n", time.Hour, true},
		{"pass\t700.0\t\n", time.Minute, true},
		{"TIMEOUT\t600.2\ttime limit\n", 600 * time.Second, true},
		{"TIMEOUT\t600.2\ttime limit\n", 1800 * time.Second, false},
		{"garbage", time.Minute, false},
		{"ERROR\t3.0\tTLC threw an unexpected exception.\n", time.Minute, false},
		{"ERROR\t3.0\twhen writing the disk (StatePoolWriter.run):\n", time.Minute, false},
		{"ERROR\t3.0\tAttempted to apply function\n", time.Minute, true},
	} {
		if _, ok := cached(c.entry, c.limit); ok != c.ok {
			t.Errorf("cached(%q, %v) = %v, want %v", c.entry, c.limit, ok, c.ok)
		}
	}
}

const switches = `---- MODULE switches ----
EXTENDS Naturals
CONSTANTS Bugs, Moves
VARIABLE x
Bug(b) == b \in Bugs
Init == x = 0
Step ==
    /\ x < 3
    /\ "fold" \in Moves
    /\ ~Bug("NeverStep")
    /\ IF Bug("StepTwice") THEN x' = x + 2 ELSE x' = x + 1
Next == Step
====
`

func TestConstantLevelGuardsAreNotMutated(t *testing.T) {
	jar := tlcJar(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "switches.tla"), []byte(switches), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("java", "-cp", jar, "tla2sany.xml.XMLExporter", "-o", "switches.tla")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	muts, err := Mutants(out, "switches", switches)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range muts {
		got = append(got, m.Op+" "+m.Text+" -> "+m.With)
	}
	if want := "Step x < 3 -> TRUE"; strings.Join(got, "\n") != want {
		t.Fatalf("mutants:\n%s\nwant:\n%s", strings.Join(got, "\n"), want)
	}
}

func TestACachedVerdictDoesNotOutliveItsConfiguration(t *testing.T) {
	jar := tlcJar(t)
	const text = "---- MODULE counter ----\nEXTENDS Naturals\nVARIABLE x\nInit == x = 0\nNext == x < 3 /\\ x' = x + 1\nSmall == x < 10\nTiny == x < 2\n====\n"
	r := &runner{jar: jar, heap: "1g", cache: t.TempDir(), module: "counter", workers: 1, stop: context.Background(),
		files: map[string]string{"c.cfg": "INIT Init\nNEXT Next\nCHECK_DEADLOCK FALSE\nINVARIANT Small\n"}}
	if res, err := r.run(text, "c", time.Minute); err != nil || res.Verdict != "pass" {
		t.Fatalf("x < 10: %+v %v", res, err)
	}
	r.files["c.cfg"] = "INIT Init\nNEXT Next\nCHECK_DEADLOCK FALSE\nINVARIANT Tiny\n"
	if res, err := r.run(text, "c", time.Minute); err != nil || res.Verdict != "KILLED" {
		t.Fatalf("x < 2 after the configuration changed: %+v %v", res, err)
	}
}

func TestTheTLCTestsSkipWithoutJavaOutsideCI(t *testing.T) {
	t.Setenv("CI", "")
	bin := t.TempDir()
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.Name() != "java" {
				_ = os.Symlink(filepath.Join(d, e.Name()), filepath.Join(bin, e.Name()))
			}
		}
	}
	t.Setenv("PATH", bin)
	t.Run("guards", TestMutantsAreTheGuardsOfEachAction)
}
