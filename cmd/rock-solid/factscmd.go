package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

const factsUsage = `usage: rock-solid facts [--diff] [--add <inspect.json>]... [-o text|json] [--watch] [flags]
       rock-solid facts <node> [flags]

facts --diff, which facts with no <node> means, sets every node report beside the cluster map and prints each disagreement that is
past its deadline or that nothing will settle; one still settling is hidden until its deadline
passes, and -o json lists every row. When this collector, not a report, dates a row that settles
by a deadline, it reads the cluster again after two heartbeats and a node's answer age (3 s), or
after a failover (8.5 s with that age) while nodes but no control-plane leader answer, to age it; a never
row prints only once two reads in a row hold it, so a run reads at most three times. A replica's
lag is judged only by --watch, which reads every 2 s for good and prints a line per row that
comes, changes class or goes (with -o json, a document per read). A fact this collector could not
read, such as a node that did not answer or a refused kubectl read, prints as UNKNOWN. Exit 0 when
no row is act or never, 1 when one is or a never row awaits a second read, 64 for a command line
it cannot parse.

-o json prints one rock-solid.io/facts-diff/v1 document; within v1 fields are only added.
  schema, cluster, at   the schema, the cluster's name, when it was read (UTC)
  cluster_map           where the cluster map came from: from (leader, voter, table or none),
                        node, applied, table_epoch
  rows[]                one per disagreement, never first, then act, then settling:
    kind                old-table, old-session-table, fenced-session,
                        fenced-session-lease-running, member-down, recovering, stuck,
                        catching-up, down-disk-open, leader-soft-state, halted,
                        halted-by-comparison, halted-lost-log, attached-to-fenced,
                        no-leader
    class               settling: the protocol settles it by its deadline; act: nothing in the
                        cluster will, or it is past its deadline; never: the protocol forbids it
    node                the node it is on, 0 for a pool or the control plane
    subject             what disagrees: a node, disk, session, pool, replica or volume
    text                what disagrees, in words
    epoch               for old-table and old-session-table, the table epoch or session-table
                        version the node holds
    lag                 for catching-up, the updates the replica is behind
    since, since_from   when it began (UTC), dated by the reports (facts) or by this
                        collector's first sight of it (collector)
    deadline            when a settling row becomes act (UTC), "" for none, "unknown" when
                        the control-plane leader that keeps it does not answer
    meaning             what it means for data and applications
    action              what to do once it is act or never
    meanwhile           for a settling row, what to do before then
    unconfirmed         for a never row one read alone holds, true: settling until a second does
  unknown[]             each fact this collector could not read, in words
  unread_nodes[]        the nodes this collector knows of that did not answer
  kubernetes            why no Kubernetes object was read, "" when they were
  inspected[]           each --add disk: read_at, path, disk, node, mark, torn_records, chunks;
                        pgs[] (pool, pg, decided, writes_since_decision, listed_chunks,
                        map_interval, map_member); replicas[] (group, id, term, vote, commit,
                        last_index, leader_commit)

facts <node> prints one node's GET /facts answer as it gave it; <node> is node-N, N or its
admin address. Exit 0 when it answered, 1 when it did not or no node has that name, 64 for a
command line it cannot parse.

flags:
`

// runFacts is `rock-solid facts --diff`, which no <node> means, and `rock-solid facts <node>`.
func runFacts(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := flag.NewFlagSet("facts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, factsUsage); fs.PrintDefaults() }
	c.flags(fs)
	diff := fs.Bool("diff", false, "print the disagreements between the node reports and the cluster map")
	out := fs.String("o", "text", "the output of --diff: text or json")
	watch := fs.Bool("watch", false, "with --diff, read every 2 s for good and print a line per change")
	var added []ops.Inspect
	fs.Func("add", "a file `rock-solid inspect` printed, shown below the diff beside the cluster map; repeatable", func(p string) error {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		in, err := ops.DecodeInspect(b)
		added = append(added, in)
		return err
	})
	var node string
	rest, err := parseAnyOrder(fs, args)
	if len(rest) == 1 {
		node, rest = rest[0], nil
	}
	if err != nil || len(rest) != 0 || *out != "text" && *out != "json" || node != "" && (*diff || len(added) > 0 || *watch) {
		if err == nil {
			fs.Usage()
		}
		return ops.ExitUsage
	}
	if node != "" {
		return c.raw(node, stdout, stderr)
	}
	if *watch {
		s := ops.Seen{Watch: true}
		read := func() *ops.Diff { in := c.input(c.kube()); return s.Diff(&in, added) }
		redraw(stdout, *out == "json", read, (*ops.Diff).Text, func(df *ops.Diff) string { return df.At }, rowChanges)
		return 0
	}
	df := c.diff(added)
	if *out == "json" {
		b, _ := json.MarshalIndent(df, "", "  ")
		fmt.Fprintf(stdout, "%s\n", b)
	} else {
		fmt.Fprint(stdout, df.Text())
	}
	if df.Shown() {
		return 1
	}
	return 0
}

// diff reads the cluster and diffs it, up to three times, each after the diff's Wait while it has
// one; Kubernetes is read once, since no row it raises ages.
func (c *collector) diff(added []ops.Inspect) *ops.Diff {
	var s ops.Seen
	k, why := c.kube()
	in := c.input(k, why)
	df := s.Diff(&in, added)
	for reads := 1; reads < 3 && df.Wait() != 0; reads++ {
		c.wait(df.Wait())
		in = c.input(k, why)
		df = s.Diff(&in, added)
	}
	return df
}

// rowChanges is a line per row that came, changed class or went between two diffs.
func rowChanges(was, now *ops.Diff) []string {
	same := func(r ops.Row) func(ops.Row) bool {
		return func(x ops.Row) bool { return x.Kind == r.Kind && x.Node == r.Node && x.Subject == r.Subject }
	}
	held := func(df *ops.Diff) bool { return df.Map.From == "leader" || df.Map.From == "voter" }
	lostMap := held(was) && !held(now)
	var out []string
	for _, r := range now.Rows {
		if i := slices.IndexFunc(was.Rows, same(r)); i >= 0 && was.Rows[i].Class == r.Class {
			continue
		}
		l := fmt.Sprintf("%-8s %s", strings.ToUpper(r.Class), r.Text)
		if r.Class == ops.Settling {
			l += "; deadline " + cmp.Or(r.Deadline, "none")
		} else {
			l += " → " + strings.ReplaceAll(r.Action, "\n", " ")
		}
		out = append(out, l)
	}
	for _, r := range was.Rows {
		switch {
		case slices.ContainsFunc(now.Rows, same(r)):
		case r.Node != 0 && slices.Contains(now.Unread, r.Node):
			out = append(out, "no longer read: "+r.Text)
		case lostMap:
			out = append(out, "unknown (no cluster map with disk records read): "+r.Text)
		default:
			out = append(out, "no longer: "+r.Text)
		}
	}
	return out
}

// raw prints the answer of node, node-N, N or an admin address, as it gave it.
func (c *collector) raw(node string, stdout, stderr io.Writer) int {
	in := c.input(c.kube())
	for _, r := range in.Reads {
		if r.Addr != node && (r.Node == 0 || ops.NodeName(r.Node) != node && fmt.Sprint(r.Node) != node) {
			continue
		}
		if r.Facts == nil && !r.Answered {
			fmt.Fprintf(stderr, "can't reach %s at %s: %s\n", node, r.Addr, r.Err)
			return 1
		}
		_, _ = stdout.Write(r.Body)
		if !bytes.HasSuffix(r.Body, []byte("\n")) {
			fmt.Fprintln(stdout)
		}
		if r.Facts == nil {
			fmt.Fprintf(stderr, "can't read %s's answer at %s: %s\n", node, r.Addr, r.Err)
			return 1
		}
		return 0
	}
	for _, n := range ops.Assess(&in).Nodes {
		if n.Node != 0 && (ops.NodeName(n.Node) == node || fmt.Sprint(n.Node) == node) {
			var unread []string
			for _, r := range in.Reads {
				if r.Facts == nil {
					unread = append(unread, r.Addr+": "+r.Err)
				}
			}
			fmt.Fprintf(stderr, "can't reach %s, which the cluster map marks %q; no answer from %s\n", node, n.Mark, strings.Join(unread, "; "))
			return 1
		}
	}
	fmt.Fprintf(stderr, "no node %s in the cluster map or the %d answers this collector read\n", node, len(in.Reads))
	return 1
}
