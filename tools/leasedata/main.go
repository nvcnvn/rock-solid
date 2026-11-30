// Command leasedata turns a lease conformance trace (internal/lease's TestConformLease) into the data module the epoch
// model's lease trace spec, models/epoch/trace_lease.tla, reads: the run's clock rates and one line per lease step. It
// decides no step; its judgement is the mapping of real time onto the spec's Tick (specTime), of the code's support epoch
// onto the spec's (specEpoch) and of each record onto the spec action that takes it (line).
//
//	leasedata [-module trace_data] lease.trace > trace_data.tla
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// specTime is a record's real time in the spec's unit, 10 ms. The run takes every step at a 10 ms instant and the spec's
// Tick moves now only to its next deadline once no step is due, so a record later than the line before is a tick line the
// trace spec takes by as many Ticks as reach it: a deadline between them at which the code took no step the spec has due
// leaves no Tick, and the trace fails there. A time off the 10 ms grid has no spec instant.
func specTime(t uint64) (uint64, error) {
	if t%10_000 != 0 {
		return 0, fmt.Errorf("time %d µs is not a whole 10 ms", t)
	}
	return t / 10_000, nil
}

// specEpoch is the spec's support epoch for the code's: the spec's Init gives every pair epoch 1, the grant of a
// bootstrap with lease expiry left open, so its first grant takes 2 where a new grantor's takes 1.
func specEpoch(support uint64) uint64 { return support + 1 }

func boolTLA(b bool) string {
	if b {
		return "TRUE"
	}
	return "FALSE"
}

// held is a grant or heartbeat line's holder state after the step: a window open and a lease.
func held(f uint64) string {
	return fmt.Sprintf("w |-> %s, a |-> %s", boolTLA(f&1 != 0), boolTLA(f&2 != 0))
}

// faults are the spec actions of OutLeaseFault's faults: a wake whose CLOCK_BOOTTIME gained nothing and that delivered no
// Resumed is Wake's hidden branch, "hide".
var faults = map[uint64]string{1: "suspend", 2: "wake", 3: "hide", 4: "pause", 5: "thaw"}

// line is the spec line a record takes: a grant is RoundTrip, as the run's messages arrive as sent; a heartbeat sent and
// taken at once is Beat, one sent to a stopped holder SendHb and its arrival RecvHb.
func line(r *trace.Record) (string, error) {
	f := r.Fields
	switch r.Name {
	case trace.OutLeaseGrant:
		return fmt.Sprintf(`[k |-> "grant", h |-> %d, g |-> %d, ep |-> %d, bound |-> %d, margin |-> %d, %s]`,
			r.Node, f[0], specEpoch(f[1]), f[2], f[3], held(f[4])), nil
	case trace.OutLeaseBeat:
		switch f[1] {
		case 0:
			return fmt.Sprintf(`[k |-> "beat", h |-> %d, g |-> %d, %s]`, f[0], r.Node, held(f[2])), nil
		case 1:
			return fmt.Sprintf(`[k |-> "sendhb", h |-> %d, g |-> %d]`, f[0], r.Node), nil
		case 2:
			return fmt.Sprintf(`[k |-> "recvhb", h |-> %d, g |-> %d, %s]`, r.Node, f[0], held(f[2])), nil
		}
	case trace.OutLeaseFault:
		if k, ok := faults[f[0]]; ok {
			if f[1]%10 != 0 {
				return "", fmt.Errorf("a cut of %d µs is no whole spec reading of 10 µs", f[1])
			}
			return fmt.Sprintf(`[k |-> %q, n |-> %d, cut |-> %d]`, k, r.Node, f[1]/10), nil
		}
	case trace.OutLeaseHeld:
		return fmt.Sprintf(`[k |-> "held", h |-> %d, g |-> %d, valid |-> %s, live |-> %s]`, r.Node, f[0], boolTLA(f[1] != 0), boolTLA(f[2] != 0)), nil
	}
	return "", fmt.Errorf("record %s has no lease step", r.Name)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "leasedata: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	module := flag.String("module", "trace_data", "module name")
	flag.Parse()
	if flag.NArg() != 1 {
		fatal("usage: leasedata [-module name] lease.trace")
	}
	f, err := os.Open(flag.Arg(0))
	if err != nil {
		fatal("%v", err)
	}
	defer f.Close()
	var rates, slews, lines []string
	var now uint64
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		r, err := trace.Parse(sc.Bytes())
		if err != nil {
			fatal("line %d: %v", n, err)
		}
		if r.Name == trace.OutLeaseRates {
			rates = append(rates, fmt.Sprintf("%d :> {%d}", r.Node, r.Fields[0]))
			slews = append(slews, fmt.Sprintf("%d :> {%d}", r.Node, int64(r.Fields[1])-1000))
			continue
		}
		t, err := specTime(uint64(r.Tick))
		if err != nil {
			fatal("line %d: %v", n, err)
		}
		if t > now {
			now = t
			lines = append(lines, fmt.Sprintf(`[k |-> "tick", t |-> %d]`, t))
		}
		l, err := line(&r)
		if err != nil {
			fatal("line %d: %v", n, err)
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		fatal("%v", err)
	}
	if len(rates) != 2 || len(lines) == 0 {
		fatal("the trace has no rates for its two nodes or no lease step")
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	fmt.Fprintf(w, "---- MODULE %s ----\nEXTENDS Integers, TLC\n", *module)
	fmt.Fprintf(w, "TRates == %s\n", strings.Join(rates, " @@ "))
	fmt.Fprintf(w, "TSlews == %s\n", strings.Join(slews, " @@ "))
	fmt.Fprintf(w, "TMaxTime == %d\n", now+1)
	fmt.Fprintf(w, "Trace == <<\n  %s\n>>\n====\n", strings.Join(lines, ",\n  "))
}
