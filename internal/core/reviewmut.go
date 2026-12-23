package core

import (
	"os"
	"strconv"
)

// Mut is the reviewer's bug planted by RSMUT, 0 for none, and MutHits how often it changed what the code did.
var (
	Mut     = func() int { n, _ := strconv.Atoi(os.Getenv("RSMUT")); return n }()
	MutHits int
)

// Hit reports whether bug n is planted, at a point where it changes what the code does.
func Hit(n int) bool {
	if Mut == n {
		MutHits++
	}
	return Mut == n
}
