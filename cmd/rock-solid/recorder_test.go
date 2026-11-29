package main

import (
	"bytes"
	"slices"
	"testing"
	"time"
)

// Files past recorder_bytes or ended before recorder_keep ago are deleted, oldest first, as the
// next file opens, and the file being written never is.
func TestRecorderRetention(t *testing.T) {
	line := bytes.Repeat([]byte("x"), 299)
	line = append(line, '\n')
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	run := func(keep time.Duration, limit int64) (all, left []string) {
		w := &recWriter{dir: t.TempDir(), keep: keep, bytes: limit}
		defer w.close()
		for i := range 10 {
			at := t0.Add(time.Duration(i) * time.Hour)
			if err := w.write(at, line); err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				if err := w.writeFacts([]byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
			all = append(all, at.Format(stemLayout))
		}
		fs, err := recFiles(w.dir, t0.Add(9*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			if left = append(left, f.stem); len(left) > 1 && left[len(left)-2] == f.stem {
				left = left[:len(left)-1]
			}
		}
		return all, left
	}
	all, left := run(24*time.Hour, 1000)
	if !slices.Equal(left, all[6:]) {
		t.Fatalf("over 1,000 bytes of 300-byte files kept %v, want the newest three before the last opened, of %v", left, all)
	}
	all, left = run(5*time.Hour, 1<<30)
	if !slices.Equal(left, all[3:]) {
		t.Fatalf("a 5 h keep kept %v, want those ended since hour 4 of %v", left, all)
	}
	all, left = run(time.Nanosecond, 1)
	if !slices.Equal(left, all[9:]) {
		t.Fatalf("limits nothing meets kept %v, want the file being written", left)
	}
}
