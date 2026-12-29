package chunkstore

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// answerTimers is how many of its timers a settled store may need to answer what it holds.
const answerTimers = 1000

// answered runs the store until nothing is left to do, firing its timers while a request waits,
// and reports the requests sent since the last recovery that it never answered.
func (h *harness) answered() error {
	h.t.Helper()
	h.settle()
	for range answerTimers {
		at := h.admitAt
		if at == 0 || h.timerAt != 0 && h.timerAt < at {
			at = h.timerAt
		}
		if h.calls.Len() == 0 || at == 0 {
			break
		}
		h.advance(max(at, h.ctx.Now+1) - h.ctx.Now)
	}
	return h.calls.Unanswered(h.ctx.Now)
}

// serves writes and reads a block of each chunk once the run's crashes are over, and reports a
// request the store never answers: a write refused for space is answered.
func (h *harness) serves(chunks ...core.ChunkID) error {
	h.t.Helper()
	var reads []uint64
	for _, c := range chunks {
		h.write(c, 0, fill(core.BlockSize, 1), h.maxEpoch)
		reads = append(reads, h.read(c, 0, core.BlockSize))
	}
	err := h.answered()
	for _, id := range reads {
		if r, ok := h.replies[id]; ok && r.Buf != core.NoBuf {
			h.pool.Free(r.Buf)
		}
	}
	return err
}

// serves writes a round to each shard with room and a chunk once the run's crashes are over, and
// reports a round or chunk write the store never answers.
func (r *raftRig) serves() error {
	r.t.Helper()
	for _, k := range r.shards {
		if !r.s.RaftFull(k.owner) {
			r.write(k, 1, 1000)
		}
	}
	r.chunkWrite(chunk(1), make([]byte, core.BlockSize))
	r.settle()
	return r.calls.Unanswered(r.ctx.Now)
}

// roundCall is the call ID of shard owner's round flush, apart from the chunk writes' IDs.
func roundCall(owner uint32, flush uint64) uint64 { return uint64(owner)<<32 | flush }

// An answer lost fails each of the store's runs that check them.
func TestADroppedAnswerFailsTheStoresRuns(t *testing.T) {
	t.Parallel()
	for _, run := range []struct {
		name string
		run  func(t *testing.T) error
	}{
		{"a new store", func(t *testing.T) error {
			h := newHarness(t, testConfig())
			h.calls.Drop = 1
			return h.serves(chunkC)
		}},
		{"after a crash", func(t *testing.T) error {
			h, w := seededRecovery(t, 0, 7)
			w.run(h, 20)
			restart(h)
			h.calls = sim.Calls{Drop: 2}
			return h.serves(recoveryChunks...)
		}},
		{"raft after a crash", func(t *testing.T) error {
			r := newRaftRig(t, raftConfig(), raftGeometry, 7, 9)
			r.crash(core.NewRand(1))
			r.calls = sim.Calls{Drop: 2}
			return r.serves()
		}},
	} {
		if err := run.run(t); err == nil || !strings.Contains(err.Error(), "still unanswered") {
			t.Errorf("%s: a request without its answer passes the run: %v", run.name, err)
		}
	}
}

var _ = disklog.ModeOpen

// actions counts the store's actions of a kind since mark, reads of blocks only.
func (h *harness) actions(mark int, kind core.ActionKind) int {
	n := 0
	for _, a := range h.acts[mark:] {
		if a.Kind == kind {
			n++
		}
	}
	return n
}
