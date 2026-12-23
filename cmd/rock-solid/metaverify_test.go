package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

func exportOf(t *testing.T, keys ...[]byte) string {
	var kvs []meta.KV
	attr := meta.AppendAttr(nil, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})
	for _, k := range keys {
		v := []byte(nil)
		if k[len(k)-1] == meta.InodeAttr && len(k) == 14 {
			v = attr
		}
		kvs = append(kvs, meta.KV{Key: k, Value: v})
	}
	return exportPairs(t, kvs)
}

// exportPairs is an export file of one group that holds kvs.
func exportPairs(t *testing.T, kvs []meta.KV) string {
	t.Helper()
	slices.SortFunc(kvs, func(a, b meta.KV) int { return bytes.Compare(a.Key, b.Key) })
	f := []byte(meta.ExportMagic)
	var err error
	for _, b := range []meta.ExportBlock{{Kind: meta.ExportGroup, Group: 1, Index: 1}, {Kind: meta.ExportKVs, KVs: kvs}, {Kind: meta.ExportGroupEnd, Count: uint64(len(kvs))}, {Kind: meta.ExportEnd, Count: 1, At: 1}} {
		if f, err = meta.AppendExportBlock(f, &b); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(t.TempDir(), "x.rsx")
	if err := os.WriteFile(p, f, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// An export holding a later build's lock mode and tag verifies.
func TestVerifyExportSkipsLaterBuildsKeys(t *testing.T) {
	root, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: 5, Inode: meta.RootInode, Tag: meta.InodeAttr})
	lock, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: 5, Inode: meta.RootInode, Tag: meta.InodeLock, Mode: meta.LockExclusive, Session: 7})
	lock[len(lock)-9] = meta.LockFloorMode + 1
	tag := slices.Clone(root)
	tag[len(tag)-1] = meta.InodeParent + 1
	keys, _, findings, err := verifyExport(exportOf(t, root, lock, tag))
	if err != nil || len(findings) != 0 || keys != 3 {
		t.Fatalf("keys %d findings %q err %v", keys, findings, err)
	}
	bad := append(slices.Clone(root), 1)
	_, _, findings, err = verifyExport(exportOf(t, root, bad))
	if err != nil || len(findings) != 1 {
		t.Fatalf("an attribute key that does not decode: findings %q err %v", findings, err)
	}
}
