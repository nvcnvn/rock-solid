// Command filehist records what processes on several hosts read and wrote in the same files of one
// mounted volume, and checks the joined histories for close-to-open consistency, for
// scripts/home-cluster.sh ("Consistency checking" in docs/design/testing-clusters.md).
//
//	filehist run -dir d -o host.hist -client n -stop file [-files 6] [-size 262144] [-pause 400ms] [-seed s]
//	filehist check [-json] name=host.hist,host.clock ...
//
// run takes turns with every other host's run on the files of d: a writing turn holds the file's
// flock from before its open to after its close, a reading one holds none. It ends once the stop
// file exists, and prints a line per failed call: the Unix time its turn began, the call, the error.
//
// A clock file maps a host's CLOCK_MONOTONIC_RAW onto the controller's: a first line "# <controller
// ns> <Unix ns>", then a line per round trip, "<controller ns at the ask> <host ns> <controller ns
// at the answer>".
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

func main() {
	if len(os.Args) < 2 {
		fatal(errors.New("usage: filehist run|check [flags]"))
	}
	switch os.Args[1] {
	case "run":
		var w workload
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		fs.StringVar(&w.dir, "dir", "", "the directory of the shared files, on the mount")
		out := fs.String("o", "", "the history file to append to, on a local file system")
		client := fs.Uint("client", 0, "this process's client number, 1 to 7, each host's its own")
		fs.StringVar(&w.stop, "stop", "", "the file whose appearance ends the run")
		fs.IntVar(&w.files, "files", 6, "how many files the hosts share")
		fs.IntVar(&w.size, "size", 256<<10, "the size a file grows to")
		fs.DurationVar(&w.pause, "pause", 400*time.Millisecond, "the wait between two turns")
		seed := fs.Uint64("seed", 1, "the seed of the turns")
		_ = fs.Parse(os.Args[2:])
		if w.dir == "" || *out == "" || w.stop == "" || *client < 1 || *client > maxClient {
			fatal(errors.New("run needs -dir, -o, -stop and a -client of 1 to 7"))
		}
		if err := w.run(*out, uint32(*client), *seed); err != nil {
			fatal(err)
		}
	case "check":
		fs := flag.NewFlagSet("check", flag.ExitOnError)
		asJSON := fs.Bool("json", false, "print the report as JSON")
		_ = fs.Parse(os.Args[2:])
		var hosts []host
		for _, a := range fs.Args() {
			name, files, ok := strings.Cut(a, "=")
			hist, clock, ok2 := strings.Cut(files, ",")
			if !ok || !ok2 {
				fatal(fmt.Errorf("%q is no name=history,clock", a))
			}
			h, err := readHost(name, hist, clock)
			if err != nil {
				fatal(err)
			}
			hosts = append(hosts, h)
		}
		rep, err := check(hosts)
		if err != nil {
			fatal(err)
		}
		if *asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(rep)
		} else {
			fmt.Println(rep)
		}
		if rep.Break != "" {
			os.Exit(1)
		}
	default:
		fatal(fmt.Errorf("no command %q", os.Args[1]))
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "filehist:", err)
	os.Exit(2)
}

func readHost(name, hist, clock string) (host, error) {
	b, err := os.ReadFile(hist)
	if err != nil {
		return host{}, err
	}
	// A process killed inside its last write leaves a part of an event, which records nothing.
	h, err := sim.ReadHistory(b[:len(b)-len(b)%sim.EventBytes])
	if err != nil {
		return host{}, fmt.Errorf("%s: %w", hist, err)
	}
	c, err := os.ReadFile(clock)
	if err != nil {
		return host{}, err
	}
	m, err := parseClock(string(c))
	if err != nil {
		return host{}, fmt.Errorf("%s: %w", clock, err)
	}
	return host{name: name, ops: h.Ops(), clock: m}, nil
}
