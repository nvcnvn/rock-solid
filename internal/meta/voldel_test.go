package meta

import (
	"testing"
)

// A volume's deletion sets its record deleting and removes its fs/ range in one Txn, leaving
// other volumes' keys; built on a stale record it fails its check, answering the record, and
// resent on the deleting one it passes again. DropVolume takes only a deleting record, and once
// it removed it a deletion's check answers the volume absent.
func TestADeletedVolumesKeysGoWithItsRecordDeleting(t *testing.T) {
	h := &fsT{t: t, s: newTestState(t)}
	rec := Volume{Pool: 3, Size: 1 << 30, CaseIndex: true}
	for v := uint32(1); v <= 3; v++ {
		h.f = FS{Volume: v, Req: &Request{ID: uint64(v)}}
		h.ok(h.f.CreateVolume(&rec, nil, 0, &rootDir))
		h.f.Req = &Request{ID: 10 + uint64(v)}
		h.create(RootInode, "f", ino(0, 2), plain)
	}
	h.f = FS{Volume: 2}
	h.ok(h.f.DeleteVolume(&rec))
	deleting := rec
	deleting.Deleting = true
	r := h.do(h.f.ReadVolume())
	if got, err := DecodeVolume(r.Actual); err != nil || got != deleting {
		t.Fatalf("volume 2 reads %+v (%v), want %+v", got, err, deleting)
	}
	var sr ScanResult
	for v := uint32(1); v <= 3; v++ {
		k := mustKey(&Key{Space: SpaceFS, Volume: v, Inode: RootInode, Tag: InodeAttr})
		if err := h.s.Scan(k[:5], PrefixEnd(k[:5]), 100, &sr); err != nil {
			t.Fatal(err)
		}
		if n := len(sr.KVs); (n == 0) != (v == 2) {
			t.Fatalf("volume %d keeps %d fs/ keys after volume 2's deletion", v, n)
		}
	}
	r = h.do(h.f.DeleteVolume(&rec))
	if got, _ := DecodeVolume(r.Actual); r.FailedCheck != 0 || got != deleting {
		t.Fatalf("a deletion built on the live record got %+v", r)
	}
	h.ok(h.f.DeleteVolume(&deleting))
	if err := h.f.DropVolume(&rec); err != ErrBadKey {
		t.Fatalf("dropping a record not deleting: %v", err)
	}
	h.ok(h.f.DropVolume(&deleting))
	if r := h.do(h.f.DeleteVolume(&deleting)); r.FailedCheck != 0 || r.Actual != nil {
		t.Fatalf("a deletion after the drop got %+v, want the record absent", r)
	}
}
