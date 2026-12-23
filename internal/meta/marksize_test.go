package meta

import (
	"encoding/binary"
	"testing"
)

// What a year of a pod restarted each hour leaves in the slots it changes: per slot and session the last
// request's record and its mark, which nothing removes, and which every scan of the state reads, as the
// hourly replica comparison and an export do. It logs the bytes with and without marks and fails only when
// the marks cost more than the records already left.
func TestWhatAYearOfHourlySessionsLeaves(t *testing.T) {
	const sessions, slots = 24 * 365, 10
	size := map[bool][2]int{}
	for _, noMark := range []bool{true, false} {
		s := newTestState(t)
		s.plant.noMark = noMark
		for sess := range uint64(sessions) {
			for slot := range uint64(slots) {
				for id := uint64(2); id <= 4; id += 2 {
					k, err := AppendKey(nil, &Key{Space: SpaceFS, Volume: 1, Inode: (slot + 1) << SeqBits, Tag: SlotReplay, Session: sess + 1, Mount: 1, ID: id})
					if err != nil {
						t.Fatal(err)
					}
					run(t, s, Txn{Ops: []Op{Update(binary.BigEndian.AppendUint64([]byte("n"), slot), 0, Add, 1)}, Replay: k, Oldest: id})
				}
			}
		}
		keys, bytes := 0, 0
		for from := []byte(nil); ; {
			var r ScanResult
			if err := s.Scan(from, nil, 1000, &r); err != nil {
				t.Fatal(err)
			}
			if len(r.KVs) == 0 {
				break
			}
			for _, kv := range r.KVs {
				keys, bytes = keys+1, bytes+len(kv.Key)+len(kv.Value)
			}
			from = append(append([]byte(nil), r.KVs[len(r.KVs)-1].Key...), 0)
		}
		size[noMark] = [2]int{keys, bytes}
		t.Logf("marks %v: %d keys, %d bytes, %d a session and slot", !noMark, keys, bytes, bytes/sessions/slots)
	}
	if with, without := size[false][1], size[true][1]; with > 3*without {
		t.Fatalf("%d bytes with marks, %d without", with, without)
	}
}
