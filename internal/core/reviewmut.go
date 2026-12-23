package core

import (
	"os"
	"strconv"
)

// Mut is the reviewer's bug planted by RSMUT, 0 for none.
var Mut = func() int { n, _ := strconv.Atoi(os.Getenv("RSMUT")); return n }()
