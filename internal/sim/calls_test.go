package sim

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func TestOpenCallsAnsweredAfterQuiet(t *testing.T) {
	var c Calls
	c.Open(1, "write", 10)
	c.Open(2, "read", 20)
	c.Open(2, "read", 25)
	c.Open(3, "write", 40)
	c.Answer(1)
	c.Answer(1)
	if err := c.Unanswered(30); err == nil || !strings.Contains(err.Error(), "1 calls") || !strings.Contains(err.Error(), "read 2 sent at 20") {
		t.Fatalf("read 2 open since 20, faults stopped at 30: %v", err)
	}
	c.Forget(2)
	if err := c.Unanswered(30); err != nil {
		t.Fatalf("write 3, sent at 40 in the quiet period, is not yet owed an answer: %v", err)
	}
	if err := c.Unanswered(40); err == nil {
		t.Fatal("write 3 sent at 40 when faults stopped at 40 is owed an answer")
	}
	c.Answer(3)
	if c.Len() != 0 || c.Unanswered(100) != nil {
		t.Fatalf("every call answered or forgotten, %d open", c.Len())
	}
	d := Calls{Drop: 2}
	d.Open(1, "write", 1)
	d.Open(2, "write", 1)
	d.Answer(1)
	d.Answer(2)
	if d.Unanswered(1) == nil {
		t.Fatal("the planted second answer was taken")
	}
}

// A check with no call to judge fails its run: none sent by the cut-off, or every one forgotten.
func TestACheckThatJudgesNoCallFails(t *testing.T) {
	var c Calls
	judgesNone := func(cutoff core.Tick, why string) {
		t.Helper()
		if err := c.Unanswered(cutoff); err == nil || !strings.Contains(err.Error(), "no call") {
			t.Fatalf("%s: %v", why, err)
		}
	}
	judgesNone(100, "no call sent")
	c.Open(1, "write", 40)
	c.Answer(1)
	judgesNone(30, "the one call sent after the cut-off")
	if err := c.Unanswered(40); err != nil {
		t.Fatal(err)
	}
	c.Open(2, "write", 50)
	c.ForgetAll()
	judgesNone(100, "the run ended on its client's crash")
}
