package rdmanet

import (
	"fmt"
	"os"
	"testing"
)

func init() {
	if os.Getenv("RDMANET_DEBUG") != "" {
		debugf = func(f string, a ...any) { println(fmtS(f, a...)) }
	}
}

var _ = testing.Short

func fmtS(f string, a ...any) string { return fmt.Sprintf(f, a...) }
