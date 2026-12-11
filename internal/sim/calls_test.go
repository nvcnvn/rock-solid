package sim

import (
	"strings"
	"testing"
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
