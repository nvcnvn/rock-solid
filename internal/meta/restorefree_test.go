package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// What a restore lost is freed, and only that: a file the volume has, a file whose purge is pending
// and a volume with a record each fail the Txn, which changes nothing.
func TestOnlyWhatTheMetadataDoesNotHoldIsFreedAsLost(t *testing.T) {
	const lost, kept = 7, 8
	p := Purge{End: 3}
	s := newTestState(t)
	attr, _ := AppendKey(nil, &Key{Space: SpaceFS, Volume: 1, Inode: kept, Tag: InodeAttr})
	record, _ := AppendKey(nil, &Key{Space: SpaceVolume, Volume: 1, Tag: VolumeRecord})
	must(s.tree.Put(attr, AppendAttr(nil, &Attr{Mode: ModeFile, Size: 5, AllocEnd: 1})))
	must(s.tree.Put(record, AppendVolume(nil, &Volume{Pool: 1, Size: 9})))
	entry := func(inode uint64) (Purge, bool) {
		v, ok := s.tree.Get(purgeKey(nil, 1, inode))
		if !ok {
			return Purge{}, false
		}
		got, err := DecodePurge(v)
		must(err)
		return got, true
	}
	file := func(inode uint64, p Purge) Txn {
		ops := FreeLostFile(1, inode, p)
		return Txn{Ops: ops[:]}
	}
	volume := func(id uint32) Txn {
		ops := FreeLostVolume(id, 4)
		return Txn{Ops: ops[:]}
	}
	for _, c := range []struct {
		what string
		txn  Txn
		fail int
	}{
		{"a file the volume has", file(kept, p), 0},
		{"a lost file", file(lost, p), -1},
		{"a lost file whose purge is pending", file(lost, Purge{End: 9}), 1},
		{"a volume the cluster has", volume(1), 0},
		{"a lost volume", volume(2), -1},
		{"a lost volume being freed", volume(2), 0},
	} {
		if r := run(t, s, c.txn); r.FailedCheck != c.fail {
			t.Errorf("%s: check %d failed, want %d", c.what, r.FailedCheck, c.fail)
		}
	}
	if got, ok := entry(lost); !ok || got != p {
		t.Errorf("the lost file's purge entry is %+v, %v, want %+v", got, ok, p)
	}
	if got, ok := entry(kept); ok {
		t.Errorf("the kept file has purge entry %+v", got)
	}
	if v, _ := s.tree.Get(record); !slices.Equal(v, AppendVolume(nil, &Volume{Pool: 1, Size: 9})) {
		t.Errorf("the kept volume's record is %x", v)
	}
	second, _ := AppendKey(nil, &Key{Space: SpaceVolume, Volume: 2, Tag: VolumeRecord})
	v, _ := s.tree.Get(second)
	if r, err := DecodeVolume(v); err != nil || r != (Volume{Pool: core.PoolID(4), Deleting: true}) {
		t.Errorf("the lost volume's record is %+v, %v", r, err)
	}
}
