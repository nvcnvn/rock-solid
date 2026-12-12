package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// slowRound runs one round that takes 3 s on the disk, ending at the harness's clock.
func slowRound(h *harness, chunk uint32) {
	h.submit(disklog.Hot, h.write(chunk, 1, 1))
	h.ctx.Now += 3_000_000
	if took := h.log.SlowestRound(h.ctx.Now, h.ctx.Stood); took < 3_000_000 {
		h.t.Fatalf("a round in flight 3 s reads %d", took)
	}
	for len(h.pending) > 0 {
		h.step(0)
	}
}

// A slow round counts for at least a window and less than two: read at each window's edge.
func TestSlowestRoundKeepsASlowRoundForItsWindow(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	slowRound(h, 0)
	if took := h.log.SlowestRound(h.ctx.Now+2*disklog.RoundWindow, 0); took != 0 {
		t.Fatalf("two windows after a slow round, with no read between, reads %d", took)
	}
	h.ctx.Now += 2 * disklog.RoundWindow
	at := h.ctx.Now
	slowRound(h, 1)
	for _, c := range []struct {
		after core.Tick
		slow  bool
	}{{disklog.RoundWindow, true}, {2*disklog.RoundWindow - 1, true}, {2 * disklog.RoundWindow, false}} {
		if took := h.log.SlowestRound(at+c.after, 0); (took >= 3_000_000) != c.slow {
			t.Fatalf("%d us after a window began with a 3 s round, reads %d", c.after, took)
		}
	}
	h.close()
}

// A loop stopped while a round was in flight (SIGSTOP, a suspend, a starved process) sees its
// completion late; the stop is the loop's, not the disk's, as chunkstore's Oldest caps by ctx.Stood.
func TestSlowestRoundLeavesOutALoopStop(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.submit(disklog.Hot, h.write(0, 1, 1))
	h.ctx.Now += 3_000_000
	h.ctx.Stood = h.ctx.Now
	if took := h.log.SlowestRound(h.ctx.Now, h.ctx.Stood); took >= 1_000_000 {
		t.Fatalf("a round in flight across a 3 s stop of its loop reads %d us", took)
	}
	for len(h.pending) > 0 {
		h.step(0)
	}
	if took := h.log.SlowestRound(h.ctx.Now, h.ctx.Stood); took >= 1_000_000 {
		t.Fatalf("a round the disk completed while its loop stood still 3 s reads %d us", took)
	}
	h.close()
}
