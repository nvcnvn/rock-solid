package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	refused := ""
	n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		f, err := os.OpenFile(calls, os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, _ = f.WriteString("send\n")
			_ = f.Close()
		}
		sent = append(sent, *a)
		return meta.AdminAnswer{Refused: refused}, nil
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
			if f := strings.Fields(l); f[0] == "send" || f[1] == "taint" || f[1] == "get" {
				steps = append(steps, strings.TrimSpace(l))
			}
		}
		return code, steps
	}
	if code, steps := run("False"); code != 0 || strings.Join(steps, "|") != `kubectl get node worker-3 -o jsonpath={.status.conditions[?(@.type=="Ready")].status}|send|kubectl taint nodes worker-3 node.kubernetes.io/out-of-service=nodeshutdown:NoExecute --overwrite` {
		t.Fatalf("NotReady: exit %d after %q", code, steps)
	}
	if a := sent[0]; a.Op != meta.AdminOutOfService || a.Node != 3 || a.End || a.Audit.Command != "node out-of-service" || a.Audit.Operator != "ops-user" || !strings.HasPrefix(a.Audit.Args, "3 -yes") {
		t.Fatalf("sent %+v", a)
	}
	if code, steps := run("True"); code != 1 || len(steps) != 1 {
		t.Fatalf("Ready: exit %d after %q", code, steps)
	}
	refused = "node 3: meta: a session of the node is not fenced with its fence acknowledged"
	if code, steps := run("False"); code != 1 || len(steps) != 2 || steps[1] != "send" {
		t.Fatalf("refused: exit %d after %q", code, steps)
	}
	refused = ""
	if code, steps := run("True", "-end"); code != 0 || len(steps) != 3 || steps[1] != "send" || steps[2] != "kubectl taint nodes worker-3 node.kubernetes.io/out-of-service-" {
		t.Fatalf("--end: exit %d after %q", code, steps)
	}
	if !sent[len(sent)-1].End {
		t.Fatal("--end sent no end")
	}
}
