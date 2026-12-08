package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// nodeActions are the node-scope operator commands, by name.
var nodeActions = map[string]meta.AdminOp{"maintenance": meta.AdminMaintenance, "refill": meta.AdminRefill, "hold": meta.AdminHold, "out-of-service": meta.AdminOutOfService}

// outOfServiceTaint lets Kubernetes delete a node's pods and detach their volumes.
const outOfServiceTaint = "node.kubernetes.io/out-of-service"

const nodeUsage = `usage:
  rock-solid node safe-to-stop <node> [-o text|json]                         whether the node may stop, from the facts
  rock-solid node maintenance <node> -for <duration>|-end [-force] -ctl node=host:port,...  mark a node's disks in maintenance
  rock-solid node refill <node> -ctl node=host:port,...                     refill a down node's members now
  rock-solid node hold <node> -for <duration>|-end -ctl node=host:port,...  hold a down node's refills
  rock-solid node out-of-service <node> [-end] -ctl node=host:port,...      let Kubernetes move a down node's pods
each with -dry-run to print the leader's preview alone, -yes to skip the confirm, -kube-node <name> where status
shows no Kubernetes node for it, and status's flags (-nodes, -cluster, -kubectl ...) for the read`

// nodeAct runs a node action; send stands in for sendAdmin in tests.
type nodeAct struct {
	send func(adminConfig, *meta.Admin) (meta.AdminAnswer, error)
}

// runNodeAction runs `rock-solid node <action> <node> [flags]`, args from the action on, and
// returns its exit code: 0 once the leader committed it, 1 when it was refused, not confirmed or
// not answered, ops.ExitUsage for a command line that does not parse.
func runNodeAction(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	send := func(cfg adminConfig, a *meta.Admin) (meta.AdminAnswer, error) { return sendAdmin(cfg, a, nil) }
	return nodeAct{send: send}.run(args, stdin, stdout, stderr)
}

func (n nodeAct) run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var c collector
	fs := newFlagSet("node", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c.flags(fs)
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	group := fs.Uint64("group", 1, "the control-plane group's ID")
	dur := fs.Duration("for", 0, "how long the maintenance mark or the hold lasts")
	end := fs.Bool("end", false, "end the mark, the hold or the out-of-service fact")
	force := fs.Bool("force", false, "take the maintenance mark although safe-to-stop answers no for a last clean copy or a fact not read; a group left without a majority is refused still")
	dry := fs.Bool("dry-run", false, "print the preview alone")
	yes := fs.Bool("yes", false, "skip the confirm")
	kubeNode := fs.String("kube-node", "", "the node's Kubernetes name, where status shows none")
	a, cfg, err := func() (meta.Admin, adminConfig, error) {
		pos, err := parseAnyOrder(fs, args)
		if err != nil {
			return meta.Admin{}, adminConfig{}, err
		}
		if len(pos) != 2 {
			return meta.Admin{}, adminConfig{}, errors.New("a node action takes the action and a node")
		}
		op, ok := nodeActions[pos[0]]
		node, err := strconv.ParseUint(pos[1], 10, 32)
		timed := op == meta.AdminMaintenance || op == meta.AdminHold
		switch {
		case !ok:
			return meta.Admin{}, adminConfig{}, fmt.Errorf("no such node action %q", pos[0])
		case err != nil || node == 0:
			return meta.Admin{}, adminConfig{}, fmt.Errorf("node %q is not a number above 0", pos[1])
		case timed && (*dur > 0) == *end, !timed && *dur != 0:
			return meta.Admin{}, adminConfig{}, errors.New("maintenance and hold take -for or -end, the others no -for")
		case *dur < 0, *force && (op != meta.AdminMaintenance || *end), *end && op == meta.AdminRefill:
			return meta.Admin{}, adminConfig{}, errors.New("-force goes with maintenance -for alone, -end with no refill, -for above 0")
		}
		cfg := adminConfig{Group: *group, Timeout: 30 * time.Second}
		cfg.Ctls, err = parseAddrs("-ctl", *ctls)
		return meta.Admin{Op: op, Node: uint32(node), For: core.Tick(*dur / time.Microsecond), End: *end, Force: *force}, cfg, err
	}()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n%s\n", err, nodeUsage)
		return ops.ExitUsage
	}
	line := "rock-solid node " + strings.Join(args, " ")
	logged := func(what string) {
		p := filepath.Join(filepath.Dir(c.savedPath()), c.cluster+"-actions.log")
		if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				_, _ = fmt.Fprintf(f, "%s %s: %s\n", time.Now().UTC().Format(time.RFC3339), line, what)
				_ = f.Close()
			}
		}
	}
	fail := func(err error) int {
		printFailure(stderr, err)
		logged(err.Error())
		return 1
	}

	st := c.collect()
	at := c.now()
	if len(st.Groups) == 0 || st.Groups[0].Leader == 0 {
		return fail(startingError{fmt.Errorf("no control-plane leader: %s", st.Summary)})
	}
	i := slices.IndexFunc(st.Nodes, func(s ops.NodeStatus) bool { return s.Node == a.Node })
	name := *kubeNode
	if name == "" && i >= 0 {
		name = st.Nodes[i].Name
	}
	kube := c.kubectl != "none" && a.Op == meta.AdminOutOfService
	if kube {
		want := map[bool]string{false: "False", true: "True"}[a.End]
		if name == "" {
			return fail(fmt.Errorf("refused: Kubernetes shows no node for node %d; name it with -kube-node", a.Node))
		}
		if ready, err := kubeReady(c.kubectl, name); err != nil || ready != want {
			return fail(fmt.Errorf("refused: Kubernetes reports node %s Ready %q, not %q (%v)", name, ready, want, err))
		}
	}
	if i >= 0 {
		s := &st.Nodes[i]
		_, _ = fmt.Fprintf(stdout, "node %d %s: mark %s, Kubernetes %s\n", a.Node, s.Name, orDash(s.Mark), orDash(s.Kube))
	}
	overrode := ""
	if a.Op == meta.AdminMaintenance && !a.End {
		if s := st.SafeToStop(a.Node); !s.Safe {
			why := strings.Join(s.Reasons, "; ")
			switch {
			case s.Majority && !*dry:
				return fail(fmt.Errorf("refused: %s is not safe to stop: %s; -force never passes a group left without a majority", ops.NodeName(a.Node), why))
			case s.Majority && *force:
				_, _ = fmt.Fprintf(stdout, "not safe to stop, refused forced or not: %s\n", why)
			case *force:
				overrode = why
				_, _ = fmt.Fprintf(stdout, "not safe to stop, forced past: %s\n", why)
			case !*dry:
				return fail(fmt.Errorf("refused: %s is not safe to stop: %s; -force takes the mark anyway", ops.NodeName(a.Node), why))
			default:
				_, _ = fmt.Fprintf(stdout, "not safe to stop: %s\n", why)
			}
		}
	}
	dryRun := a
	dryRun.DryRun = true
	switch an, err := n.send(cfg, &dryRun); {
	case err != nil:
		return fail(err)
	case an.Refused != "":
		return fail(refusal(an.Refused))
	case an.Preview != nil && len(an.Preview.Entries) == 0:
		none := "preview: no PG changes"
		if kube {
			none += map[bool]string{false: "; the node is tainted after the commit", true: "; the taint is removed after the commit"}[a.End]
		}
		_, _ = fmt.Fprintln(stdout, none)
	case an.Preview != nil:
		printPreview(stdout, an.Preview)
	}
	_, _ = fmt.Fprintf(stdout, "command: %s\n", line)
	if *dry {
		return 0
	}
	if !*yes {
		_, _ = fmt.Fprint(stdout, "run it? [y/N] ")
		if ans, _ := bufio.NewReader(stdin).ReadString('\n'); !slices.Contains([]string{"y", "yes"}, strings.ToLower(strings.TrimSpace(ans))) {
			_, _ = fmt.Fprintln(stdout, "not run")
			return 1
		}
	}
	a.Audit = meta.AuditInfo{At: uint64(at.Unix()), Command: "node " + args[0], Args: strings.Join(args[1:], " "), Operator: operator(c.kubectl)}
	if overrode != "" {
		a.Audit.Args += " · overrode: " + overrode
	}
	an, err := n.send(cfg, &a)
	switch {
	case err != nil:
		return fail(err)
	case an.Refused != "":
		return fail(refusal(an.Refused))
	}
	_, _ = fmt.Fprintf(stdout, "node %d: %s %s\n", a.Node, args[0], map[bool]string{false: "committed", true: "ended"}[a.End])
	if kube {
		taint := []string{"taint", "nodes", "--overwrite", "--", name, outOfServiceTaint + "=nodeshutdown:NoExecute"}
		if a.End {
			taint = []string{"taint", "nodes", "--", name, outOfServiceTaint + "-"}
		}
		if err := kubectl(c.kubectl, taint...); err != nil && !(a.End && strings.Contains(err.Error(), "not found")) {
			return fail(fmt.Errorf("the leader committed it, but kubectl %s failed, so run the command again: %w", strings.Join(taint, " "), err))
		}
		logged("kubectl " + strings.Join(taint, " "))
		_, _ = fmt.Fprintf(stdout, "Kubernetes node %s %s\n", name, map[bool]string{false: "tainted " + outOfServiceTaint, true: "untainted"}[a.End])
	}
	return 0
}

const stopUsage = `usage: rock-solid node safe-to-stop <node> [-o text|json] [status flags]
  Answers from the facts the collector reads, with or without a leader, whether the node may stop:
  no when it holds a chunk's last clean copy, when stopping it leaves a metadata group, the
  control-plane group included, without a majority of up voters, or when a fact either needs was not
  read. It changes nothing. Exit codes: 0 yes, 1 no with the reasons, 64 a command line it cannot parse.`

// runSafeToStop is `rock-solid node safe-to-stop <node> [flags]`.
func runSafeToStop(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := newFlagSet("safe-to-stop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c.flags(fs)
	out := fs.String("o", "text", "the output: text or json")
	pos, err := parseAnyOrder(fs, args)
	var node uint64
	if err == nil && len(pos) == 1 {
		node, err = strconv.ParseUint(strings.TrimPrefix(pos[0], "node-"), 10, 32)
	}
	if err != nil || len(pos) != 1 || node == 0 || *out != "text" && *out != "json" {
		_, _ = fmt.Fprintln(stderr, stopUsage)
		return ops.ExitUsage
	}
	s := c.collectOnce().SafeToStop(uint32(node))
	switch {
	case *out == "json":
		b, _ := json.MarshalIndent(s, "", "  ")
		_, _ = fmt.Fprintf(stdout, "%s\n", b)
	case s.Safe:
		_, _ = fmt.Fprintf(stdout, "%s: safe to stop\n", ops.NodeName(s.Node))
	default:
		_, _ = fmt.Fprintf(stdout, "%s: not safe to stop\n", ops.NodeName(s.Node))
		for _, r := range s.Reasons {
			_, _ = fmt.Fprintf(stdout, "  %s\n", r)
		}
	}
	if !s.Safe {
		return 1
	}
	return 0
}

var markNames = [...]string{chunkstore.MarkUp: "up", chunkstore.MarkDown: "down", chunkstore.MarkMaint: "maintenance"}

// printPreview lists the PGs the leader's next table changes, those left writing to the fewest up
// members first, each with its members as that table gives them.
func printPreview(w io.Writer, d *chunkstore.Delta) {
	up := func(e chunkstore.DeltaEntry) int {
		return len(slices.DeleteFunc(slices.Clone(e.Entry.Members), func(m chunkstore.Member) bool { return m.Mark != chunkstore.MarkUp || m.Leaving }))
	}
	es := slices.Clone(d.Entries)
	slices.SortStableFunc(es, func(x, y chunkstore.DeltaEntry) int { return up(x) - up(y) })
	_, _ = fmt.Fprintf(w, "preview: %d PGs change\n", len(es))
	for _, e := range es {
		var ms []string
		for _, m := range e.Entry.Members {
			s := fmt.Sprintf("disk %d %s", m.Disk, markNames[m.Mark])
			if m.Leaving {
				s += " leaving"
			}
			ms = append(ms, s)
		}
		_, _ = fmt.Fprintf(w, "  PG %d.%d, %d up: %s\n", e.PG.Pool, e.PG.Index, up(e), strings.Join(ms, ", "))
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// kubectlOut runs bin with args and returns its output, its error naming the first line it wrote to stderr.
func kubectlOut(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", errors.New(kubectlErr(err))
	}
	return strings.TrimSpace(string(b)), nil
}

func kubectl(bin string, args ...string) error {
	_, err := kubectlOut(bin, args...)
	return err
}

// kubeReady is the status of Kubernetes node name's Ready condition: True, False or Unknown.
func kubeReady(bin, name string) (string, error) {
	return kubectlOut(bin, "get", "node", "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`, "--", name)
}

// operator is the operator's self-declared name: the kubectl context's user, else the local user and host.
func operator(bin string) string {
	if bin != "none" {
		if u, err := kubectlOut(bin, "config", "view", "--minify", "-o", "jsonpath={.contexts[0].context.user}"); err == nil && u != "" {
			return u
		}
	}
	host, _ := os.Hostname()
	return os.Getenv("USER") + "@" + host
}
