package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
)

// runHolder runs the descriptor holder: it keeps each mount's /dev/fuse descriptor and state a
// root daemon hands it on its socket, for the daemon's successor ("Daemon restart and upgrade").
func runHolder(args []string, stderr io.Writer) int {
	sock, code := parseHolder(args, stderr)
	if sock == "" {
		return code
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(stderr, "rock-solid holder:", err)
		return 1
	}
	l, err := fuse.Listen(sock)
	if err == nil {
		err = fuse.NewHolder().Serve(l)
	}
	fmt.Fprintln(stderr, "rock-solid holder:", err)
	return 1
}
