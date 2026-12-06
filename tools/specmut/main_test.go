package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestMutantsAreTheGuardsOfEachAction(t *testing.T) {
	jar := filepath.Join(os.Getenv("HOME"), ".cache/rock-solid/tla2tools-1.7.4.jar")
	if _, err := os.Stat(jar); err != nil {
		t.Skip("no TLC jar; scripts/models.sh fetch downloads it")
	}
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
	jar := filepath.Join(os.Getenv("HOME"), ".cache/rock-solid/tla2tools-1.7.4.jar")
	if _, err := os.Stat(jar); err != nil {
		t.Skip("no TLC jar; scripts/models.sh fetch downloads it")
	}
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
	jar := filepath.Join(os.Getenv("HOME"), ".cache/rock-solid/tla2tools-1.7.4.jar")
	if _, err := os.Stat(jar); err != nil {
		t.Skip("no TLC jar; scripts/models.sh fetch downloads it")
	}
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
