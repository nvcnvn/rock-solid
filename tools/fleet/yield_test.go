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

// A host's owner gets it back within a minute whatever another host's chunk does: a record that
// hangs on GitHub (git, gh) for one host must not hold back the yield of another.
func TestAHangingRecordDoesNotDelayAnotherHostsYield(t *testing.T) {
	d := t.TempDir()
	home, bin := filepath.Join(d, "home"), filepath.Join(d, "bin")
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".claude/bin/res"), "#!/bin/sh\necho 'capacity 8 cpu 16 GB; running 0 cpu 0 GB; free 8 cpu 16 GB'\n", 0o755)
	write(filepath.Join(bin, "git"), "#!/bin/sh\nexec sleep 30\n", 0o755)
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	now := time.Now()
	closed := now.Add(2*time.Hour).Format("15:04") + "-" + now.Add(3*time.Hour).Format("15:04")
	const commit = "0123456789abcdef0123456789abcdef01234567"
	finished := &chunk{ID: "a-1", Commit: commit, Out: filepath.Join(d, "out", "a-1"), Range: 1 << 30, Units: 1, Started: now}
	write(filepath.Join(finished.Out, "exit"), "0\n", 0o644)
	write(filepath.Join(finished.Out, "meta"), "60 1 0\n", 0o644)

	running := exec.Command("sleep", "60")
	running.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	defer running.Process.Kill()
	ended := make(chan struct{})
	go func() { running.Wait(); close(ended) }()
	yielding := &chunk{ID: "b-1", Commit: commit, Out: filepath.Join(d, "b-out"), Range: 1<<30 + 1, Units: 1, Started: now}
	write(filepath.Join(yielding.Out, "outer"), strconv.Itoa(running.Process.Pid), 0o644)

	f := &fleet{dir: d, repo: d, ref: "x", minutes: 15,
		hosts: []host{{name: "a", cores: 1, memGB: 8, policy: "always"}, {name: "b", cores: 1, memGB: 8, policy: closed}},
		state: map[string]*hostState{"a": {Chunk: finished}, "b": {Chunk: yielding}}}
	ctx, cancel := context.WithCancel(context.Background())
	passed := make(chan struct{})
	go func() { f.pass(ctx); close(passed) }()
	defer func() { cancel(); <-passed }()
	select {
	case <-ended:
	case <-time.After(15 * time.Second):
		t.Fatalf("host b's window closed, and its chunk still ran 15 s later while host a's record hung")
	}
}
