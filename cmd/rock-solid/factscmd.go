package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

const factsUsage = `usage: rock-solid facts --diff [--add <inspect.json>]... [-o text|json] [flags]
       rock-solid facts <node> [flags]

facts --diff sets every node report beside the cluster map and prints each disagreement that is
past its deadline or that nothing will settle; one still settling is hidden until its deadline
passes, and -o json lists every row. When this collector, not a report, dates a row, it reads the
cluster again after two heartbeats to age or confirm it. Exit 0 when no row is act or never, 1 when
one is, 64 for a command line it cannot parse.

-o json prints one rock-solid.io/facts-diff/v1 document; within v1 fields are only added.
  schema, cluster, at   the schema, the cluster's name, when it was read (UTC)
  cluster_map           where the cluster map came from: from (leader, voter, table or none),
                        node, applied, table_epoch
  rows[]                one per disagreement, never first, then act, then settling:
    kind                old-table, old-session-table, fenced-session,
                        fenced-session-lease-running, member-down, recovering, stuck,
                        catching-up, down-disk-open, leader-soft-state, halted,
                        attached-to-fenced
    class               settling: the protocol settles it by its deadline; act: nothing in the
                        cluster will, or it is past its deadline; never: the protocol forbids it
    node                the node it is on, 0 for a pool
    subject             what disagrees: a node, disk, session, pool, replica or volume
    text                what disagrees, in words
    since, since_from   when it began (UTC), dated by the reports (facts) or by this
                        collector's first sight of it (collector)
    deadline            when a settling row becomes act (UTC), "" for none
    meaning             what it means for data and applications
    action              what to do
  inspected[]           each --add disk: read_at, path, disk, node, mark, torn_records, chunks;
                        pgs[] (pool, pg, decided, writes_since_decision, listed_chunks,
                        map_interval, map_member); replicas[] (group, id, term, vote, commit,
                        last_index, leader_commit)

facts <node> prints one node's GET /facts answer as it gave it; <node> is node-N, N or its
admin address.

flags:
`

// runFacts is `rock-solid facts --diff` and `rock-solid facts <node>`.
func runFacts(args []string, stdout, stderr io.Writer) int {
	var c collector
	fs := flag.NewFlagSet("facts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, factsUsage); fs.PrintDefaults() }
	c.flags(fs)
	diff := fs.Bool("diff", false, "print the disagreements between the node reports and the cluster map")
	out := fs.String("o", "text", "the output of --diff: text or json")
	var added []ops.Inspect
	fs.Func("add", "a file `rock-solid inspect` printed, set beside the cluster map as its node's report; repeatable", func(p string) error {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		in, err := ops.DecodeInspect(b)
		added = append(added, in)
		return err
	})
	var node string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		node, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *out != "text" && *out != "json" || (node != "") == (*diff || len(added) > 0) {
		if err == nil {
			fs.Usage()
		}
		return ops.ExitUsage
	}
	if node != "" {
		return c.raw(node, stdout, stderr)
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

// diff reads the cluster and diffs it, reading again after ops.ReadAgain when a row is dated only
// by this collector.
func (c *collector) diff(added []ops.Inspect) *ops.Diff {
	var s ops.Seen
	in := c.input()
	df := s.Diff(&in, added)
	if df.Unsettled() {
		c.wait(ops.ReadAgain)
		in = c.input()
		df = s.Diff(&in, added)
	}
	return df
}

// raw prints the answer of node, node-N, N or an admin address, as it gave it.
func (c *collector) raw(node string, stdout, stderr io.Writer) int {
	in := c.input()
	for _, r := range in.Reads {
		if r.Addr != node && (r.Node == 0 || ops.NodeName(r.Node) != node && fmt.Sprint(r.Node) != node) {
			continue
		}
		if r.Facts == nil {
			fmt.Fprintf(stderr, "can't reach %s at %s: %s\n", node, r.Addr, r.Err)
			return 1
		}
		_, _ = stdout.Write(r.Body)
		if !bytes.HasSuffix(r.Body, []byte("\n")) {
			fmt.Fprintln(stdout)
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
