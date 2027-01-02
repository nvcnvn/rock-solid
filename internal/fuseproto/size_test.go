package fuseproto

import "testing"

// The kernel's size is good once it is the one answered, or, beside a process of its node that writes at the end, once it passed one
// answered from below. A size left by another node is neither: short of the file, or past it.
func TestTheKernelsSizeIsTaken(t *testing.T) {
	type asked struct{ before, answer, after uint64 }
	for _, c := range []struct {
		name string
		asks []asked
		want bool
	}{
		{"taken", []asked{{1, 5, 5}}, true},
		{"taken down", []asked{{5, 1, 1}}, true},
		{"discarded", []asked{{1, 5, 1}, {1, 5, 1}}, false},
		{"discarded, past the file", []asked{{5, 1, 5}, {5, 1, 5}}, false},
		{"past the file, and growing", []asked{{5, 1, 6}, {6, 2, 7}}, false},
		{"growing under it", []asked{{1, 2, 1}, {1, 3, 2}}, true},
		{"grown, short of each answer", []asked{{1, 4, 2}, {2, 5, 3}}, false},
		{"empty", []asked{{0, 0, 0}}, true},
	} {
		var s SizeTaken
		got := false
		for _, a := range c.asks {
			got = s.Answered(a.before, a.answer, a.after)
		}
		if got != c.want {
			t.Errorf("%s: %v, not %v", c.name, got, c.want)
		}
	}
}
