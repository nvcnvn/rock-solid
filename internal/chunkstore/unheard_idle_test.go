package chunkstore

import "testing"

// A mount with nothing else to do has one write refused as untaken until its pauses are at their longest, 3.2 s, which is
// past the 2 s timer of its last send. The write goes again by its timer, with its request ID kept or given up, and lands once the pool has room.
func TestAWaitingWriteOfAnIdleMountGoesAgain(t *testing.T) {
	t.Parallel()
	for _, plant := range []clientPlants{{}, {renewAtOnce: true}} {
		idleWaits(t, plant)
	}
}

func idleWaits(t *testing.T, plant clientPlants) {
	c := newRCluster(t, rtable(4, 2))
	m := newMountClient(c, 1, plant)
	c.unheardFull(true)
	m.write(chunkIn(pg0, 4, 0))
	c.runFor(20 * sec)
	c.unheardFull(false)
	c.runFor(ClientRetryMax + sec)
	if st, ended := m.ends[1]; !ended || st != StatusOK {
		t.Errorf("%+v: %d ms after the pool has room the write ended %v, %v", plant, (ClientRetryMax+sec)/1000, ended, st)
	}
}
