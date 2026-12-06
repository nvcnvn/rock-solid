package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func mark(parts ...[2]int) *[mutUnits]bool {
	var m [mutUnits]bool
	for _, p := range parts {
		for _, u := range partUnits(p[0], p[1]) {
			m[u] = true
		}
	}
	return &m
}

func TestMutationSlicesSplitARunAndResumeOnTheirHost(t *testing.T) {
	none := mark()
	for _, tc := range []struct {
		name                    string
		done, running, heldElse *[mutUnits]bool
		held                    *mutPart
		w, wantPart, wantParts  int
	}{
		{"a fresh run's first slice", none, none, none, nil, 8, 1, 8},
		{"past a running slice", none, mark([2]int{1, 8}), none, nil, 8, 2, 8},
		{"the slice the host was cut short in", none, mark([2]int{1, 8}), none, &mutPart{Part: 5, Parts: 8}, 8, 5, 8},
		{"not a held slice another host finished", mark([2]int{5, 8}), none, none, &mutPart{Part: 5, Parts: 8}, 8, 1, 8},
		{"past a slice another host holds", none, none, mark([2]int{1, 8}), nil, 8, 2, 8},
		{"narrower where a wide slice left units", mark([2]int{2, 8}, [2]int{3, 8}, [2]int{4, 8}, [2]int{5, 8}, [2]int{6, 8},
			[2]int{7, 8}, [2]int{8, 8}, [2]int{1, 16}), none, none, nil, 8, 9, 16},
		{"another host's slice once nothing else is left", mark([2]int{2, 2}), none, mark([2]int{1, 2}), nil, 32, 1, 2},
	} {
		part, parts, ok := pickPart(tc.done, tc.running, tc.heldElse, tc.held, tc.w)
		if !ok || part != tc.wantPart || parts != tc.wantParts {
			t.Errorf("%s: picked %d/%d (%v), want %d/%d", tc.name, part, parts, ok, tc.wantPart, tc.wantParts)
		}
	}
	if part, parts, ok := pickPart(mark([2]int{1, 1}), none, none, nil, 8); ok {
		t.Errorf("a run with every unit done gave part %d/%d", part, parts)
	}
	if _, _, ok := pickPart(mark([2]int{1, 2}), mark([2]int{2, 2}), none, nil, 8); ok {
		t.Errorf("a run whose last units run elsewhere gave a slice")
	}
	if mutWidth(12) != 8 || mutWidth(1) != 1 || mutWidth(100) != mutUnits {
		t.Errorf("widths %d %d %d", mutWidth(12), mutWidth(1), mutWidth(100))
	}
}

func TestSliceTablesMergeIntoOneRunsTable(t *testing.T) {
	a := "## compare: 2 mutants on ci-release.cfg ci.cfg\n\n" +
		"| Action | Guard | Mutant | Verdict | By | Configuration | s |\n| --- | --- | --- | --- | --- | --- | --- |\n" +
		"| Write | compare.tla:40 | `x \\| y` -> TRUE | KILLED | Safe | ci.cfg | 3 |\n" +
		"| Ack | compare.tla:9 | `a` -> TRUE | SURVIVED |  |  | 70 |\n\n" +
		"KILLED 1, ERROR 0, SURVIVED 1, TIMEOUT 0\n\n" +
		"| Negative | Constant off | Guard mutants (line verdict) |\n| --- | --- | --- |\n" +
		"| neg-a.cfg | RuleA | 40 KILLED |\n| neg-b.cfg | RuleB | none |\n"
	b := "## compare: 1 mutants on ci.cfg ci-release.cfg\n\n" +
		"| Action | Guard | Mutant | Verdict | By | Configuration | s |\n| --- | --- | --- | --- | --- | --- | --- |\n" +
		"| Read | compare.tla:12 | `b` -> FALSE | TIMEOUT |  | ci.cfg | 60 |\n\n" +
		"KILLED 0, ERROR 0, SURVIVED 0, TIMEOUT 1\n\n" +
		"| Negative | Constant off | Guard mutants (line verdict) |\n| --- | --- | --- |\n" +
		"| neg-a.cfg | RuleA | 12 TIMEOUT |\n| neg-b.cfg | RuleB | none |\n"
	want := "## compare: 3 mutants on ci-release.cfg ci.cfg\n\n" +
		"| Action | Guard | Mutant | Verdict | By | Configuration | s |\n| --- | --- | --- | --- | --- | --- | --- |\n" +
		"| Ack | compare.tla:9 | `a` -> TRUE | SURVIVED |  |  | 70 |\n" +
		"| Read | compare.tla:12 | `b` -> FALSE | TIMEOUT |  | ci.cfg | 60 |\n" +
		"| Write | compare.tla:40 | `x \\| y` -> TRUE | KILLED | Safe | ci.cfg | 3 |\n\n" +
		"KILLED 1, ERROR 0, SURVIVED 1, TIMEOUT 1\n\n" +
		"| Negative | Constant off | Guard mutants (line verdict) |\n| --- | --- | --- |\n" +
		"| neg-a.cfg | RuleA | 12 TIMEOUT, 40 KILLED |\n| neg-b.cfg | RuleB | none |\n"
	if got := mergeTables([]string{a, b}); got != want {
		t.Errorf("merged:\n%s\nwant:\n%s", got, want)
	}
}

// A mutation slice gives its host back to the sweep after its minutes, as a sweep chunk is sized to;
// a sweep chunk as old runs on.
func TestAMutationSliceEndsAfterItsMinutes(t *testing.T) {
	d := t.TempDir()
	home := filepath.Join(d, "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := "#!/bin/sh\necho 'capacity 8 cpu 16 GB; running 0 cpu 0 GB; free 8 cpu 16 GB'\n"
	if err := os.WriteFile(filepath.Join(home, ".claude/bin/res"), []byte(res), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	started := time.Now().Add(-20 * time.Minute)
	f := &fleet{dir: d, repo: d, ref: "x", minutes: 15, state: map[string]*hostState{}}
	procs := map[string]*exec.Cmd{}
	for _, name := range []string{"mut", "sweep"} {
		p := exec.Command("sleep", "60")
		p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		defer p.Process.Kill()
		procs[name] = p
		c := &chunk{ID: name, Commit: "0123456789abcdef", Out: filepath.Join(d, name), Started: started}
		if name == "mut" {
			c.Mut = &mutPart{Run: "compare-1", Model: "compare", Part: 1, Parts: 8}
		}
		if err := os.MkdirAll(c.Out, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.Out, "outer"), []byte(strconv.Itoa(p.Process.Pid)), 0o644); err != nil {
			t.Fatal(err)
		}
		f.hosts = append(f.hosts, host{name: name, cores: 8, memGB: 16, policy: "always"})
		f.state[name] = &hostState{Chunk: c}
	}
	got := f.yieldAll(context.Background())
	if got["mut"].yielded == "" || got["sweep"].yielded != "" {
		t.Fatalf("yielded mutation %q, sweep %q", got["mut"].yielded, got["sweep"].yielded)
	}
	ended := make(chan error, 1)
	go func() { ended <- procs["mut"].Wait() }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the mutation slice still ran 10 s after its minutes were up")
	}
	if err := procs["sweep"].Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the sweep chunk ended: %v", err)
	}
}
