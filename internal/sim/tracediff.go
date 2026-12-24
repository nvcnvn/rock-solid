package sim

import (
	"bytes"
	"strconv"
)

// TraceDiffError names the first line where two traces differ, numbered from 1.
type TraceDiffError struct {
	Line int
	A    string
	B    string
}

// Error quotes the line from each trace.
func (e *TraceDiffError) Error() string {
	return "traces differ at line " + strconv.Itoa(e.Line) + ":\n  " + e.A + "\n  " + e.B
}

// CompareTraces returns nil for byte-identical traces, or a TraceDiffError naming the first differing line.
func CompareTraces(a, b []byte) error {
	if bytes.Equal(a, b) {
		return nil
	}
	la := bytes.SplitAfter(a, []byte{'\n'})
	lb := bytes.SplitAfter(b, []byte{'\n'})
	for i := 0; ; i++ {
		if i >= len(la) || i >= len(lb) || !bytes.Equal(la[i], lb[i]) {
			return &TraceDiffError{Line: i + 1, A: lineAt(la, i), B: lineAt(lb, i)}
		}
	}
}

func lineAt(lines [][]byte, i int) string {
	if i >= len(lines) || len(lines[i]) == 0 {
		return "(end of trace)"
	}
	return string(bytes.TrimSuffix(lines[i], []byte{'\n'}))
}
