package fsclient

import (
	"fmt"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A client that reserved directory slots after the export and was paused across the restore, and a
// new one, whose reservation gives the same slots again: each makes directories with files in them.
// Every mkdir ends, and no inode number is given twice, nor one a lost file had.
func TestAMkdirTakesAnotherSlotWhenARestoreGaveItsOwnAgain(t *testing.T) {
	for _, oldFirst := range []bool{true, false} {
		for _, between := range []int{0, 1, 5, 15, 16, 20} {
			t.Run(fmt.Sprintf("oldFirst=%v/lostDirs=%d", oldFirst, between), func(t *testing.T) {
				h := newMount(t, Config{})
				h.create(meta.RootInode, "kept")
				export := h.exported()
				made := map[uint64]string{}
				work := func(m *mount, who string, dirs, files int) {
					for i := range dirs {
						ch := make(chan uint64, 1)
						go func() { ch <- m.mkdir(meta.RootInode, fmt.Sprint(who, "d", i)) }()
						var d uint64
						select {
						case d = <-ch:
						case <-time.After(3 * time.Second):
							t.Fatalf("%s: mkdir %d never ends: it sends the same Txn again for ever", who, i)
						}
						if made[d] != "" {
							t.Fatalf("%s: dir %#x is %s's", who, d, made[d])
						}
						made[d] = who
						for j := range files {
							ino, _ := m.create(d, fmt.Sprint("f", j))
							if made[ino] != "" {
								t.Fatalf("%s: file %#x is %s's", who, ino, made[ino])
							}
							made[ino] = who
						}
					}
				}
				work(h, "lost", between, 70)
				h.restored(export, 1)
				h.m.SetSession(8, &h.out)
				h.serve()
				n := h.beside(2)
				a, b := h, n
				if !oldFirst {
					a, b = n, h
				}
				work(a, "a", 3, 70)
				work(b, "b", 20, 70)
				work(a, "a2", 40, 70)
			})
		}
	}
}
