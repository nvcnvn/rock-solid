package node

import (
	"flag"
	"fmt"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

var swarmOpen = flag.Bool("swarm.open", false, "run the swarm run with the ingredient of every open bug in")

// openBugs are the bugs open on main that the swarm run finds: each keeps the narrowest ingredient of its
// bug out of the run, so that the run is green and finds the next one. The code that leaves one out asks
// !*swarmOpen and counts each time in skipped; whoever fixes the issue removes both it and the row. With -swarm.open every
// ingredient is in, for a night's run or to see a fix.
var openBugs = []struct {
	issue int
	out   string
}{
	{635, "clean_free below 0, with which a full log's cleaner stops for good: 1 is drawn in its place"},
	{637, "write_limit 15 on a disk where one mount's writeback_buffer is over it, with a client daemon killed and a voter crashed or cut off, after which writes wait for a mount for good: no write_limit is set in its place"},
}

// meets637 reports whether d has what issue #637 needs.
func (d *swarmDraw) meets637() bool {
	kind := func(ks ...int) bool {
		return slices.ContainsFunc(d.plan, func(f fault) bool { return slices.Contains(ks, f.kind) })
	}
	small := slices.ContainsFunc(d.disk.blocks[:], func(b [2]uint64) bool {
		return min(b[0], b[1])*uint64(d.disk.writeLimit)/100 < meta.WritebackBuffer
	})
	return d.disk.writeLimit != 0 && small && kind(faultKill) && kind(faultVoter, faultPart)
}

func openBugsString() string {
	if *swarmOpen {
		return "every open bug's ingredient is in (-swarm.open)"
	}
	if len(openBugs) == 0 {
		return "no open bug's ingredient is kept out"
	}
	var b strings.Builder
	b.WriteString("kept out for open bugs:")
	for _, o := range openBugs {
		fmt.Fprintf(&b, "\n  #%d: %s", o.issue, o.out)
	}
	return b.String()
}
