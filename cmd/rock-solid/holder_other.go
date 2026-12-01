//go:build !linux

package main

import (
	"fmt"
	"io"
)

func runHolder(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "rock-solid holder runs on Linux only: it holds /dev/fuse descriptors")
	return 1
}
