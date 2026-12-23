package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Through the kernel, a file grown, a file made and a volume made after an export, which is then
// restored. meta free-lost, given the list the restore printed, frees nothing on a no; on a yes the
// made file's chunks and the made volume go, and every restored file reads as it did, the grown one's
// later chunk left on the disk. Once that file is deleted, the same list frees the chunk too.
func TestWhatARestoreLostIsFreedOnceTheOperatorSaysSo(t *testing.T) {
	r := newRestoreRun(t)
	files := filesOf(map[string]int{"grown": 5000, "d/kept": 2 * core.ChunkSize})
	r.write(files)
	path := r.export()
	r.write(map[string][]byte{"grown": append(files["grown"][:5000:5000], make([]byte, core.ChunkSize)...)})
	r.write(filesOf(map[string]int{"d/new": core.ChunkSize + 1}))
	if code, said := volume(r.base, r.base+1, "-pool", "1", "-size", "1073741824"); code != 0 || !strings.Contains(said, "volume 2") {
		t.Fatalf("the create exited %d: %s", code, said)
	}
	inode := func(name string) uint64 {
		t.Helper()
		st, err := os.Stat(filepath.Join(r.mnt, name))
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t).Ino
	}
	made, grown := inode("d/new"), inode("grown")

	cfg := r.cfg
	cfg.Lists = []string{filepath.Join(r.dir, "list")}
	list := r.restore(path)
	_, line, _ := strings.Cut(list, "unnamed chunk: ")
	var log uint64
	if _, err := fmt.Sscanf(line, "log %v", &log); err != nil {
		t.Fatalf("no chunk of the list names its disk's log: %v:\n%s", err, list)
	}
	save := func(log uint64) {
		t.Helper()
		if err := os.WriteFile(cfg.Lists[0], []byte(list+"  "+fmt.Sprintf(unnamedLine, log, 1, 2, 1, 0)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	save(log + 1)
	var refused strings.Builder
	if err := freeLost(cfg, strings.NewReader("y\n"), &refused); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("log %#x", log+1)) || refused.Len() > 0 {
		t.Fatalf("a list with a disk the cluster does not have: %v; it said:\n%s", err, refused.String())
	}
	save(log)
	free := func(answer string) string {
		t.Helper()
		var said strings.Builder
		if err := freeLost(cfg, strings.NewReader(answer+"\n"), &said); err != nil && (answer == "y" || !errors.Is(err, errNotRun)) {
			t.Fatalf("free-lost: %v; it said:\n%s", err, said.String())
		}
		return said.String()
	}
	held := func(k meta.Key) bool {
		t.Helper()
		var m meta.Membership
		if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
			t.Fatal(err)
		}
		key, err := meta.AppendKey(nil, &k)
		if err != nil {
			t.Fatal(err)
		}
		kvs, err := scanVolumes(cfg.Peers, &m, key, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return len(kvs) > 0
	}
	purging := func(ino uint64) bool {
		return held(meta.Key{Space: meta.SpaceFS, Volume: 1, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	}
	second := meta.Key{Space: meta.SpaceVolume, Volume: 2, Tag: meta.VolumeRecord}

	for _, answer := range []string{"n", "y"} {
		said := free(answer)
		for _, want := range []string{"volume 1: 1 lost files to free, 1 files it has and keeps\n", "volume 2: lost whole", "of 1 files and 1 volumes for good"} {
			if !strings.Contains(said, want) {
				t.Fatalf("free-lost did not say %q:\n%s", want, said)
			}
		}
		if answer == "n" && (purging(made) || held(second)) {
			t.Fatal("free-lost freed something on a no")
		}
	}
	if !within(time.Minute, func() bool { return !purging(made) && !held(second) }) {
		t.Fatal("the lost file and volume were not freed in a minute")
	}
	r.mountClient()
	r.expect(files)
	unnamed := func() string {
		t.Helper()
		r.stop()
		var said strings.Builder
		if err := listDisks(path, []string{r.dev}, &said); err != nil {
			t.Fatal(err)
		}
		return said.String()
	}
	if err := os.Remove(filepath.Join(r.mnt, "grown")); err != nil {
		t.Fatal(err)
	}
	if !within(time.Minute, func() bool { return strings.Contains(free("n"), "volume 1: 2 lost files to free, 0 files it has") }) {
		t.Fatal("the deleted file never counted as lost")
	}
	if !within(time.Minute, func() bool { return !purging(grown) }) {
		t.Fatal("the deleted file's own purge did not end in a minute")
	}
	free("y")
	if !within(time.Minute, func() bool { return !purging(made) && !purging(grown) }) {
		t.Fatal("the files were not freed in a minute")
	}
	if said := unnamed(); !strings.Contains(said, ", 0 of them named by no inode of the export") {
		t.Fatalf("chunks are left:\n%s", said)
	}
}
