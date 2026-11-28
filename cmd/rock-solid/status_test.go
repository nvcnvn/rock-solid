package main

import (
	"io"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

func TestStatusUsageExits64(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"-o", "yaml"}, {"extra"}} {
		if code := runStatus(args, io.Discard, io.Discard); code != ops.ExitUsage {
			t.Errorf("status %v exits %d", args, code)
		}
	}
	if code := runExplain([]string{"pg"}, io.Discard, io.Discard); code != ops.ExitUsage {
		t.Errorf("explain without a name exits %d", code)
	}
}
