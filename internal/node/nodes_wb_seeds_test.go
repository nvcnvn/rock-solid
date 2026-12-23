package node

import (
	"testing"
)

// Seed 28 crashes a store whose cleaner had freed a segment holding blocks a gated write overwrote after the replay
// floor: replay held the write again, the rebuilt index mapped the blocks into the segment, reused for metadata,
// and the decision's mapping of the write panicked on the usage table.
func TestTheWriteBackRunSurvivesSeed28sReplayHeldOverwrite(t *testing.T) {
	if _, err := newWbRun(t, 28).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 151 crashes a storage node that then leads its PGs again, and a read of a chunk written
// while it was down reached it before recovery copied the chunk: it answered from its own missing
// list, and the mount failed the read EIO though the other member held the chunk.
func TestTheWriteBackRunSurvivesSeed151sReadAtARejoinedPrimary(t *testing.T) {
	if _, err := newWbRun(t, 151).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 37, with clocks slewed: the run's shard map drops the first data group before its leader
// reached the replica placed on node 4's disk 2, whose rounds held only its boot state; no
// checkpoint wrote that again, so it held the disk's replay floor at 0, nothing was cleanable, and
// the store stopped for no free segment with its PGs below min_live.
func TestTheWriteBackRunSurvivesSeed37sReplicaItsLeaderNeverReached(t *testing.T) {
	if _, err := newWbRun(t, 37).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 17: a fence takes session 2 while a WRITE's flush waits refused for want of pool; the take
// fails the flush, the WRITE sends its own chunk write, held as the lease lapsed, and the take then
// dropped it with the held writes it had failed, so the WRITE waited for ever.
func TestTheWriteBackRunSurvivesSeed17sWriteSentWhileATakeFailsItsFlush(t *testing.T) {
	if _, err := newWbRun(t, 17).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 237: a restarted primary lacking chunks held each resend of a client's 4 MiB writes as a
// further copy, until its buffer pool was full and the recovery its holds waited on could not
// receive the chunk, so the writes waited for ever.
func TestTheWriteBackRunSurvivesSeed237sResentWritesHeldAtARecoveringPrimary(t *testing.T) {
	if _, err := newWbRun(t, 237).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 3454, on amd64: node 6's disk, slowed 99 times, holds a member write of PG 1.3 behind the
// chunks PG 1.2's recovery copies onto it, one 14-block record a 99 ms flush.
func TestTheWriteBackRunSurvivesSeed3454sWriteBehindRecoveryOnASlowDisk(t *testing.T) {
	if _, err := newWbRun(t, 3454).run(); err != nil {
		t.Fatal(err)
	}
}
