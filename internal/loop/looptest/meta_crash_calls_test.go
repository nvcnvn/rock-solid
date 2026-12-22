package looptest

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// serves sends each group a Txn once the run's last crash is over and its replicas lead, and
// reports those its voter never answers.
func (c *metaCrash) serves() error {
	first := c.nm.next + 1
	for _, g := range c.hosted() {
		c.post(g, 1, 100)
	}
	c.propose(1, 100)
	c.nm.settle()
	at := c.nm.l.Context().Now
	for tok := first; tok <= c.nm.next; tok++ {
		c.calls.Open(tok, "Txn", at)
		if _, ok := c.nm.answers[tok]; ok {
			c.calls.Answer(tok)
		}
	}
	return c.calls.Unanswered(at)
}

// A Txn whose answer is lost fails the run of replicas on a device.
func TestADroppedAnswerFailsTheMetaCrashRun(t *testing.T) {
	c := newMetaCrashRun(t, 0, 40)
	c.calls = sim.Calls{Drop: 1}
	if err := c.serves(); err == nil || !strings.Contains(err.Error(), "still unanswered") {
		t.Fatalf("a Txn without its answer passes the run: %v", err)
	}
}
