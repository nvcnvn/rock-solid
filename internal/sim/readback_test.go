package sim

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A read whose old page's READ went out (read) and was answered (got) before, during or after a direct write that ran from tick 100
// with its WRITE numbered 52: whom the check excuses, by kernel.
func TestWhatADirectWriteExcuses(t *testing.T) {
	for _, c := range []struct {
		name string
		k    Kernel
		read uint64
		got  core.Tick
		want bool
	}{
		{"5.15 before", Linux5_15, 40, 50, true},
		{"5.15 during", Linux5_15, 40, 150, true},
		{"5.15 after", Linux5_15, 54, 150, false},
		{"6.12a before", Linux6_12a, 40, 50, false},
		{"6.12a during", Linux6_12a, 40, 150, true},
		{"6.12a after", Linux6_12a, 54, 150, false},
		{"6.18 before", Linux6_18, 40, 50, false},
		{"6.18 during", Linux6_18, 40, 150, false},
	} {
		h := &History{}
		h.ops = make([]Op, 2)
		h.ops[0].Invoke = 100
		p := &Process{m: &Mount{k: c.k, hist: h, unique: 50}, op: 0}
		p.sendsDirect()
		h.owed = map[int]*besideRead{1: {pages: []besidePage{{page: 0, read: c.read, got: c.got}}}}
		h.ops[1].Output[3] = 1 << 40
		if got := h.ReadBack(1, true, 8, 0); got != c.want {
			t.Errorf("%s: excused %v, not %v", c.name, got, c.want)
		}
	}
}
