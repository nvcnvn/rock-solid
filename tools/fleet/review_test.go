package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The loop running when this lands is a binary built from main before it, and it launches the swept
// commit's fleet-chunk.sh as `fleet-chunk.sh out seeds-range shard shards jobs mem-gb`.
func TestASweepChunkRunsFromTheArgumentsOfALoopBuiltBefore(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../scripts/fleet-chunk.sh")
	if err != nil {
		t.Fatal(err)
	}
	part := "#!/bin/sh\necho \"$SEEDS_RANGE $SHARD $SHARDS $JOBS\" >\"$OUT/ran\"\n"
	for name, body := range map[string]string{"fleet-chunk.sh": string(script), "sweep-part.sh": part} {
		if err := os.WriteFile(filepath.Join(d, "scripts", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", d)
	out := filepath.Join(d, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("scripts/fleet-chunk.sh", out, "5", "1", "4", "8", "12")
	cmd.Dir = d
	log, _ := cmd.CombinedOutput()
	got, _ := os.ReadFile(filepath.Join(out, "ran"))
	exit, _ := os.ReadFile(filepath.Join(out, "exit"))
	if string(got) != "5 1 4 8\n" {
		t.Errorf("an old loop's sweep chunk ran sweep-part.sh with %q, want \"5 1 4 8\\n\" (exit %q, log %q)", got, exit, log)
	}
}

// A host that stopped answering hours ago still lists the slice it ran; the loop cuts every slice
// after its minutes, so that slice is no longer running anywhere the fleet can see, and the run's
// last units must go to a host that answers, or the run never ends.
func TestALostHostsSliceIsTakenByAnother(t *testing.T) {
	d := t.TempDir()
	run := mutRun{ID: "compare-1", Model: "compare", Commit: "0123456789abcdef0123"}
	dir := filepath.Join(d, "mutate", run.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(run)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p1of2.md"), []byte("## compare: 0 mutants on ci.cfg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ago := time.Now().Add(-6 * time.Hour)
	f := &fleet{dir: d, repo: d, minutes: 15, hosts: []host{
		{name: "sys2", cores: 8, memGB: 20, policy: "always", ssh: []string{"false"}},
		{name: "lap", cores: 8, memGB: 8, policy: "always", ssh: []string{"false"}},
	}, state: map[string]*hostState{
		"sys2": {Swept: true},
		"lap": {Probed: ago, Note: "unreachable: exit status 255", Chunk: &chunk{ID: "lap-x", Commit: run.Commit, Jobs: 2,
			Started: ago, Mut: &mutPart{Run: run.ID, Model: run.Model, Part: 2, Parts: 2}}},
	}}
	// The host's ssh is `false`, so a slice it starts fails at its launch: an error says it tried.
	started, err := f.startMut(context.Background(), f.hosts[0], f.state["sys2"], 8, 20)
	if !started && err == nil {
		t.Fatal("the run's last slice stays with a host lost 6 hours ago: no host takes it, and the run never ends")
	}
}
