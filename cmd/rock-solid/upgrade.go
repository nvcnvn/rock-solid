package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

const upgradeUsage = `usage: rock-solid upgrade --restart 'command {node}' [--skip id,...] [--dry-run] [--wait 30m]
          [--export-to dir -ctl node=host:port,... -peers node=host:port,...] [status flags]
       rock-solid upgrade --pause | --resume ...
  Restarts the nodes one at a time, the control-plane leader last, starting only from Healthy and
  taking the next node only once the last answers under a new run and status reads Healthy again.
  --restart is run once per node through sh, {node} replaced by its name (else its host) and {id}
  by its ID, and returns once the new binary runs. A verified metadata export is taken before the
  first node. --pause stops a running walk before its next node; --resume continues it.`

// upgradeState is a walk's progress, kept beside the cluster's saved node list so that a paused or
// stopped walk continues where it left off.
type upgradeState struct {
	Done   []uint32 `json:"done"`
	Paused bool     `json:"paused"`
}

// errPaused is a walk that stopped before its next node for --pause.
var errPaused = errors.New("paused")

// walk is `rock-solid upgrade`'s order and waits; its reads, restarts and export are the command's.
type walk struct {
	// read is the cluster's status and the run of each node it read.
	read    func() (*ops.Status, map[uint32]uint64)
	restart func(n ops.NodeStatus) error
	export  func() error
	// state loads the walk's progress and save stores it.
	state func() upgradeState
	save  func(upgradeState) error
	sleep func(time.Duration)
	now   func() time.Time
	out   io.Writer
	skip  []uint32
	dry   bool
	// poll is how often a wait reads status, limit how long it waits for a node.
	poll, limit time.Duration
}

// plan is the nodes the walk restarts, in order: by ID, the control-plane leader last, so the
// group fails over once; skipped and done nodes left out.
func (w *walk) plan(st *ops.Status, done []uint32) []ops.NodeStatus {
	leader := uint32(st.Groups[0].Leader)
	var ns []ops.NodeStatus
	for _, n := range st.Nodes {
		if !slices.Contains(w.skip, n.Node) && !slices.Contains(done, n.Node) {
			ns = append(ns, n)
		}
	}
	slices.SortFunc(ns, func(a, b ops.NodeStatus) int {
		if (a.Node == leader) != (b.Node == leader) {
			if a.Node == leader {
				return 1
			}
			return -1
		}
		return int(a.Node) - int(b.Node)
	})
	return ns
}

// run walks the nodes, or with dry prints the plan.
func (w *walk) run() error {
	s := w.state()
	if s.Paused {
		return fmt.Errorf("the walk is paused after %d nodes; rock-solid upgrade --resume continues it", len(s.Done))
	}
	st, runs := w.read()
	if st.State != ops.Healthy {
		return fmt.Errorf("status reads %s (%s): an upgrade starts only from Healthy", st.Name, st.Summary)
	}
	plan := w.plan(st, s.Done)
	for i, n := range plan {
		fmt.Fprintf(w.out, "%d. %s %s\n", i+1, ops.NodeName(n.Node), n.Name)
	}
	if w.dry || len(plan) == 0 {
		return nil
	}
	if len(s.Done) == 0 {
		if err := w.export(); err != nil {
			return fmt.Errorf("the metadata export before the first node: %w", err)
		}
	}
	for _, n := range plan {
		if w.state().Paused {
			return errPaused
		}
		fmt.Fprintf(w.out, "restarting %s\n", ops.NodeName(n.Node))
		if err := w.restart(n); err != nil {
			return fmt.Errorf("restarting %s: %w", ops.NodeName(n.Node), err)
		}
		var err error
		if runs, err = w.settle(n.Node, runs[n.Node]); err != nil {
			return err
		}
		s = w.state()
		s.Done = append(s.Done, n.Node)
		if err := w.save(s); err != nil {
			return err
		}
	}
	fmt.Fprintln(w.out, "every node restarted")
	return w.save(upgradeState{})
}

// settle waits until node answers under a run other than was and status reads Healthy, and returns
// the runs of that read.
func (w *walk) settle(node uint32, was uint64) (map[uint32]uint64, error) {
	end := w.now().Add(w.limit)
	for {
		st, runs := w.read()
		run, ok := runs[node]
		if ok && run != was && st.State == ops.Healthy {
			fmt.Fprintf(w.out, "%s is back and status reads Healthy\n", ops.NodeName(node))
			return runs, nil
		}
		if !w.now().Before(end) {
			why := "it has not answered under a new run"
			if ok && run != was {
				why = fmt.Sprintf("status reads %s (%s)", st.Name, st.Summary)
			}
			return nil, fmt.Errorf("%s after %v: %s; the walk stops here, and rock-solid upgrade continues it", ops.NodeName(node), w.limit, why)
		}
		w.sleep(w.poll)
	}
}

// runUpgrade is `rock-solid upgrade`.
func runUpgrade(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c.flags(fs)
	restart := fs.String("restart", "", "the command that restarts one node on its new release, {node} its name and {id} its ID")
	skip := fs.String("skip", "", "comma-separated node IDs the walk leaves alone")
	dry := fs.Bool("dry-run", false, "print the plan and change nothing")
	pause := fs.Bool("pause", false, "stop the running walk before its next node")
	resume := fs.Bool("resume", false, "continue a paused walk")
	wait := fs.Duration("wait", 30*time.Minute, "how long to wait for a node to come back and status to read Healthy")
	exportTo := fs.String("export-to", "", "the directory the export before the first node goes to")
	ctls := fs.String("ctl", "", "the control-plane voters as node=host:port, for the export")
	peers := fs.String("peers", "", "the storage nodes as node=host:port of their first loop, for the export")
	err := fs.Parse(args)
	w := walk{out: stdout, dry: *dry, sleep: time.Sleep, now: time.Now, poll: 2 * time.Second, limit: *wait}
	if err == nil && *skip != "" {
		for _, s := range strings.Split(*skip, ",") {
			id, perr := strconv.ParseUint(s, 10, 32)
			err = errors.Join(err, perr)
			w.skip = append(w.skip, uint32(id))
		}
	}
	path := strings.TrimSuffix(c.savedPath(), ".json") + ".upgrade.json"
	w.state = func() upgradeState {
		var s upgradeState
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, &s)
		}
		return s
	}
	w.save = func(s upgradeState) error {
		if len(s.Done) == 0 && !s.Paused {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
		b, _ := json.Marshal(s)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, b, 0o644)
	}
	switch {
	case err != nil || fs.NArg() != 0 || *pause && *resume:
		fmt.Fprintln(stderr, upgradeUsage)
		return ops.ExitUsage
	case *pause:
		s := w.state()
		s.Paused = true
		if err := w.save(s); err != nil {
			fmt.Fprintln(stderr, "rock-solid upgrade:", err)
			return 1
		}
		fmt.Fprintln(stdout, "the walk stops before its next node")
		return 0
	case *resume:
		s := w.state()
		s.Paused = false
		if err := w.save(s); err != nil {
			fmt.Fprintln(stderr, "rock-solid upgrade:", err)
			return 1
		}
	}
	if *restart == "" && !*dry {
		fmt.Fprintln(stderr, "rock-solid upgrade: --restart names no command\n"+upgradeUsage)
		return ops.ExitUsage
	}
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st := c.collectOnce()
		runs := map[uint32]uint64{}
		for _, r := range c.last {
			if r.Facts != nil {
				runs[r.Node] = r.Facts.Node.Run
			}
		}
		return st, runs
	}
	w.restart = func(n ops.NodeStatus) error { return restartNode(*restart, n, stdout, stderr) }
	w.export = func() error {
		if *exportTo == "" {
			return errors.New("--export-to names no directory")
		}
		cfg, err := parseMeta([]string{"meta", "export", "-to", *exportTo, "-ctl", *ctls, "-peers", *peers})
		if err != nil {
			return err
		}
		verified, err := exportMeta(cfg, time.Now().UTC(), stdout)
		if err == nil && !verified {
			err = errors.New("the export failed verification")
		}
		return err
	}
	switch err := w.run(); {
	case errors.Is(err, errPaused):
		fmt.Fprintln(stdout, "paused; rock-solid upgrade --resume continues")
	case err != nil:
		fmt.Fprintln(stderr, "rock-solid upgrade:", err)
		return 1
	}
	return 0
}

// restartNode runs cmd for n through sh, {node} replaced by n's name, else its host, and {id} by its ID.
func restartNode(cmd string, n ops.NodeStatus, stdout, stderr io.Writer) error {
	name := n.Name
	if name == "" {
		name = n.Addr
		if h, _, err := net.SplitHostPort(n.Addr); err == nil {
			name = h
		}
	}
	cmd = strings.NewReplacer("{node}", name, "{id}", strconv.FormatUint(uint64(n.Node), 10)).Replace(cmd)
	x := exec.Command("sh", "-c", cmd)
	x.Stdout, x.Stderr = stdout, stderr
	return x.Run()
}
