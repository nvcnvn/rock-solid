package chunkstore

import (
	"runtime/debug"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// A lead refilling one disk while a copy onto it runs finds nothing to start without walking every
// chunk it has left: recoverWork asks each event, and a refill lists the disk's whole share (#107
// review B1).
func TestNextWithItsOneTargetBusyTakesNoWalk(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	per := func(n int) time.Duration {
		l := lead{todo: make([]recoverChunk, n)}
		for j := range l.todo {
			l.todo[j] = recoverChunk{chunk: core.ChunkID{Volume: 1, Inode: 7, Index: uint32(j)}, targets: 1 << 2}
		}
		l.listed[2] = n
		start := testenv.CPUTime(t)
		for range 200 {
			if j, _ := l.next(1 << 2); j >= 0 {
				t.Fatalf("chunk %d starts onto a busy target", j)
			}
		}
		return testenv.CPUTime(t) - start
	}
	small, big := per(1_000), per(100_000)
	if big > 10*small+time.Millisecond {
		t.Fatalf("200 calls of next with its one target busy: %v over 1,000 chunks, %v over 100,000", small, big)
	}
}

// A lead lacking two members, with a copy running onto one of them, walks its chunks once to find
// none it can start, and not again on every event until a copy ends or a retry: after a two-disk
// loss the copies onto one disk alone keep that place busy (stack117 review F3).
func TestNextWithOneOfTwoTargetsBusyWalksOnce(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	per := func(n int) time.Duration {
		l := lead{todo: make([]recoverChunk, n)}
		for j := range l.todo {
			l.todo[j] = recoverChunk{chunk: core.ChunkID{Volume: 1, Inode: 7, Index: uint32(j)}, targets: 1<<1 | 1<<2}
		}
		l.listed[1], l.listed[2] = n, n
		start := testenv.CPUTime(t)
		for range 200 {
			if j, _ := l.next(1 << 2); j >= 0 {
				t.Fatalf("chunk %d starts onto a busy target", j)
			}
		}
		return testenv.CPUTime(t) - start
	}
	small, big := per(1_000), per(100_000)
	if big > 10*small+time.Millisecond {
		t.Fatalf("200 calls of next with one of two targets busy: %v over 1,000 chunks, %v over 100,000", small, big)
	}
}
