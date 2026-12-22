package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An export over TCP of a control plane and one storage node holding a volume with a directory and
// a file: it names both groups, verifies, and holds the file's keys; an entry planted to a missing
// inode makes the next export fail verification, exit 4 and name it, the control plane records it
// failed after the verified one, and retention keeps the verified export before it.
func TestMetaExportVerifiesAndKeepsTheVerifiedOne(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	base := freeBase(t, 3)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "meta-dev")
	device(t, dev, false)
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", base, ctlGroup, base+1, dev), &out)
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; the node said:\n%s", out.String())
	}
	if code, said := admin(pc, "pool", "1", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if code, said := volume(base, base+1, "-pool", "1", "-size", "1073741824"); code != 0 {
		t.Fatalf("the create exited %d: %s", code, said)
	}
	to := filepath.Join(dir, "exports")
	if err := os.Mkdir(to, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseMeta([]string{"meta", "export", "-to", to, "-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup),
		"-peers", fmt.Sprintf("2=127.0.0.1:%d", base+1), "-daily", "1", "-weekly", "0"})
	if err != nil {
		t.Fatal(err)
	}
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		t.Fatal(err)
	}
	send := func(t1 meta.Txn) {
		t.Helper()
		if r, err := sendTxn(cfg.Peers, &m, &m.Plans[1], &t1, time.Now().Add(30*time.Second)); err != nil || r.FailedCheck != -1 {
			t.Fatalf("%+v: %+v, %v", t1, r, err)
		}
	}
	f := meta.FS{Volume: 1}
	sub, file := uint64(1)<<meta.SeqBits|1, uint64(1)<<meta.SeqBits|2
	if err := f.Mkdir(meta.RootInode, 0, []byte("d"), sub, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2}, true, 1); err != nil {
		t.Fatal(err)
	}
	send(f.Txn)
	if err := f.Create(sub, meta.RootInode, []byte("f"), file, &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1); err != nil {
		t.Fatal(err)
	}
	send(f.Txn)

	day := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	var said bytes.Buffer
	if ok, err := exportMeta(cfg, day, &said); err != nil || !ok {
		t.Fatalf("export: verified %v, %v:\n%s", ok, err, said.String())
	}
	t.Logf("the first export said:\n%s", said.String())
	for _, want := range []string{fmt.Sprintf("group %d (control plane): ", ctlGroup), fmt.Sprintf("group %d: ", m.Plans[1].ID), "export 20261201T030000Z.rsx: ", " of 2 groups, verified"} {
		if !strings.Contains(said.String(), want) {
			t.Fatalf("the export said %q, without %q", said.String(), want)
		}
	}
	var fileKeys int
	if err := readExport(filepath.Join(to, "20261201T030000Z.rsx"), func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) == nil && k.Space == meta.SpaceFS && k.Inode == file {
				fileKeys++
			}
		}
		return nil
	}); err != nil || fileKeys != 2 {
		t.Fatalf("the export holds %d keys of the file, want its attributes and birth time: %v", fileKeys, err)
	}

	ghost, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: 1, Inode: sub, Tag: meta.InodeEntry, Name: []byte("ghost")})
	if err != nil {
		t.Fatal(err)
	}
	send(meta.Txn{Ops: []meta.Op{meta.Put(ghost, meta.AppendEntry(nil, 1<<meta.SeqBits|9, meta.ModeFile))}})
	said.Reset()
	if ok, err := exportMeta(cfg, day.Add(24*time.Hour), &said); err != nil || ok {
		t.Fatalf("export of planted metadata: verified %v, %v:\n%s", ok, err, said.String())
	}
	t.Logf("the export of planted metadata said:\n%s", said.String())
	if !strings.Contains(said.String(), "failed verification") || !strings.Contains(said.String(), "fs/1/1:9 is named by 1 entries and does not exist") {
		t.Fatalf("the export said:\n%s", said.String())
	}
	want := meta.ExportRecord{At: uint64(day.Add(24 * time.Hour).Unix()), LastVerified: uint64(day.Unix()), Every: 86400}
	if got := onLeader(t, pc, func(_ *core.Context, c *meta.Control) meta.ExportRecord { return c.Export() }); got != want {
		t.Fatalf("the control plane records %+v, want %+v", got, want)
	}
	for _, name := range []string{"20261201T030000Z.rsx", "20261201T030000Z.rsx.verified", "20261202T030000Z.rsx", "20261202T030000Z.rsx.failed"} {
		if _, err := os.Stat(filepath.Join(to, name)); err != nil {
			t.Fatalf("retention left no %s: %v\nthe export said:\n%s", name, err, said.String())
		}
	}
}
