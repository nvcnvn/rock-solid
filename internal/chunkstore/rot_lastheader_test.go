package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Writes of 24 chunks, sent together over older ones while disk 3 is slow, are acknowledged on disks 1, 2 and 3, and nothing is logged after them, so
// disk 3's newest record holds several of them and its header is longer than a sector. One byte of that header past its first
// sector rots. All three disks restart, and the next interval decides. Disks 1 and 2 hold every write whole.
func TestARottenByteLateInTheNewestHeaderDropsNoAcknowledgedWrite(t *testing.T) {
	c := newRCluster(t, rtable(1, 2))
	var ids []core.RequestID
	for i := range uint32(24) {
		lostDroppedWrite(c, chunkIn(pg0, 1, i), 0, 5)
	}
	c.s.Node(2).Disk(0).Hang(true)
	for i := range uint32(24) {
		ids = append(ids, c.write(pg0, chunkIn(pg0, 1, i), 0, bytes.Repeat([]byte{8}, core.BlockSize)))
	}
	c.runFor(RetryAfter / 4)
	c.s.Node(2).Disk(0).Hang(false)
	for _, id := range ids {
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("a write answered %+v", rp)
		}
	}
	c.settle()
	var newest []uint32
	var header core.LBA
	for i := range uint32(24) {
		e, _ := c.reps[2].Store().Index().Lookup(testPool, chunkIn(pg0, 1, i), 0)
		if e.Header > header {
			header, newest = e.Header, nil
		}
		if e.Header == header {
			newest = append(newest, i)
		}
	}
	if len(newest) < 8 {
		t.Fatalf("disk 3's newest record holds %d of the writes; want a header past one sector", len(newest))
	}
	c.s.Node(2).Disk(0).FlipBit(header, 700, 0x10)
	for d := range uint32(3) {
		c.s.Crash(d, func(int, int, core.LBA) bool { return true })
		c.s.Restart(d)
	}
	lostDroppedInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	var old []uint32
	for i := range uint32(24) {
		if st, b := readBlock(c, chunkIn(pg0, 1, i)); st != StatusOK || b[0] != 8 {
			old = append(old, i)
		}
	}
	if len(old) > 0 {
		t.Errorf("%d of 24 acknowledged writes are gone, those of disk 3's newest record: %v; disk 3 answers lost %v, in doubt %d", len(old), slices.Equal(old, newest), c.reps[2].Store().LostLSN() != 0, len(c.reps[2].Store().doubt))
	}
}
