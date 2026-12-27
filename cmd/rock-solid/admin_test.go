package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func TestACommandThatClearsAsTheClusterStartsReadsAsWaiting(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"no leader known", fmt.Errorf("no answer from the control-plane leader within 20s: %w", notLeader(1, core.NodeID{}, false)),
			"rock-solid: waiting: no answer from the control-plane leader within 20s: voter 1 is not the leader and knows none; the cluster is still starting, so run the command again in a few seconds\n"},
		{"no disk joined", refusal("chunkstore: too few failure domains for the pool's width: no disk has joined yet"),
			"rock-solid: waiting: refused: chunkstore: too few failure domains for the pool's width: no disk has joined yet; the cluster is still starting, so run the command again in a few seconds\n"},
		{"a size not reported yet", refusal("disk 3: meta: the leader has not heard every up disk's size since it took over: disk 1 has not reported its size"),
			"rock-solid: waiting: refused: disk 3: meta: the leader has not heard every up disk's size since it took over: disk 1 has not reported its size; the cluster is still starting, so run the command again in a few seconds\n"},
		{"drives yet to join", refusal("pool 1: " + meta.ErrDrivesPending.Error() + ": 3 drives of node 2 under format; run the command again once they have joined, or give -pg-count"),
			"rock-solid: waiting: refused: pool 1: " + meta.ErrDrivesPending.Error() + ": 3 drives of node 2 under format; run the command again once they have joined, or give -pg-count\n"},
		{"a node yet to report", refusal("pool 1: " + meta.ErrNodesUnheard.Error() + ": the leader waits up to 5 s to hear from node 2, which may have new drives; run the command again, or give -pg-count"),
			"rock-solid: waiting: refused: pool 1: " + meta.ErrNodesUnheard.Error() + ": the leader waits up to 5 s to hear from node 2, which may have new drives; run the command again, or give -pg-count\n"},
		{"another leader", fmt.Errorf("no answer from the control-plane leader within 20s: %w", notLeader(1, core.NodeID{Node: 2}, true)),
			"rock-solid: no answer from the control-plane leader within 20s: voter 1 is not the leader, node 2 is\n"},
		{"a real refusal", refusal("disk 3 is up"), "rock-solid: refused: disk 3 is up\n"},
		{"a fenced voter", fmt.Errorf("no answer from the control-plane leader within 20s: voter 1: %w", refusal(meta.ErrVoterFenced.Error())),
			"rock-solid: no answer from the control-plane leader within 20s: voter 1: refused: " + meta.ErrVoterFenced.Error() + "\n"},
	} {
		var out bytes.Buffer
		printFailure(&out, c.err)
		if out.String() != c.want {
			t.Errorf("%s: printed %q, want %q", c.name, out.String(), c.want)
		}
	}
}
