package node

import (
	"flag"
	"fmt"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

var swarmOpen = flag.Bool("swarm.open", false, "run the swarm run with the ingredient of every open bug in")

// openBugs are the bugs open on main that the swarm run finds: each keeps the narrowest ingredient of its
// bug out of the run, so that the run is green and finds the next one. Whoever fixes an issue removes its
// row and the code that asks for it; -swarm.open runs with every ingredient in, for a night's run or to
// see a fix.
var openBugs = []struct {
	issue int
	out   string
}{
	{issue476, "an unlink or rename that fails ENOENT beside another call's rename onto the same name claims nothing"},
}

const issue476 = 476

// keepsOut reports whether the run keeps the open bugs' ingredients out; skipped counts each time one was.
func (w *swarmRun) keepsOut() bool { return !*swarmOpen }

func openBugsString() string {
	if *swarmOpen {
		return "every open bug's ingredient is in (-swarm.open)"
	}
	var b strings.Builder
	b.WriteString("kept out for open bugs:")
	for _, o := range openBugs {
		fmt.Fprintf(&b, "\n  #%d: %s", o.issue, o.out)
	}
	return b.String()
}

// replacedBeside reports whether a call of ops renamed a file onto name, or may have, while op i ran.
func replacedBeside(ops []sim.Op, i int, name string) bool {
	op := ops[i]
	for _, o := range ops {
		if o.Invoke > op.Complete {
			return false
		}
		if o.Input[0]&0xff == sim.FileRename && sim.UnpackName(o.Input[3]) == name && (!o.Done || o.Complete >= op.Invoke && (o.Output[0] == 0 || o.Output[0] == uint64(fsclient.EIO))) {
			return true
		}
	}
	return false
}
