package fsclient

import (
	"testing"
	"time"
)

// Every state write lists the losses. A crash that caught n files open and unsaved leaves n handles to
// tell: twice the files must not cost four times the listing.
func TestReviewListingTheLossesIsNotQuadratic(t *testing.T) {
	took := func(n int) time.Duration {
		m := New(Config{Session: 1})
		for i := range n {
			ino := uint64(1<<32 + i)
			m.node(ino)
			m.lose(ino, EIO)
			m.handles[ino] = &handle{ino: ino, file: true, session: 1, lost: EIO}
			m.files = append(m.files, ino)
		}
		best := time.Hour
		for range 3 {
			at := time.Now()
			m.Unreported(nil)
			best = min(best, time.Since(at))
		}
		return best
	}
	a, b, c := took(2000), took(8000), took(20000)
	t.Logf("one state write lists the losses of 2,000 files in %v, 8,000 in %v, 20,000 in %v", a, b, c)
	if b > 8*a {
		t.Errorf("4 times the files cost %.0f times the time", float64(b)/float64(a))
	}
}
