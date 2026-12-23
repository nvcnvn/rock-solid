package testenv

import (
	"bytes"
	"encoding/hex"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// Until v0.1.0 is tagged a changed encoding rewrites its line, and Frozen fails on a line this build does not encode, so
// a field appended is frozen too. The last commit before the tag removes this flag and that check; scripts/release.sh
// refuses the tag until then. From then on a change is a new name beside the old line.
var rewrite = flag.Bool("frozen.update", false, "rewrite the frozen encodings the tests run read, before the v0.1.0 tag")

// Frozen is the encodings the golden file at path froze, each a line of its name and its bytes in hex; got is what
// this build encodes under each name, which -frozen.update writes there instead, keeping the file's comments.
func Frozen(t testing.TB, path string, got map[string][]byte) map[string][]byte {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil && !*rewrite {
		t.Fatal(err)
	}
	frozen, out := map[string][]byte{}, []string{}
	for line := range strings.Lines(string(file)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			out = append(out, line)
			continue
		}
		name, h, ok := strings.Cut(line, " ")
		b, err := hex.DecodeString(h)
		if !ok || err != nil {
			t.Fatalf("%s: bad line %q", path, line)
		}
		frozen[name] = b
		if g, ok := got[name]; ok {
			if !*rewrite && !bytes.Equal(g, b) {
				t.Errorf("%s: %s is not what this build encodes; before the v0.1.0 tag, -frozen.update rewrites it", path, name)
			}
			out = append(out, fmt.Sprintf("%s %x", name, g))
		}
	}
	if !*rewrite {
		return frozen
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if _, ok := frozen[name]; !ok {
			out = append(out, fmt.Sprintf("%s %x", name, got[name]))
		}
	}
	if b := []byte(strings.Join(out, "\n") + "\n"); !bytes.Equal(b, file) {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return got
}
