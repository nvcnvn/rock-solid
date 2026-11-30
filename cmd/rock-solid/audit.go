package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// auditor is the I/O of `rock-solid audit`: it finds every node, then reads the leader, every
// node and the leader again, an answer's age apart, so the checks can order the leader's
// committed state before and after each node's.
type auditor struct {
	*collector
	start time.Time
	// found is the discovery's reads, each node's admin address and the leader's.
	found []ops.Read
}

func (a *auditor) tick(t time.Time) core.Tick { return core.Tick(t.Sub(a.start) / time.Microsecond) }

func (a *auditor) timed(addr string) ops.Read {
	sent := a.now()
	r := a.read(addr, "")
	r.Sent, r.Got = a.tick(sent), a.tick(a.now())
	if r.Facts != nil {
		r.Node = r.Facts.Node.ID
	}
	return r
}

// pass reads the leader the discovery found, then the other nodes named (every node for nil) at
// once, then the leader again; for every node it keeps the discovery's failed reads too.
func (a *auditor) pass(named []uint32) []ops.Read {
	var out []ops.Read
	li := ops.LeaderRead(a.found)
	if li >= 0 {
		out = append(out, a.timed(a.found[li].Addr))
		a.wait(ops.AnswerAge)
	}
	var addrs []string
	for i, r := range a.found {
		switch {
		case r.Facts == nil && named == nil:
			out = append(out, r)
		case i != li && r.Facts != nil && (named == nil || slices.Contains(named, r.Node)):
			addrs = append(addrs, r.Addr)
		}
	}
	reads := make([]ops.Read, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Go(func() { reads[i] = a.timed(addr) })
	}
	wg.Wait()
	out = append(out, reads...)
	if li >= 0 {
		a.wait(ops.AnswerAge)
		out = append(out, a.timed(a.found[li].Addr))
	}
	return out
}

// audit reads the cluster and checks it against earlier reads, reading the nodes a failure names
// again before it stands, and returns the audit with the reads the next should compare with.
func (a *auditor) audit(earlier []ops.Read) (*ops.Audit, []ops.Read) {
	k, _ := a.kube()
	a.found = a.discover(k)
	now := a.pass(nil)
	au := ops.NewAudit(a.cluster, a.now(), earlier, now, ops.AnswerAge)
	if named := au.Named(); len(named) > 0 {
		again := a.pass(named)
		au.Confirm(ops.NewAudit(a.cluster, a.now(), append(slices.Clip(earlier), now...), again, ops.AnswerAge))
		now = append(now, again...)
	}
	return au, now
}

// runAudit is `rock-solid audit [--explain <check>] [-o text|json] [--watch] [flags]`: its exit
// code is 4 for a confirmed failure, 5 when no check could tell, else 0.
func runAudit(args []string, stdout, stderr io.Writer) int {
	return auditOn(&collector{}, args, stdout, stderr)
}

func auditOn(c *collector, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.flags(fs)
	out := fs.String("o", "text", "the output: text or json")
	explain := fs.String("explain", "", "a check to explain: what it holds, its property, when it reads unknown and what it found")
	watch := fs.Bool("watch", false, "audit every 2 s, comparing each read with the last, with a line per change of a check's result")
	pos, err := parseAnyOrder(fs, args)
	if err != nil || len(pos) != 0 || *out != "text" && *out != "json" || *watch && *explain != "" {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid audit [--explain <check>] [-o text|json] [--watch] [flags]")
		}
		return ops.ExitUsage
	}
	a := &auditor{collector: c, start: c.now()}
	var last []ops.Read
	read := func() *ops.Audit {
		au, now := a.audit(last)
		last = now
		return au
	}
	if *watch {
		redraw(stdout, *out == "json", read, (*ops.Audit).Text, func(au *ops.Audit) string { return au.At }, auditChanges)
		return 0
	}
	au := read()
	switch {
	case *explain != "":
		s, err := au.Explain(*explain)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return ops.ExitUsage
		}
		fmt.Fprint(stdout, s)
	case *out == "json":
		b, _ := json.MarshalIndent(au, "", "  ")
		fmt.Fprintf(stdout, "%s\n", b)
	default:
		fmt.Fprint(stdout, au.Text())
	}
	return int(au.State())
}

// auditChanges is a line per check whose result changed.
func auditChanges(was, now *ops.Audit) []string {
	var out []string
	for i, c := range now.Checks {
		if i < len(was.Checks) && was.Checks[i].Result == c.Result {
			continue
		}
		line := fmt.Sprintf("%s: %s", c.Check, c.Result)
		switch {
		case len(c.Violations) > 0:
			line += ": " + c.Violations[0].Text
		case c.Why != "":
			line += ": " + c.Why
		}
		out = append(out, line)
	}
	return out
}
