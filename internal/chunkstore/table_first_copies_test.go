package chunkstore

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// As TestAWriteEveryMemberLoggedIsAnsweredOnceTheTableRecordsALaterInterval, but W never reached disk 3: planted, it is answered as interval 4
// activates, and the check must see that it is on disk 1 alone though it remembers interval 2.
func TestALoneWriteAnsweredOnceItsIntervalLeftTheTableIsCaught(t *testing.T) {
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.planted = true
	plantAll(c.rcluster, func(p *replicaPlants) { p.ackOnLoneCopy = true })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	c.s.Partition(0, 2, false)
	w := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{2}, core.BlockSize))
	c.runFor(RetryAfter / 4)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("answered already")
	}
	c.unsent(KindPersistAck, 2, 1)
	c.idles(3, upAs(1), upAs(2), downAs(3))
	c.s.Heal(0, 2)
	heldReplyInterval(c.rcluster, 4, upAs(1), downAs(2), upAs(3))
	st := c.reply(w).Status
	t.Logf("W answered %v, check: %v", st, x.errs[invAckCopies] != nil)
	if st != StatusOK {
		t.Fatal(errors.New("the plant answered nothing"))
	}
	if x.errs[invAckCopies] == nil {
		t.Error("a write on disk 1 alone passes the check")
	}
}

// As TestAWriteEveryMemberLoggedIsAnsweredOnceTheTableRecordsALaterInterval, with no record that disk 3 acknowledged W: interval 2, remembered, excuses nothing, and disk 3, which lists the chunk, is no copy.
func TestARememberedIntervalExcusesOnlyWhatEveryMemberAcknowledged(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.planted = true
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	write := func(fill byte) core.RequestID {
		id := c.write(pg0, c.ch, 0, bytes.Repeat([]byte{fill}, core.BlockSize))
		c.runFor(RetryAfter / 4)
		return id
	}
	var first, said uint64
	c.drop = func(n int, a *core.Action) bool {
		var rp Response
		if n != 2 || a.Kind != core.ActNetSend || a.Peer.Node != 0 || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindAck || DecodeResponse(a.Msg.Inline(), 0, &rp) != nil {
			return false
		}
		if first == 0 {
			first = rp.Version
		}
		said = max(said, rp.Version)
		return rp.Version == first
	}
	ones, w := write(1), write(2)
	c.s.Partition(0, 2, false)
	threes := write(3)
	_, answered := c.cl.replies[w]
	if said != first+1 || answered {
		t.Fatalf("disk 3 acknowledged up to %#x after %#x, W answered %v", said, first, answered)
	}
	c.unsent(KindPersistAck, 2, 1)
	c.idles(3, upAs(1), upAs(2), downAs(3))
	c.s.Heal(0, 2)
	clear(x.held)
	heldReplyInterval(c.rcluster, 4, upAs(1), downAs(2), upAs(3))
	if got := [3]Status{c.reply(ones).Status, c.reply(w).Status, c.reply(threes).Status}; got != [3]Status{StatusRefused, StatusOK, StatusRefused} {
		t.Fatalf("1s, W and 3s are answered %v", got)
	}
	if x.errs[invAckCopies] == nil {
		t.Error("passes the check")
	}
}
