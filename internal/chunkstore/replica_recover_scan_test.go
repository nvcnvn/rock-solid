package chunkstore

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A lead refilling one disk while a copy onto it runs finds nothing to start without walking every
// chunk it has left: recoverWork asks each event, and a refill lists the disk's whole share (#107
// review B1).
func TestNextWithItsOneTargetBusyTakesNoWalk(t *testing.T) {
	per := func(n int) time.Duration {
		l := lead{todo: make([]recoverChunk, n)}
		for j := range l.todo {
			l.todo[j] = recoverChunk{chunk: core.ChunkID{Volume: 1, Inode: 7, Index: uint32(j)}, targets: 1 << 2}
		}
		l.listed[2] = n
		start := time.Now()
		for range 200 {
			if j, _ := l.next(1 << 2); j >= 0 {
				t.Fatalf("chunk %d starts onto a busy target", j)
			}
		}
		return time.Since(start)
	}
	small, big := per(1_000), per(100_000)
	if big > 10*small+time.Millisecond {
		t.Fatalf("200 calls of next with its one target busy: %v over 1,000 chunks, %v over 100,000", small, big)
	}
}
