package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A node hears the control plane each second, sends a punch and then stands still or is cut off. The first answer it reads
// afterwards may have waited for it since before; only the second gives the punch up, as a restored volume may lose the
// chunks of the punches sent in its place.
func TestAPunchIsGivenUpOnTheSecondAnswerAfterANodeStoodStill(t *testing.T) {
	var c contact
	for s := range core.Tick(11) {
		c.heard(s * Interval)
	}
	before, sent, back := 8*Interval, 10*Interval+Interval/2, 60*Interval
	if c.settled(sent) <= before {
		t.Errorf("in touch, a punch sent at %d is not given up at %d", before, sent)
	}
	if at := c.settled(back); at > before {
		t.Errorf("before any answer the punches sent before %d are given up", at)
	}
	c.heard(back)
	if at := c.settled(back); at > before {
		t.Errorf("on the first answer the punches sent before %d are given up", at)
	}
	c.heard(back + Interval)
	if at := c.settled(back + Interval); at <= sent {
		t.Errorf("on the second answer only punches sent before %d are given up", at)
	}
}

// Both answers read as the node is back may have waited for it: they come one behind the other, not a heartbeat apart.
func TestTwoAnswersThatWaitedForANodeGiveNoPunchUp(t *testing.T) {
	var c contact
	c.heard(10 * Interval)
	sent, back := 10*Interval+Interval/2, 60*Interval
	c.heard(back)
	c.heard(back + 20)
	if at := c.settled(back + 30); at > sent {
		t.Errorf("30 us after the node is back the punches sent before %d are given up, one of %d among them", at, sent)
	}
}
