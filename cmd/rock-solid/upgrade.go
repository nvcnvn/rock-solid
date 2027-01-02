package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

const upgradeUsage = `usage: rock-solid upgrade [--restart 'command {node} {id}'] [--skip id,...] [--dry-run] [--wait 30m] [--resume]
          [--export-to dir -ctl node=host:port,... -peers node=host:port,...]
          [--cluster name] [--nodes addr,...] [--admin-port port] [--kubectl path|none] [--timeout 3s]
       rock-solid upgrade --pause [--cluster name]
       rock-solid upgrade --finalize [-ctl node=host:port,...] [-group 1] [status flags]
  Restarts the nodes one at a time, the control-plane leader of each read last, starting only from
  Healthy. Before each node it asks safe-to-stop and takes the node's maintenance mark, under which
  the node's Raft leaders hand their groups to voters on other nodes, and waits up to 30s for the
  node to lead no group; it ends the mark once the node answers under a new run, and takes the next
  node once status reads Healthy again and the replica comparison found every voter of each metadata
  group on the node alike. --restart is run once per node through sh, {node} replaced by its name
  (else its host) and {id} by its ID; it must restart only node {id}'s process, not every node on its
  host, and return once the new binary runs. Without it, on Kubernetes, the walk deletes the node's pod (label
  rock-solid.io/node), and its OnDelete DaemonSet starts it on the new spec. On Kubernetes it then
  restarts each node's client pods, the mounter and then the CSI node plugin, each once the one before
  runs again and status reads Healthy. A verified metadata export is taken before the first node.
  --pause stops the running walk before its next node; --resume continues a paused or stopped walk,
  which a plain run starts over instead. --finalize, once every node runs this release, raises the
  cluster's format level to it, asking the voters -ctl names or else those the nodes' facts name: new
  entry and record kinds are written from then on, and an older release refuses to start.
  Exit codes: 0 every node restarted (or a dry run, or a pause recorded), 1 the walk stopped at a node,
  3 paused, 4 refused before restarting anything, 64 a command line it cannot parse.`

// The app.kubernetes.io/name labels of the chart's client pods: the daemon that serves the node's
// mounts, and the node plugin that holds their descriptors.
const (
	mounterApp = ops.DaemonApp + "-mounter"
	csiNodeApp = ops.DaemonApp + "-csi-node"
)

// markMargin is how long a node's maintenance mark outlasts the walk's wait for it, which counts
// from the mark, so the leader's clock ending the mark never comes before the walk gives up.
const markMargin = time.Minute

// The exit codes of rock-solid upgrade beside 0, 1 and ops.ExitUsage.
const (
	exitUpgradePaused  = 3
	exitUpgradeRefused = 4
)

// upgradeState is a walk's progress, kept beside the cluster's saved node list so that a paused or
// stopped walk continues where it left off.
type upgradeState struct {
	Done []uint32 `json:"done"`
	// Rolled are the Kubernetes nodes whose client pods the walk restarted.
	Rolled []string `json:"rolled,omitempty"`
	// Marked is the node under the walk's maintenance mark, 0 for none, which a walk killed there leaves to the next.
	// MarkedAt is the time its audit entry carries, which tells the walk's mark from an operator's.
	Marked   uint32 `json:"marked,omitempty"`
	MarkedAt uint64 `json:"marked_at,omitempty"`
	Paused   bool   `json:"paused"`
	Walking  bool   `json:"walking"`
}

// markArgs is the arguments of the audit entry of the walk's mark on node, or with end of its end.
func markArgs(node uint32, end bool) string {
	if end {
		return "maintenance -end " + ops.NodeName(node)
	}
	return "maintenance " + ops.NodeName(node)
}

// owns reports whether the newest maintenance entry of s.Marked in the audit log st read is the walk's own mark: not one the
// leader refused, one that ended, or an operator's after it. A voter's log may lag, so only the leader's tells.
func (s upgradeState) owns(st *ops.Status) bool {
	if st.Map.From != "leader" {
		return false
	}
	for _, g := range st.Groups {
		for _, a := range slices.Backward(g.AuditLog) {
			switch {
			case a.Command == "node maintenance" && slices.Contains(strings.Fields(a.Args), strconv.FormatUint(uint64(s.Marked), 10)),
				a.Command == "upgrade" && a.Args == markArgs(s.Marked, true):
				return false
			case a.Command == "upgrade" && a.Args == markArgs(s.Marked, false):
				return a.At == s.MarkedAt
			}
		}
	}
	return false
}

// upgradePath is where the walk keeps its progress, which status on this host reads as an upgrade
// in progress.
func (c *collector) upgradePath() string {
	return strings.TrimSuffix(c.savedPath(), ".json") + ".upgrade.json"
}

// errPaused is a walk that stopped before its next node for --pause.
var errPaused = errors.New("paused")

// walkRefusal is a walk that refused to start, restarting nothing.
type walkRefusal string

func (r walkRefusal) Error() string { return string(r) }

// walk is `rock-solid upgrade`'s order and waits; its reads, restarts and export are the command's.
type walk struct {
	// read is the cluster's status and the run of each node it read.
	read    func() (*ops.Status, map[uint32]uint64)
	restart func(n ops.NodeStatus) error
	// mark takes the maintenance mark on node for the walk's limit, or with end ends it.
	mark   func(node uint32, end bool) error
	export func() error
	// clients lists the Kubernetes nodes that run client pods, none off Kubernetes; roll deletes
	// app's pod on one, and rolled reports whether its new pod is ready and has a readiness probe, which says that the node's
	// mounts are handed over: a chart from before it has none.
	clients func() ([]string, error)
	roll    func(kubeNode, app string) error
	rolled  func(kubeNode, app string) (ready, probed bool)
	// state loads the walk's progress; update changes it as it stands then, since --pause writes it too.
	state  func() upgradeState
	update func(func(*upgradeState)) error
	sleep  func(time.Duration)
	now    func() time.Time
	out    io.Writer
	skip   []uint32
	dry    bool
	resume bool
	// poll is how often a wait reads status, limit how long it waits for a node.
	poll, limit time.Duration
}

// plan is the nodes the walk restarts, in order: by ID, the node of the control-plane leader's
// replica last, so the group fails over once; skipped and done nodes left out, an address that
// answered as no node, and a node the cluster map holds no disk of that is no control-plane voter and names no drive:
// a mount daemon, which its mounter pod's restart restarts.
func (w *walk) plan(st *ops.Status, done []uint32) []ops.NodeStatus {
	var leader uint32
	if i := slices.IndexFunc(st.Groups, func(g ops.GroupStatus) bool { return g.Control }); i >= 0 {
		leader = leaderNode(st.Groups[i])
	}
	var ns []ops.NodeStatus
	for _, n := range st.Nodes {
		if n.Mark == "" && len(n.Devices) == 0 && !st.CtlVoter(n.Node) {
			continue
		}
		if n.Node != 0 && !slices.Contains(w.skip, n.Node) && !slices.Contains(done, n.Node) {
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

func nodeNames(ids []uint32) string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = ops.NodeName(id)
	}
	return strings.Join(names, ", ")
}

// run walks the nodes, or with dry prints the plan. It saves itself as walking before its first
// read, so status on this host counts it as the upgrade in progress, as a start over after a walk
// that stopped with its nodes on two builds needs. A refusal restarts nothing and puts the state
// back as it found it.
func (w *walk) run() error {
	s := w.state()
	found := s
	refuse := func(why string) error {
		if !w.dry {
			if err := w.update(func(s *upgradeState) {
				s.Done, s.Rolled, s.Paused, s.Walking = found.Done, found.Rolled, s.Paused || found.Paused, found.Walking
			}); err != nil {
				return err
			}
		}
		return walkRefusal(why)
	}
	switch {
	case s.Paused && !w.resume:
		return walkRefusal(fmt.Sprintf("the walk is paused after %s; rock-solid upgrade --resume continues it", nodeNames(s.Done)))
	case len(s.Done) > 0 && !w.resume:
		fmt.Fprintf(w.out, "an earlier walk restarted %s and stopped; this walk starts over (--resume continues it instead)\n", nodeNames(s.Done))
		s.Done, s.Rolled = nil, nil
	case len(s.Done) > 0:
		fmt.Fprintf(w.out, "continuing the walk that restarted %s\n", nodeNames(s.Done))
	}
	if !w.dry {
		if err := w.update(func(now *upgradeState) {
			now.Done, now.Rolled, now.Paused, now.Walking = s.Done, s.Rolled, now.Paused && !found.Paused, true
		}); err != nil {
			return err
		}
	}
	st, runs := w.read()
	if s.Marked != 0 && !w.dry && !s.owns(st) {
		// A mark taken just before the walk was killed may be younger than the facts a node serves.
		w.sleep(w.poll)
		st, runs = w.read()
	}
	if s.Marked != 0 && !w.dry && s.owns(st) {
		what := ops.NodeName(s.Marked)
		if slices.Contains(st.Silent(), s.Marked) {
			return refuse(what + ", which an earlier walk left in maintenance, does not answer: bring it back first")
		}
		// A voter replaced since answers no more, and its mark holds nothing.
		if _, answers := runs[s.Marked]; answers {
			fmt.Fprintf(w.out, "an earlier walk ended with %s in maintenance; ending the mark\n", what)
			if err := w.take(s.Marked, true); err != nil {
				return refuse(fmt.Sprintf("ending the maintenance mark on %s: %v", what, err))
			}
			if err := w.settle(what, w.now().Add(w.limit), func(runs map[uint32]uint64) (bool, error) {
				_, ok := runs[s.Marked]
				return ok, nil
			}); err != nil {
				return err
			}
			st, _ = w.read()
		}
	}
	if st.State != ops.Healthy {
		return refuse(fmt.Sprintf("status reads %s (%s): an upgrade starts only from Healthy", st.Name, st.Summary))
	}
	for _, id := range w.skip {
		if !slices.ContainsFunc(st.Nodes, func(n ops.NodeStatus) bool { return n.Node == id }) {
			return refuse(fmt.Sprintf("--skip names %s, which status does not list", ops.NodeName(id)))
		}
	}
	plan := w.plan(st, s.Done)
	for i, n := range plan {
		fmt.Fprintf(w.out, "%d. %s %s\n", i+1, ops.NodeName(n.Node), n.Name)
	}
	clients, err := w.clients()
	if err != nil {
		fmt.Fprintf(w.out, "no client pod is restarted: no Kubernetes read (%v)\n", err)
	}
	clients = slices.DeleteFunc(clients, func(k string) bool { return slices.Contains(s.Rolled, k) })
	if len(clients) > 0 {
		fmt.Fprintf(w.out, "then the client pods, %s then %s, on %s\n", mounterApp, csiNodeApp, strings.Join(clients, ", "))
	}
	if w.dry {
		return nil
	}
	if len(plan)+len(clients) == 0 {
		return w.update(func(s *upgradeState) { *s = upgradeState{} })
	}
	if len(s.Done)+len(s.Rolled) == 0 {
		if err := w.export(); err != nil {
			return refuse(fmt.Sprintf("the metadata export before the first node: %v", err))
		}
	}
	for {
		var st *ops.Status
		var runs map[uint32]uint64
		var left []ops.NodeStatus
		for end := w.now().Add(steadyWait); ; w.sleep(w.poll) {
			st, runs = w.read()
			left = w.plan(st, s.Done)
			if len(left) == 0 || st.State == ops.Healthy && st.SafeToStop(left[0].Node).Safe || !w.now().Before(end) {
				break
			}
		}
		if len(left) == 0 {
			break
		}
		if w.state().Paused {
			return errPaused
		}
		if err := w.node(st, runs, left[0]); err != nil {
			return err
		}
		s.Done = append(s.Done, left[0].Node)
		if err := w.update(func(now *upgradeState) { now.Done = s.Done }); err != nil {
			return err
		}
	}
	for _, k := range clients {
		if w.state().Paused {
			return errPaused
		}
		for _, app := range []string{mounterApp, csiNodeApp} {
			if err := w.rollPod(k, app); err != nil {
				return err
			}
		}
		if err := w.update(func(s *upgradeState) { s.Rolled = append(s.Rolled, k) }); err != nil {
			return err
		}
	}
	if w.state().Paused {
		fmt.Fprintln(w.out, "the pause came during the last node, so nothing was left to pause")
	}
	fmt.Fprintln(w.out, "every node restarted")
	return w.update(func(s *upgradeState) { *s = upgradeState{} })
}

// take is mark, kept in the walk's progress from before the mark is taken until it ended.
func (w *walk) take(node uint32, end bool) error {
	if !end {
		at := uint64(w.now().Unix())
		if err := w.update(func(s *upgradeState) { s.Marked, s.MarkedAt = node, at }); err != nil {
			return err
		}
	}
	err := w.mark(node, end)
	unknown := err != nil && (strings.Contains(err.Error(), oldNoDisk) || strings.Contains(err.Error(), meta.ErrUnknownNode.Error()))
	if err != nil && !unknown || err == nil && !end {
		return err
	}
	if err := w.update(func(s *upgradeState) { s.Marked, s.MarkedAt = 0, 0 }); err != nil {
		return err
	}
	if unknown && !end {
		return errNoMark
	}
	return nil
}

// oldNoDisk is how every build so far refuses a mark on a node with no disk, which the first walk from an old build goes by: it
// stays as those builds say it, whatever meta.ErrUnknownNode says now.
const oldNoDisk = "meta: the record holds no disk of the node"

// errNoMark is a node the control-plane leader keeps no mark of: a voter with no disk, asked of a leader on a build from
// before it took one, as every leader is in the first walk to a build that does.
var errNoMark = errors.New("the control-plane leader's build keeps no mark on a voter with no disk")

// node restarts n from st, the read before it: from Healthy, once safe-to-stop answers yes, under
// a maintenance mark the settle ends.
func (w *walk) node(st *ops.Status, runs map[uint32]uint64, n ops.NodeStatus) error {
	was, ok := runs[n.Node]
	switch {
	case st.State != ops.Healthy:
		return fmt.Errorf("status reads %s (%s) before %s", st.Name, st.Summary, ops.NodeName(n.Node))
	case !ok:
		return fmt.Errorf("%s did not answer the read before its restart, so the walk could not tell its new run: if it is down, bring it back; if it runs, walk from a machine that reaches its admin port; then rock-solid upgrade --resume", ops.NodeName(n.Node))
	}
	if away := slices.DeleteFunc(st.Silent(), func(id uint32) bool { return !slices.Contains(w.skip, id) }); len(away) > 0 {
		return fmt.Errorf("%s did not answer: --skip only keeps the walk from restarting a node, which must still answer before another stops, since it may be down; if it runs, walk from a machine that reaches its admin port, else bring it back; then rock-solid upgrade --resume with the same --skip", nodeNames(away))
	}
	if stop := st.SafeToStop(n.Node); !stop.Safe {
		return fmt.Errorf("%s is not safe to stop: %s; the walk stops here, and rock-solid upgrade --resume continues it", ops.NodeName(n.Node), strings.Join(stop.Reasons, "; "))
	}
	end := w.now().Add(w.limit)
	marked := n.Mark != "" || st.CtlVoter(n.Node)
	if marked {
		if err := w.take(n.Node, false); errors.Is(err, errNoMark) && n.Mark == "" {
			fmt.Fprintf(w.out, "%s restarts without a maintenance mark: %v; a group it leads elects a new leader once it stops\n", ops.NodeName(n.Node), err)
			marked = false
		} else if err != nil {
			return fmt.Errorf("the maintenance mark on %s: %w", ops.NodeName(n.Node), err)
		}
	}
	if marked {
		w.movedOff(st, n.Node, w.now().Add(moveOffWait))
	}
	fmt.Fprintf(w.out, "restarting %s\n", ops.NodeName(n.Node))
	if err := w.restart(n); err != nil {
		err = fmt.Errorf("restarting %s: %w", ops.NodeName(n.Node), err)
		if marked {
			if merr := w.take(n.Node, true); merr != nil {
				err = fmt.Errorf("%w; ending its maintenance mark: %w", err, merr)
			}
		}
		return err
	}
	if err := w.settle(ops.NodeName(n.Node), end, func(runs map[uint32]uint64) (bool, error) {
		run, ok := runs[n.Node]
		if !ok || run == was {
			return false, nil
		}
		if marked {
			marked = false
			if err := w.take(n.Node, true); err != nil {
				return false, fmt.Errorf("ending the maintenance mark on %s: %w", ops.NodeName(n.Node), err)
			}
		}
		return true, nil
	}); err != nil {
		return err
	}
	return w.compared(n.Node)
}

// compared waits, for the walk's limit, until the voters of every group with a voter on node have
// hashed their states alike at one marker, which node's new process took as a new entry, not out of
// the log it started with: what it applied since then left the state the group's others hold. It says what it waits for.
// A group with a voter on a build that reports no hash is named and left out.
func (w *walk) compared(node uint32) error {
	said := ""
	for end := w.now().Add(w.limit); ; w.sleep(w.poll) {
		st, _ := w.read()
		if err := differ(st); err != nil {
			return err
		}
		n := 0
		var waits, skips []string
		if st.Map.From != "leader" && st.Map.From != "voter" {
			waits = append(waits, "every group (this read reached no control-plane voter, which names them)")
		}
		for _, g := range st.Groups {
			if !slices.ContainsFunc(g.Voters, func(v ops.Voter) bool { return v.Node == node }) {
				continue
			}
			if old := silentOn(g); len(old) > 0 {
				skips = append(skips, fmt.Sprintf("%s (%s)", groupName(g), nodeNames(old)))
				continue
			}
			n++
			if away := unchecked(g, node); len(away) > 0 {
				waits = append(waits, fmt.Sprintf("%s (%s)", groupName(g), nodeNames(away)))
			}
		}
		if len(waits) == 0 {
			if len(skips) > 0 {
				fmt.Fprintf(w.out, "not compared, since a voter's build reports no hash: %s\n", strings.Join(skips, ", "))
			}
			if n > 0 {
				fmt.Fprintf(w.out, "the replicas of each metadata group compared on %s agree\n", ops.NodeName(node))
			}
			return nil
		}
		why := "the replica comparison waits for these voters' hashes: " + strings.Join(waits, ", ")
		if !w.now().Before(end) {
			return fmt.Errorf("%s after %v: %s; the walk stops here, and rock-solid upgrade --resume continues it", ops.NodeName(node), w.limit, why)
		}
		if why != said {
			said = why
			fmt.Fprintln(w.out, why)
		}
	}
}

// silentOn is the nodes of g's replicas read whose build reports no check and marks at consistency_interval alone.
func silentOn(g ops.GroupStatus) []uint32 {
	var old []uint32
	for _, r := range g.Replicas {
		if !r.Checks {
			old = append(old, r.Node)
		}
	}
	return old
}

// checkOf is what st read of g's replica id's last check.
func checkOf(g ops.GroupStatus, id uint64) ops.GroupReplica {
	if i := slices.IndexFunc(g.Replicas, func(r ops.GroupReplica) bool { return r.ID == id }); i >= 0 {
		return g.Replicas[i]
	}
	return ops.GroupReplica{}
}

// unchecked is the nodes of g's voters that have not hashed their state at the newest marker any of
// them did, nor node's while the log it started with held that marker.
func unchecked(g ops.GroupStatus, node uint32) []uint32 {
	at := uint64(1)
	for _, v := range g.Voters {
		at = max(at, checkOf(g, v.ID).CheckIndex)
	}
	var away []uint32
	for _, v := range g.Voters {
		if k := checkOf(g, v.ID); k.CheckIndex != at || v.Node == node && k.CheckReplayed {
			away = append(away, v.Node)
		}
	}
	return away
}

// differ is an error naming the first group two of whose replicas hashed one entry's state differently.
func differ(st *ops.Status) error {
	for _, g := range st.Groups {
		for i, a := range g.Replicas {
			for _, b := range g.Replicas[:i] {
				if a.CheckIndex == b.CheckIndex && a.CheckHash != b.CheckHash {
					return fmt.Errorf("the replicas of %s on %s and %s differ at entry %d, so one of their releases misapplied an entry; the walk stops here: restart no node and delete no copy yet, as the halted one can be the good one, and follow \"Two copies differ\" in the upgrade guide", groupName(g), ops.NodeName(b.Node), ops.NodeName(a.Node), a.CheckIndex)
				}
			}
		}
	}
	return nil
}

// steadyWait bounds how long the walk waits, before a node, for a read that lets it go on: a voter back within seconds
// reads up until the leader counts it silent, then short until the leader hears it again.
const steadyWait = 30 * time.Second

// moveOffWait bounds how long the walk waits for a marked node's Raft leaders to hand their
// leaderships on: a try that fails takes an election timeout, about 2 s, before the next.
const moveOffWait = 30 * time.Second

// movedOff waits, until end, for node, under its maintenance mark, to lead none of the groups it
// led in was, and says where each leadership went. A group it still leads at end elects a new
// leader once the node stops, as after a crash.
func (w *walk) movedOff(was *ops.Status, node uint32, end time.Time) {
	led := ledBy(was, node)
	if len(led) == 0 {
		return
	}
	for {
		st, _ := w.read()
		if still := ledBy(st, node); len(still) == 0 || !w.now().Before(end) {
			var left []string
			for _, g := range st.Groups {
				switch {
				case slices.Contains(still, g.Group):
					left = append(left, groupName(g))
				case slices.Contains(led, g.Group) && g.Leader == 0:
					fmt.Fprintf(w.out, "%s no longer leads %s, which is electing a leader\n", ops.NodeName(node), groupName(g))
				case slices.Contains(led, g.Group):
					fmt.Fprintf(w.out, "%s handed the leadership of %s to %s\n", ops.NodeName(node), groupName(g), ops.NodeName(leaderNode(g)))
				}
			}
			if len(left) != 0 {
				fmt.Fprintf(w.out, "%s still leads %s after %v; they elect new leaders once it stops\n", ops.NodeName(node), strings.Join(left, ", "), moveOffWait)
			}
			return
		}
		w.sleep(w.poll)
	}
}

// ledBy is the groups whose leader's replica st reads on node.
func ledBy(st *ops.Status, node uint32) []uint64 {
	var gs []uint64
	for _, g := range st.Groups {
		if g.Leader != 0 && leaderNode(g) == node {
			gs = append(gs, g.Group)
		}
	}
	return gs
}

// leaderNode is the node of g's leader's replica, or 0.
func leaderNode(g ops.GroupStatus) uint32 {
	if j := slices.IndexFunc(g.Replicas, func(r ops.GroupReplica) bool { return r.ID == g.Leader }); j >= 0 && g.Leader != 0 {
		return g.Replicas[j].Node
	}
	return 0
}

func groupName(g ops.GroupStatus) string {
	if g.Control {
		return "the control plane"
	}
	return fmt.Sprintf("group %d", g.Group)
}

// rollPod restarts app's pod on Kubernetes node k and waits for its new pod and Healthy. The node's other client pod must
// run, and for a poll, longer than a daemon takes to hand its mounts to a new holder (node.HoldRetry): a walk killed after
// it deleted that pod leaves it starting, and with neither pod up nothing holds the node's mounts.
func (w *walk) rollPod(k, app string) error {
	other := csiNodeApp
	if app == csiNodeApp {
		other = mounterApp
	}
	ready := func(app string) func(map[uint32]uint64) (bool, error) {
		return func(map[uint32]uint64) (bool, error) { ok, _ := w.rolled(k, app); return ok, nil }
	}
	ok, probed := w.rolled(k, other)
	if !ok {
		fmt.Fprintf(w.out, "waiting for %s on %s to be ready before its other client pod stops: kubectl describe pod says why it is not\n", other, k)
		if err := w.settle(other+" on "+k, w.now().Add(w.limit), ready(other)); err != nil {
			return err
		}
	}
	if !probed {
		w.sleep(w.poll)
	}
	what := app + " on " + k
	fmt.Fprintf(w.out, "restarting %s\n", what)
	if err := w.roll(k, app); err != nil {
		return fmt.Errorf("restarting %s: %w", what, err)
	}
	return w.settle(what, w.now().Add(w.limit), ready(app))
}

// settle waits until back reports what came back, then until status reads Healthy, giving up at end, or
// at once when a group's replicas differ: the control plane replaces the one a comparison halts, after which status reads Healthy again.
func (w *walk) settle(what string, end time.Time, back func(runs map[uint32]uint64) (bool, error)) error {
	came := false
	for {
		st, runs := w.read()
		if err := differ(st); err != nil {
			return err
		}
		if !came {
			var err error
			if came, err = back(runs); err != nil {
				return err
			}
		}
		if came && st.State == ops.Healthy {
			fmt.Fprintf(w.out, "%s is back and status reads Healthy\n", what)
			return nil
		}
		if !w.now().Before(end) {
			why := "it has not answered under a new run"
			if came {
				why = fmt.Sprintf("status reads %s (%s)", st.Name, st.Summary)
			}
			return fmt.Errorf("%s after %v: %s; the walk stops here, and rock-solid upgrade --resume continues it", what, w.limit, why)
		}
		w.sleep(w.poll)
	}
}

// upgradeFiles is the walk's state file and the lock a running walk holds for its life.
type upgradeFiles struct{ path string }

func (f upgradeFiles) state() upgradeState {
	var s upgradeState
	if b, err := os.ReadFile(f.path); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// save writes s whole by a rename, so a crash leaves the old state or the new; an empty state
// removes the file.
func (f upgradeFiles) save(s upgradeState) error {
	if len(s.Done) == 0 && !s.Paused && !s.Walking {
		if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(s)
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(f.path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(f.path+".tmp", f.path)
}

// update changes the state as it stands, under a lock of its own: a walk and a --pause beside it both write it.
func (f upgradeFiles) update(change func(*upgradeState)) error {
	l, err := flock(f.path+".update", 0)
	if err != nil {
		return err
	}
	defer l.Close()
	s := f.state()
	change(&s)
	return f.save(s)
}

// lock takes the running walk's lock, nil and no error when another walk holds it.
func (f upgradeFiles) lock() (*os.File, error) { return flock(f.path+".lock", unix.LOCK_NB) }

func flock(path string, how int) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	l, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(l.Fd()), unix.LOCK_EX|how); err != nil {
		l.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return l, nil
}

// runUpgrade is `rock-solid upgrade`.
func runUpgrade(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := newFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c.flags(fs)
	restart := fs.String("restart", "", "the command that restarts one node on its new release, {node} its name and {id} its ID; without it, on Kubernetes, the walk deletes the node's pod")
	skip := fs.String("skip", "", "comma-separated node IDs the walk leaves alone")
	dry := fs.Bool("dry-run", false, "print the plan and change nothing")
	pause := fs.Bool("pause", false, "stop the running walk before its next node")
	resume := fs.Bool("resume", false, "continue a paused or stopped walk")
	wait := fs.Duration("wait", 30*time.Minute, "how long to wait for a node to come back and status to read Healthy, and then for its groups' replica comparison")
	exportTo := fs.String("export-to", "", "the directory the export before the first node goes to")
	ctls := fs.String("ctl", "", "the control-plane voters as node=host:port, for the export, the maintenance marks and --finalize")
	peers := fs.String("peers", "", "storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated, for the export")
	finalize := fs.Bool("finalize", false, "raise the cluster's format level to this release")
	group := fs.Uint64("group", 1, "the control-plane group's ID, for --finalize")
	err := fs.Parse(args)
	w := walk{out: stdout, dry: *dry, resume: *resume, sleep: time.Sleep, now: time.Now, poll: 2 * time.Second, limit: *wait}
	if err == nil && *skip != "" {
		for _, s := range strings.Split(*skip, ",") {
			id, perr := strconv.ParseUint(s, 10, 32)
			err = errors.Join(err, perr)
			w.skip = append(w.skip, uint32(id))
		}
	}
	switch {
	case err != nil || fs.NArg() != 0 || *pause && (*resume || *dry):
		fmt.Fprintln(stderr, upgradeUsage)
		return ops.ExitUsage
	case len(c.from) > 0:
		fmt.Fprintln(stderr, "rock-solid upgrade: --from reads saved answers, which cannot tell whether a node came back\n"+upgradeUsage)
		return ops.ExitUsage
	case *finalize:
		if err := finalizeFormat(&c, *ctls, *group); err != nil {
			fmt.Fprintln(stderr, "rock-solid upgrade --finalize:", err)
			return 1
		}
		fmt.Fprintf(stdout, "format level %d committed\n", release)
		return 0
	case *restart == "" && !*dry && !*pause && c.kubectl == "none":
		fmt.Fprintln(stderr, "rock-solid upgrade: --restart names no command, and with --kubectl none no pod restarts a node\n"+upgradeUsage)
		return ops.ExitUsage
	}
	files := upgradeFiles{path: c.upgradePath()}
	w.state, w.update = files.state, files.update
	fail := func(code int, err error) int {
		fmt.Fprintln(stderr, "rock-solid upgrade:", err)
		return code
	}
	lock, err := files.lock()
	if err != nil {
		return fail(1, err)
	}
	if *pause {
		if err := files.update(func(s *upgradeState) { s.Paused = true }); err != nil {
			return fail(1, err)
		}
		if lock == nil {
			fmt.Fprintln(stdout, "the running walk stops before its next node")
		} else {
			lock.Close()
			fmt.Fprintln(stdout, "no walk is running; the next one is refused until --resume")
		}
		return 0
	}
	if lock == nil {
		return fail(exitUpgradeRefused, errors.New("another walk is running; rock-solid upgrade --pause stops it before its next node"))
	}
	defer lock.Close()
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st := c.collectOnce()
		runs := map[uint32]uint64{}
		for _, r := range c.last {
			if r.Facts != nil && r.Node != 0 {
				runs[r.Node] = r.Facts.Node.Run
			}
		}
		return st, runs
	}
	w.restart = func(n ops.NodeStatus) error {
		if *restart == "" {
			return deletePods(c.kubectl, "rock-solid.io/node="+strconv.FormatUint(uint64(n.Node), 10))
		}
		return restartNode(*restart, n, stdout, stderr)
	}
	w.mark = func(node uint32, end bool) error {
		cfg := adminConfig{Group: *group, Timeout: 30 * time.Second}
		at := uint64(time.Now().Unix())
		if !end {
			at = files.state().MarkedAt
		}
		var err error
		if cfg.Ctls, err = upgradeVoters(&c, *ctls); err != nil {
			return err
		}
		an, err := sendAdmin(cfg, &meta.Admin{Op: meta.AdminMaintenance, Node: node, For: core.Tick((*wait + markMargin) / time.Microsecond), End: end,
			Audit: meta.AuditInfo{At: at, Command: "upgrade", Args: markArgs(node, end), Operator: operator(c.kubectl)}}, nil)
		if err == nil && an.Refused != "" {
			err = errors.New(an.Refused)
		}
		return err
	}
	w.clients = func() ([]string, error) {
		if c.kubectl == "none" {
			return nil, nil
		}
		out, err := kubectlOut(c.kubectl, "get", "pods", "-A", "-l", "app.kubernetes.io/name in ("+mounterApp+","+csiNodeApp+")", "-o", `jsonpath={range .items[*]}{.spec.nodeName}{"\n"}{end}`)
		ks := strings.Fields(out)
		slices.Sort(ks)
		return slices.Compact(ks), err
	}
	w.roll = func(k, app string) error {
		return deletePods(c.kubectl, "app.kubernetes.io/name="+app, "--field-selector", "spec.nodeName="+k)
	}
	w.rolled = func(k, app string) (bool, bool) {
		out, err := kubectlOut(c.kubectl, "get", "pods", "-A", "-l", "app.kubernetes.io/name="+app, "--field-selector", "spec.nodeName="+k, "-o", `jsonpath={range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"|"}{.metadata.deletionTimestamp}{"|"}{.spec.containers[*].readinessProbe.periodSeconds}{"\n"}{end}`)
		if err != nil {
			return false, false
		}
		return podReady(out)
	}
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
	var r walkRefusal
	switch err := w.run(); {
	case errors.Is(err, errPaused):
		fmt.Fprintln(stdout, "paused; rock-solid upgrade --resume continues")
		return exitUpgradePaused
	case errors.As(err, &r):
		return fail(exitUpgradeRefused, err)
	case err != nil:
		return fail(1, err)
	}
	return 0
}

// deletePods deletes the pods kubectl selects with label and args in every namespace, and fails
// when it selects none; the walk's settle waits for their successors.
func deletePods(bin, label string, args ...string) error {
	out, err := kubectlOut(bin, append([]string{"delete", "pods", "-A", "-l", label, "--wait=false", "-o", "name"}, args...)...)
	if err == nil && out == "" {
		err = fmt.Errorf("no pod is labelled %s; name the restart with --restart", label)
	}
	return err
}

// podReady reads a Kubernetes node's pods of one app, a line each of Ready, the deletion time and the period of its readiness
// probe: whether the one pod is ready and not going, and whether it has a probe.
func podReady(out string) (ready, probed bool) {
	probe, ready := strings.CutPrefix(out, "True||")
	return ready && !strings.Contains(probe, "\n"), ready && probe != ""
}

// upgradeVoters is the control-plane voters ctls names or, with none named, those the facts of the
// nodes c last read name, reading them first when c has read nothing.
func upgradeVoters(c *collector, ctls string) ([]voter, error) {
	if ctls != "" {
		return parseAddrs("-ctl", ctls)
	}
	if len(c.last) == 0 {
		c.collectOnce()
	}
	if vs := factsVoters(c.last); len(vs) > 0 {
		return vs, nil
	}
	return nil, errors.New("no node read names a control-plane voter's address; name them with -ctl")
}

// finalizeFormat asks the control-plane leader to raise the format level to this release, through
// the voters upgradeVoters finds.
func finalizeFormat(c *collector, ctls string, group uint64) error {
	cfg := adminConfig{Group: group, Timeout: 30 * time.Second}
	var err error
	if cfg.Ctls, err = upgradeVoters(c, ctls); err != nil {
		return err
	}
	an, err := sendAdmin(cfg, &meta.Admin{Op: meta.AdminFinalize, Level: release, Audit: meta.AuditInfo{At: uint64(time.Now().Unix()), Command: "upgrade --finalize", Operator: operator(c.kubectl)}}, nil)
	if err == nil && an.Refused != "" {
		err = errors.New(an.Refused)
	}
	return err
}

// factsVoters is the control-plane voters the reads' facts name with a loop address.
func factsVoters(reads []ops.Read) []voter {
	var vs []voter
	for _, r := range reads {
		if r.Facts == nil {
			continue
		}
		for _, h := range r.Facts.Node.Hosts {
			ap, err := netip.ParseAddrPort(h.Addr)
			if h.Ctl && err == nil && ap.Port() != 0 && !slices.ContainsFunc(vs, func(v voter) bool { return v.Node == h.Node }) {
				vs = append(vs, voter{Node: h.Node, Addr: ap})
			}
		}
	}
	return vs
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
