package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// savedVoter writes a control-plane voter's facts, leading or not, as a saved answer and returns its directory.
func savedVoter(t *testing.T, leads bool) string {
	t.Helper()
	f := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Release: 1, Roles: []string{"control-plane"}},
		Replicas: []ops.Replica{{Group: 1, ID: 1, Applied: 9}}, Ctl: &ops.Ctl{}}
	if leads {
		f.Replicas[0].Leader, f.Replicas[0].Lease, f.Leader = 1, true, &ops.Leader{}
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "node-1.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Every node action is refused at once, as waiting, while the control plane has no leader, and nothing is sent.
func TestActionsNeedTheLeader(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := savedVoter(t, false)
	n := nodeAct{send: func(adminConfig, *meta.Admin) (meta.AdminAnswer, error) {
		t.Fatal("a command was sent with no leader")
		return meta.AdminAnswer{}, nil
	}}
	for _, args := range [][]string{{"maintenance", "3", "-for", "1h"}, {"refill", "3"}, {"hold", "3", "-end"}, {"out-of-service", "3"}} {
		var out, errs strings.Builder
		code := n.run(append(args, "-yes", "-ctl", "1=127.0.0.1:1", "-from", dir, "-kubectl", "none"), strings.NewReader(""), &out, &errs)
		if code != 1 || !strings.HasPrefix(errs.String(), "rock-solid: waiting: no control-plane leader") {
			t.Fatalf("%v exits %d: %s%s", args, code, out.String(), errs.String())
		}
	}
}

// out-of-service checks Kubernetes reports the node NotReady, commits the fact, and only then
// taints the node; a refused fact taints nothing, and --end checks Ready, ends the fact, then
// removes the taint.
func TestTaintAfterCommit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	tmp := t.TempDir()
	calls := filepath.Join(tmp, "calls")
	kubectl := filepath.Join(tmp, "kubectl")
	script := `#!/bin/sh
echo "kubectl $*" >> ` + calls + `
case "$1 $2" in
"get node") printf %s "$FAKE_READY" ;;
"config view") printf ops-user ;;
esac
`
	if err := os.WriteFile(kubectl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := savedVoter(t, true)
	var sent []meta.Admin
	refused, refusedSend := "", ""
	var sendErr error
	n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		f, err := os.OpenFile(calls, os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, _ = f.WriteString(map[bool]string{false: "send\n", true: "preview\n"}[a.DryRun])
			_ = f.Close()
		}
		if a.DryRun {
			return meta.AdminAnswer{Refused: refused, Preview: &chunkstore.Delta{}}, nil
		}
		sent = append(sent, *a)
		return meta.AdminAnswer{Refused: refused + refusedSend}, sendErr
	}}
	run := func(ready string, extra ...string) (int, []string) {
		t.Helper()
		_ = os.Remove(calls)
		if err := os.WriteFile(calls, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_READY", ready)
		var out strings.Builder
		code := n.run(append([]string{"out-of-service", "3", "-yes", "-ctl", "1=127.0.0.1:1", "-from", dir, "-kubectl", kubectl, "-kube-node", "worker-3"}, extra...), strings.NewReader(""), &out, &out)
		b, _ := os.ReadFile(calls)
		var steps []string
		for l := range strings.Lines(string(b)) {
			if f := strings.Fields(l); f[0] == "send" || f[0] == "preview" || f[1] == "taint" || f[1] == "get" {
				steps = append(steps, strings.TrimSpace(l))
			}
		}
		return code, steps
	}
	if code, steps := run("False"); code != 0 || strings.Join(steps, "|") != `kubectl get node -o jsonpath={.status.conditions[?(@.type=="Ready")].status} -- worker-3|preview|send|kubectl taint nodes --overwrite -- worker-3 node.kubernetes.io/out-of-service=nodeshutdown:NoExecute` {
		t.Fatalf("NotReady: exit %d after %q", code, steps)
	}
	if a := sent[0]; a.Op != meta.AdminOutOfService || a.Node != 3 || a.End || a.Audit.Command != "node out-of-service" || a.Audit.Operator != "ops-user" || !strings.HasPrefix(a.Audit.Args, "3 -yes") {
		t.Fatalf("sent %+v", a)
	}
	if code, steps := run("True"); code != 1 || len(steps) != 1 {
		t.Fatalf("Ready: exit %d after %q", code, steps)
	}
	refused = "node 3: meta: a session of the node is not fenced with its fence acknowledged"
	if code, steps := run("False"); code != 1 || len(steps) != 2 || steps[1] != "preview" {
		t.Fatalf("refused: exit %d after %q", code, steps)
	}
	refused, refusedSend = "", "node 3: the committed state refused it before it committed"
	if code, steps := run("False"); code != 1 || strings.Join(steps[1:], "|") != "preview|send" {
		t.Fatalf("a send refused after its dry run passed: exit %d after %q", code, steps)
	}
	refusedSend, sendErr = "", errors.New("no answer from the control-plane leader within 30s")
	if code, steps := run("False"); code != 1 || strings.Join(steps[1:], "|") != "preview|send" {
		t.Fatalf("a send not answered: exit %d after %q", code, steps)
	}
	sendErr = nil
	if code, steps := run("True", "-end"); code != 0 || len(steps) != 4 || steps[2] != "send" || steps[3] != "kubectl taint nodes -- worker-3 node.kubernetes.io/out-of-service-" {
		t.Fatalf("--end: exit %d after %q", code, steps)
	}
	if !sent[len(sent)-1].End {
		t.Fatal("--end sent no end")
	}
}

// -dry-run sends the action as a dry run alone and prints the leader's preview, the PGs left
// writing to the fewest up members first.
func TestDryRunSendsThePreviewAlone(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := savedVoter(t, true)
	maint := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 1, Mark: chunkstore.MarkMaint}, {Disk: 2}, {Disk: 3, Mark: chunkstore.MarkDown}}}
	pair := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 1, Mark: chunkstore.MarkMaint}, {Disk: 4}, {Disk: 5}, {Disk: 6, Leaving: true}}}
	var sent []meta.Admin
	n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		sent = append(sent, *a)
		return meta.AdminAnswer{Preview: &chunkstore.Delta{Entries: []chunkstore.DeltaEntry{{PG: core.PGID{Pool: 1, Index: 2}, Entry: pair}, {PG: core.PGID{Pool: 1, Index: 7}, Entry: maint}}}}, nil
	}}
	var out, errs strings.Builder
	code := n.run([]string{"maintenance", "1", "-for", "1h", "-dry-run", "-ctl", "1=127.0.0.1:1", "-from", dir, "-kubectl", "none"}, strings.NewReader(""), &out, &errs)
	want := "preview: 2 PGs change\n  PG 1.7, 1 up: disk 1 maintenance, disk 2 up, disk 3 down\n  PG 1.2, 2 up: disk 1 maintenance, disk 4 up, disk 5 up, disk 6 up leaving\n"
	if code != 0 || len(sent) != 1 || !sent[0].DryRun || sent[0].Op != meta.AdminMaintenance || !strings.Contains(out.String(), want) {
		t.Fatalf("exit %d, sent %+v, printed %s%s", code, sent, out.String(), errs.String())
	}
}

// -dry-run wins over -yes in any order: the UI's preview appends -dry-run after whatever the page's
// fields hold, so a "for" field holding "1h -yes" still sends only the preview.
func TestDryRunWinsOverYes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := savedVoter(t, true)
	for _, args := range [][]string{{"maintenance", "3", "-for", "1h", "-yes", "-dry-run"}, {"refill", "3", "-dry-run", "-yes"}} {
		var sent []bool
		n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
			sent = append(sent, a.DryRun)
			return meta.AdminAnswer{Preview: &chunkstore.Delta{}}, nil
		}}
		var out, errs strings.Builder
		code := n.run(append(args, "-ctl", "1=127.0.0.1:1", "-from", dir, "-kubectl", "none"), strings.NewReader(""), &out, &errs)
		if code != 0 || len(sent) != 1 || !sent[0] {
			t.Errorf("%v exits %d, sent %v (dry run each): %s%s", args, code, sent, out.String(), errs.String())
		}
	}
}
