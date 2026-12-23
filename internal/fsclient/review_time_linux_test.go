package fsclient

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"golang.org/x/sys/unix"
)

// The time of a chmod, touch and link of an idle file on the real kernel, the owner answering at once.
func TestReviewRealKernelTimeOfIdleCalls(t *testing.T) {
	r := newRealMount(t, Config{})
	p := filepath.Join(r.dir, "f")
	if err := os.WriteFile(p, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	const n = 3000
	for _, c := range []struct {
		name string
		call func(i int) error
	}{
		{"chmod", func(i int) error { return unix.Chmod(p, uint32(0o600+i%8)) }},
		{"touch", func(i int) error { return os.Chtimes(p, time.Unix(int64(i), 0), time.Unix(int64(i), 0)) }},
		{"open(O_CREAT|O_TRUNC)", func(int) error {
			f, err := os.Create(p)
			if err == nil {
				err = f.Close()
			}
			return err
		}},
	} {
		start := time.Now()
		var before, after int
		r.do(func() { before = total(r.seen) })
		for i := range n {
			if err := c.call(i); err != nil {
				t.Fatal(err)
			}
		}
		r.do(func() { after = total(r.seen) })
		t.Logf("%s: %v a call, %.2f requests of the kernel", c.name, time.Since(start)/n, float64(after-before)/n)
	}
}

func total(m map[fuseproto.Opcode]int) (n int) {
	for _, v := range m {
		n += v
	}
	return n
}
