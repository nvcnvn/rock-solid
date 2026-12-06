package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
