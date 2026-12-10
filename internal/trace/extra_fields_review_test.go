package trace

import (
	"bytes"
	"errors"
	"testing"
)

// A line Parse reads with extra fields is the record of its known fields followed by new
// key=value fields, none repeating a known field's key.
func FuzzParseExtraFields(f *testing.F) {
	for _, line := range everyName {
		f.Add([]byte(line + " zone=3"))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		r, err := Parse(line)
		if !errors.Is(err, ErrExtraFields) {
			return
		}
		known := append(r.Append(nil), ' ')
		if !bytes.HasPrefix(line, known) {
			t.Fatalf("read %q as %q", line, known)
		}
		for _, tok := range bytes.Split(line[len(known):], []byte(" ")) {
			k, _, ok := bytes.Cut(tok, []byte("="))
			if !ok || len(k) == 0 || fieldIndex(schemas[r.Name].fields, k) >= 0 {
				t.Fatalf("read %q with extra field %q", line, tok)
			}
		}
	})
}

// A known record whose extra field repeats one of its own keys is no newer release's line.
func TestParseRefusesAnExtraFieldRepeatingAKnownKey(t *testing.T) {
	if _, err := Parse([]byte("1000 65535 output pass=0 Clock boot=1000 raw=1000 wall=1764410000000000 run=7 stalled=0 run=8")); err == nil || errors.Is(err, ErrExtraFields) {
		t.Fatalf("parsed with %v", err)
	}
}
