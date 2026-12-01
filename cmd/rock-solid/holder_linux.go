package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// runHolder runs the descriptor holder: it keeps each mount's /dev/fuse descriptor and state a
// root daemon hands it on its socket, for the daemon's successor ("Daemon restart and upgrade").
func runHolder(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("holder", flag.ContinueOnError)
	flags.SetOutput(stderr)
	sock := flags.String("socket", "", "the Unix socket daemons hand descriptors to")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *sock == "" {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid holder --socket path")
		}
		return ops.ExitUsage
	}
	if err := os.Remove(*sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(stderr, "rock-solid holder:", err)
		return 1
	}
	l, err := fuse.Listen(*sock)
	if err == nil {
		err = fuse.NewHolder().Serve(l)
	}
	fmt.Fprintln(stderr, "rock-solid holder:", err)
	return 1
}
