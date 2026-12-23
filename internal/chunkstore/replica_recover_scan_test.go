package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// refill is a lead with 1,000 chunks left, each lacked by the members at places targets.
func refill(targets uint8) *lead {
	l := &lead{todo: make([]recoverChunk, 1_000)}
	for j := range l.todo {
		l.todo[j] = recoverChunk{chunk: core.ChunkID{Volume: 1, Inode: 7, Index: uint32(j)}, targets: targets}
	}
	for p := range l.listed {
		if targets&(1<<p) != 0 {
			l.listed[p] = len(l.todo)
		}
	}
	return l
}

// walks reports whether next, with place 2 busy, walks l's chunks: the last one is made one that a walk starts, behind the lead's back.
func walks(l *lead) bool {
	last := &l.todo[len(l.todo)-1]
	was := last.targets
	last.targets = 1 << 1
	j, _ := l.next(1 << 2)
	last.targets = was
	return j == len(l.todo)-1
}

// A lead refilling one disk while a copy onto it runs finds nothing to start without walking every
// chunk it has left: recoverWork asks each event, and a refill lists the disk's whole share (#107
// review B1).
func TestNextWithItsOneTargetBusyTakesNoWalk(t *testing.T) {
	l := refill(1 << 2)
	if walks(l) {
		t.Fatal("next walks the chunks with its one target busy")
	}
	l.listed[1] = 1
	if !walks(l) {
		t.Fatal("next does not walk with a target that is not busy")
	}
}

// A lead lacking two members, with a copy running onto one of them, walks its chunks once to find
// none it can start, and not again on every event until a copy ends or a retry: after a two-disk
// loss the copies onto one disk alone keep that place busy (stack117 review F3).
func TestNextWithOneOfTwoTargetsBusyWalksOnce(t *testing.T) {
	l := refill(1<<1 | 1<<2)
	if !walks(l) {
		t.Fatal("next does not walk the first time")
	}
	if j, _ := l.next(1 << 2); j >= 0 {
		t.Fatalf("chunk %d starts onto a busy target", j)
	}
	if walks(l) {
		t.Fatal("next walks again with the same target busy")
	}
	l.dry = false
	if !walks(l) {
		t.Fatal("next does not walk after a retry")
	}
}
