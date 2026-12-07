//go:build !linux

package main

import (
	"fmt"
	"io"
)

func runHolder(args []string, stderr io.Writer) int {
	if sock, code := parseHolder(args, stderr); sock == "" {
		return code
	}
	fmt.Fprintln(stderr, "rock-solid holder runs on Linux only: it holds /dev/fuse descriptors")
	return 1
}
