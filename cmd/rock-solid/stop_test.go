package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// rep3 is a healthy rep3 cluster's saved answers, nodes 1 to 3 storage and node 10 the one
// control-plane voter, but PG 1.0, whose members on nodes 1 and 2 still recover, so node 3 holds
// its last clean copy.
const rep3 = "testdata/rep3"

func TestSafeToStopExitStatus(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, c := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"1"}, 0, "node-1: safe to stop\n"},
		{[]string{"node-3"}, 1, "node-3: not safe to stop\n  PG 1.0: node-3 holds its last clean copy\n"},
		{[]string{"10"}, 1, "node-10: not safe to stop\n  control-plane group: stopping node-10 leaves 0 of 1 voters up, no majority\n"},
		{nil, ops.ExitUsage, ""},
		{[]string{"0"}, ops.ExitUsage, ""},
		{[]string{"1", "2"}, ops.ExitUsage, ""},
		{[]string{"1", "-o", "yaml"}, ops.ExitUsage, ""},
	} {
		var out, errs strings.Builder
		if code := runSafeToStop(append(c.args, "--from", rep3, "--kubectl", "none"), &out, &errs); code != c.code || out.String() != c.out || (c.code == ops.ExitUsage) != strings.HasPrefix(errs.String(), "usage:") {
			t.Fatalf("safe-to-stop %v exits %d:\n%s%s", c.args, code, out.String(), errs.String())
		}
	}
	var out strings.Builder
	runSafeToStop([]string{"3", "-o", "json", "--from", rep3, "--kubectl", "none"}, &out, &out)
	var s ops.Stop
	if err := json.Unmarshal([]byte(out.String()), &s); err != nil || s.Schema != ops.StopV1 || s.Node != 3 || s.Safe || len(s.Reasons) != 1 {
		t.Fatalf("-o json (%v): %s", err, out.String())
	}
}

// safe-to-stop sends nothing, so it can commit nothing or write an audit entry, and leaves no file:
// no actions log, no saved node list.
func TestSafeToStopWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, n := range []string{"1", "3"} {
		var out strings.Builder
		runSafeToStop([]string{n, "--from", rep3, "--kubectl", "none"}, &out, &out)
	}
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if p != home {
			t.Errorf("safe-to-stop left %s", p)
		}
		return err
	})
}

// maintenance runs safe-to-stop's rule before it sends anything: it refuses, sending nothing, exactly
// the nodes safe-to-stop answers no for, and a dry run prints the no beside the leader's preview.
func TestMaintenanceRefusesWhatSafeToStopRefuses(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, node := range []string{"1", "2", "3", "10"} {
		var out strings.Builder
		no := runSafeToStop([]string{node, "--from", rep3, "--kubectl", "none"}, &out, &out) == 1
		var sent []meta.Admin
		n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
			sent = append(sent, *a)
			return meta.AdminAnswer{}, nil
		}}
		out.Reset()
		code := n.run([]string{"maintenance", node, "-for", "1h", "-yes", "-ctl", "10=127.0.0.1:1", "-from", rep3, "-kubectl", "none"}, strings.NewReader(""), &out, &out)
		if refused := code == 1 && len(sent) == 0 && strings.Contains(out.String(), "is not safe to stop"); refused != no || !no && (code != 0 || len(sent) != 2) {
			t.Fatalf("node %s, safe-to-stop no %v: maintenance exits %d, sent %d:\n%s", node, no, code, len(sent), out.String())
		}
		sent = nil
		out.Reset()
		code = n.run([]string{"maintenance", node, "-for", "1h", "-dry-run", "-ctl", "10=127.0.0.1:1", "-from", rep3, "-kubectl", "none"}, strings.NewReader(""), &out, &out)
		if code != 0 || len(sent) != 1 || strings.Contains(out.String(), "not safe to stop: ") != no {
			t.Fatalf("node %s dry run exits %d, sent %d:\n%s", node, code, len(sent), out.String())
		}
	}
}

// -force takes the mark despite a no, printing the reasons before the command, and the audit
// entry it sends records the override and what it overrode.
func TestMaintenanceForceRecordsTheOverride(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var sent []meta.Admin
	n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		sent = append(sent, *a)
		return meta.AdminAnswer{}, nil
	}}
	var out strings.Builder
	code := n.run([]string{"maintenance", "3", "-for", "1h", "-force", "-yes", "-ctl", "10=127.0.0.1:1", "-from", rep3, "-kubectl", "none"}, strings.NewReader(""), &out, &out)
	reasons, command := strings.Index(out.String(), "not safe to stop, forced past: PG 1.0: node-3 holds its last clean copy\n"), strings.Index(out.String(), "command: ")
	if code != 0 || len(sent) != 2 || reasons < 0 || reasons > command {
		t.Fatalf("exit %d, sent %d:\n%s", code, len(sent), out.String())
	}
	if a := sent[1]; a.DryRun || !a.Force || a.Audit.Args != "3 -for 1h -force -yes -ctl 10=127.0.0.1:1 -from "+rep3+" -kubectl none · overrode: PG 1.0: node-3 holds its last clean copy" {
		t.Fatalf("sent %+v", a)
	}
}

// -force passes a last-copy no, never a majority no: with group 2's voter on node 3 halted,
// stopping node 1 leaves one voter of three up, and maintenance -force on node 1 is refused,
// taking no mark, whatever the leader's own count says.
func TestMaintenanceForceNeverPassesAMajorityNo(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(rep3)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "node-3.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), `"group": 2,`, `"group": 2, "halt_index": 5, "halt_cause": "test",`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code := runSafeToStop([]string{"1", "--from", dir, "--kubectl", "none"}, &out, &out); code != 1 || !strings.Contains(out.String(), "no majority") {
		t.Fatalf("safe-to-stop 1 with node 3's voter halted exits %d:\n%s", code, out.String())
	}
	var marked []meta.Admin
	n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		if !a.DryRun {
			marked = append(marked, *a)
		}
		return meta.AdminAnswer{}, nil
	}}
	out.Reset()
	code := n.run([]string{"maintenance", "1", "-for", "1h", "-force", "-yes", "-ctl", "10=127.0.0.1:1", "-from", dir, "-kubectl", "none"}, strings.NewReader(""), &out, &out)
	if code != 1 || len(marked) != 0 {
		t.Fatalf("maintenance -force past a majority no exits %d, marked %d:\n%s", code, len(marked), out.String())
	}
	out.Reset()
	n.run([]string{"maintenance", "1", "-for", "1h", "-force", "-dry-run", "-ctl", "10=127.0.0.1:1", "-from", dir, "-kubectl", "none"}, strings.NewReader(""), &out, &out)
	if !strings.Contains(out.String(), "refused forced or not") || strings.Contains(out.String(), "forced past") {
		t.Fatalf("a dry run of -force past a majority no:\n%s", out.String())
	}
}
