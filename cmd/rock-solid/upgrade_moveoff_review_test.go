package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// Review leadxfer (nit): a group mid-election once the marked node no longer leads it, its
// leader unknown, is not said to have gone to node-0.
func TestReviewMovedOffNamesNoNodeZero(t *testing.T) {
	rs := []ops.GroupReplica{{ID: 1, Node: 1}, {ID: 2, Node: 2}, {ID: 3, Node: 3}}
	was := &ops.Status{Groups: []ops.GroupStatus{{Group: 12, Replicas: rs, Leader: 2}}}
	var out bytes.Buffer
	at := time.Unix(0, 0)
	w := &walk{out: &out, now: func() time.Time { return at }, sleep: func(d time.Duration) { at = at.Add(d) }, poll: time.Second,
		read: func() (*ops.Status, map[uint32]uint64) {
			return &ops.Status{Groups: []ops.GroupStatus{{Group: 12, Replicas: rs, Leader: 0}}}, nil
		}}
	w.movedOff(was, 2, at.Add(moveOffWait))
	if strings.Contains(out.String(), "node-0") {
		t.Fatalf("said %q", out.String())
	}
}
