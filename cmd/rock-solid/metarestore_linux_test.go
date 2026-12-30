package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// restoreRun is a control plane and storage node 2, mounting volume 1 through the kernel, that a
// test exports and restores.
type restoreRun struct {
	t        *testing.T
	pc       *ctl
	base     int
	dir, dev string
	mnt      string
	node     *exec.Cmd
	client   *exec.Cmd
	out      *output
	cfg      metaConfig
	// next, when set, is the held node that restore lets go of instead of starting one, its output nextOut. A process started while
	// this one has files of a mount open flushes them at its exec, which can wait for that very node.
	next    *exec.Cmd
	nextOut *output
	letGo   *os.File
}

func newRestoreRun(t *testing.T) *restoreRun {
	root := os.Getenv("RS_FUSE_DIR")
	switch {
	case root == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	r := &restoreRun{t: t, dir: testDir(t), base: freeBase(t, 3), out: &output{}}
	var err error
	if r.mnt, err = os.MkdirTemp(root, "mnt"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if mounted(r.mnt) {
			_ = unix.Unmount(r.mnt, unix.MNT_DETACH)
		}
		_ = os.Remove(r.mnt)
	})
	r.pc, _ = runCtlOn(t, r.dir, r.base, true)
	r.dev = filepath.Join(r.dir, "restore-dev")
	device(t, r.dev, false)
	r.node = startNode(t, r.nodeArgs()+" -mount 1:"+r.mnt, r.out)
	if !settles(r.pc, func() bool {
		return onCtl(t, r.pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; it said:\n%s", r.out.String())
	}
	if code, said := admin(r.pc, "pool", "1", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if code, said := volume(r.base, r.base+1, "-pool", "1", "-size", "1073741824"); code != 0 {
		t.Fatalf("the create exited %d: %s", code, said)
	}
	if !within(60*time.Second, func() bool { return mounted(r.mnt) }) {
		t.Fatalf("the node never mounted %s; it said:\n%s", r.mnt, r.out.String())
	}
	if r.cfg, err = parseMeta([]string{"meta", "restore", "-to", filepath.Join(r.dir, "exports"), "-ctl", fmt.Sprintf("1=127.0.0.1:%d", r.base),
		"-group", fmt.Sprint(ctlGroup), "-peers", fmt.Sprintf("2=127.0.0.1:%d", r.base+1), "-from", "x", "-timeout", "3m"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.cfg.To, 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *restoreRun) nodeArgs() string {
	return fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", r.base, ctlGroup, r.base+1, r.dev)
}

// write writes each file, its directory made first, and fsyncs it.
func (r *restoreRun) write(files map[string][]byte) {
	r.t.Helper()
	for name, data := range files {
		p := filepath.Join(r.mnt, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err == nil {
			_, err = f.Write(data)
		}
		if err == nil {
			err = f.Sync()
		}
		if err == nil {
			err = f.Close()
		}
		if err != nil {
			r.t.Fatalf("write %s: %v; the node said:\n%s", name, err, r.out.String())
		}
	}
}

// export takes an export and returns its path.
func (r *restoreRun) export() string {
	r.t.Helper()
	var said bytes.Buffer
	at := time.Now().UTC()
	if ok, err := exportMeta(r.cfg, at, &said); err != nil || !ok {
		r.t.Fatalf("export: verified %v, %v:\n%s", ok, err, said.String())
	}
	return filepath.Join(r.cfg.To, at.Format(exportNameLayout)+".rsx")
}

// stop kills the node and the client, unmounts and waits until nothing holds the node's disk.
func (r *restoreRun) stop() {
	r.t.Helper()
	for _, p := range []*exec.Cmd{r.client, r.node} {
		if p != nil {
			_ = p.Process.Kill()
			_ = p.Wait()
		}
	}
	if err := unix.Unmount(r.mnt, unix.MNT_DETACH); err != nil {
		r.t.Fatal(err)
	}
	if !within(10*time.Second, func() bool {
		f, err := openExclusive(r.dev)
		if err == nil {
			_ = f.Close()
		}
		return err == nil
	}) {
		r.t.Fatal("the killed node's disk stayed held")
	}
}

// restore kills the node and the client, restores from the export at path listing the node's disk, starts the
// node again once the map holds new groups, and returns what the restore said.
func (r *restoreRun) restore(path string) string {
	r.t.Helper()
	r.stop()
	var old uint64
	onCtl(r.t, r.pc, func(_ *core.Context, c *meta.Control) bool {
		if c != nil {
			old = c.ShardMap().Groups[1].ID
		}
		return true
	})
	if old == 0 {
		r.t.Fatal("the control plane does not lead")
	}
	cfg := r.cfg
	cfg.From, cfg.Disks = path, []string{r.dev}
	var said bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- restoreMeta(cfg, strings.NewReader("y\n"), &said) }()
	var failed error
	if !within(cfg.Timeout+time.Minute, func() bool {
		select {
		case failed = <-done:
			return true
		default:
		}
		return onCtl(r.t, r.pc, func(_ *core.Context, c *meta.Control) bool { return c != nil && c.ShardMap().Groups[1].ID != old })
	}) {
		r.t.Fatalf("the map never took new groups; the restore said:\n%s", said.String())
	}
	if failed != nil {
		r.t.Fatalf("restore: %v; it said:\n%s", failed, said.String())
	}
	out := &output{}
	if r.next != nil {
		out, r.node, r.next = r.nextOut, r.next, nil
		_ = r.letGo.Close()
	} else {
		r.node = startNode(r.t, r.nodeArgs(), out)
	}
	if err := <-done; err != nil {
		r.t.Fatalf("restore: %v; it said:\n%s\nthe node said:\n%s", err, said.String(), out.String())
	}
	r.t.Logf("the restore said:\n%s", said.String())
	r.out = out
	if !within(60*time.Second, func() bool {
		return onCtl(r.t, r.pc, func(_ *core.Context, c *meta.Control) bool {
			if c == nil {
				return false
			}
			reps, restored := c.Reported(2), c.ShardMap().Groups[1].ID
			return slices.ContainsFunc(reps, func(rp meta.ReplicaReport) bool { return rp.Group == restored }) &&
				!slices.ContainsFunc(reps, func(rp meta.ReplicaReport) bool { return rp.Group == old })
		})
	}) {
		r.t.Fatalf("the node never hosted the restored group's replica alone; it said:\n%s", out.String())
	}
	return said.String()
}

// mountClient mounts volume 1 again from client node 3.
func (r *restoreRun) mountClient() {
	r.t.Helper()
	var out output
	r.client = startNode(r.t, fmt.Sprintf("-node 3 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s",
		r.base, ctlGroup, freeBase(r.t, 1), r.base+1, r.mnt), &out)
	if !within(60*time.Second, func() bool { return mounted(r.mnt) }) {
		r.t.Fatalf("the client never mounted %s; it said:\n%s", r.mnt, out.String())
	}
}

// expect checks that each file reads back as its bytes.
func (r *restoreRun) expect(files map[string][]byte) {
	r.t.Helper()
	for name, data := range files {
		if got, err := os.ReadFile(filepath.Join(r.mnt, name)); err != nil || !bytes.Equal(got, data) {
			r.t.Fatalf("%s read %d bytes, want %d, equal %v: %v", name, len(got), len(data), bytes.Equal(got, data), err)
		}
	}
}

func filesOf(sizes map[string]int) map[string][]byte {
	files := map[string][]byte{}
	for name, n := range sizes {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*7 + len(name))
		}
		files[name] = b
	}
	return files
}

// Through the kernel: files in the root and a directory, empty, small and over three chunks,
// exported, then the node killed and the cluster restored from the export onto its disk: a client
// mounting the volume again reads every file byte for byte, and the restore named no chunk.
func TestARestoredClusterServesEveryFileWrittenBeforeItsExport(t *testing.T) {
	r := newRestoreRun(t)
	files := filesOf(map[string]int{"empty": 0, "small": 5000, "d/big": 3*core.ChunkSize + 12345, "d/e/one": core.ChunkSize})
	r.write(files)
	said := r.restore(r.export())
	if !strings.Contains(said, ", 0 of them named by no inode of the export") {
		t.Fatalf("a restore with no write after its export listed chunks:\n%s", said)
	}
	r.mountClient()
	r.expect(files)
}

// A file created after the export and one grown past a chunk: the restore lists exactly their
// newer chunks, and the restored volume holds the grown file at its size at the export and not the
// new one.
func TestARestoreAfterMoreWritesListsTheNewerChunksNoRestoredInodeNames(t *testing.T) {
	r := newRestoreRun(t)
	files := filesOf(map[string]int{"grown": 5000, "d/kept": 2 * core.ChunkSize})
	r.write(files)
	path := r.export()
	r.write(map[string][]byte{"grown": append(bytes.Clone(files["grown"]), make([]byte, core.ChunkSize)...)})
	r.write(filesOf(map[string]int{"d/new": core.ChunkSize + 1}))
	var want []string
	for name, chunks := range map[string][]int{"grown": {1}, "d/new": {0, 1}} {
		st, err := os.Stat(filepath.Join(r.mnt, name))
		if err != nil {
			t.Fatal(err)
		}
		ino := core.InodeID(st.Sys().(*syscall.Stat_t).Ino)
		for _, c := range chunks {
			want = append(want, fmt.Sprintf(" pool 1 volume 1 inode %#x chunk %d\n", ino, c))
		}
	}
	said := r.restore(path)
	if !strings.Contains(said, ", 3 of them named by no inode of the export") {
		t.Fatalf("the restore did not list 3 chunks:\n%s", said)
	}
	for _, w := range want {
		if !strings.Contains(said, w) {
			t.Fatalf("the restore did not list %q:\n%s", w, said)
		}
	}
	r.mountClient()
	r.expect(files)
	if _, err := os.Stat(filepath.Join(r.mnt, "d/new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file made after the export: %v", err)
	}
}

// Through the kernel, 100 files and a volume made after an export are lost by two restores of it.
// After each, new files take none of the lost ones' inode numbers and, extended without a write,
// read zeros to their end; no lost file's handle opens; a new volume takes no lost one's ID; and a file of the export unlinked
// since reads an error, zeros or its own bytes.
func TestARestoreGivesNoFileOrVolumeAnIDUsedBefore(t *testing.T) {
	r := newRestoreRun(t)
	kept := filesOf(map[string]int{"kept": 5000})
	r.write(kept)
	r.write(map[string][]byte{"gone": bytes.Repeat([]byte{7}, 8192)})
	path := r.export()
	if err := os.Remove(filepath.Join(r.mnt, "gone")); err != nil {
		t.Fatal(err)
	}
	inodes, volumes, handles := map[uint64]string{}, map[string]string{}, map[string]unix.FileHandle{}
	take := func(name string, f *os.File) {
		t.Helper()
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		ino := st.Sys().(*syscall.Stat_t).Ino
		if was := inodes[ino]; was != "" {
			t.Errorf("%s has the inode number %#x of %s", name, ino, was)
		}
		inodes[ino] = name
	}
	life := func(n int) {
		for i := range 100 {
			name := fmt.Sprintf("life%d-%d", n, i)
			f, err := os.OpenFile(filepath.Join(r.mnt, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("%v; the node said:\n%s", err, r.out.String())
			}
			take(name, f)
			if handles[name], _, err = unix.NameToHandleAt(unix.AT_FDCWD, f.Name(), 0); err != nil {
				t.Fatal(err)
			}
			if i%10 == 0 {
				if err := f.Truncate(core.ChunkSize); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(f.Name()); err != nil || !bytes.Equal(got, make([]byte, core.ChunkSize)) {
					t.Errorf("%s, never written, reads %d bytes, not all zero: %v", name, len(got), err)
				}
			}
			if _, err := f.WriteAt(bytes.Repeat([]byte{0xa5}, 8192), 0); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(f.Sync(), f.Close()); err != nil {
				t.Fatal(err)
			}
		}
		code, said := volume(r.base, r.base+1, "-pool", "1", "-size", "1073741824")
		if code != 0 {
			t.Fatalf("the create exited %d: %s", code, said)
		}
		if was := volumes[said]; was != "" {
			t.Errorf("life %d's volume create said what %s's did: %s", n, was, said)
		}
		volumes[said] = fmt.Sprintf("life %d", n)
	}
	life(0)
	for n := 1; n <= 2; n++ {
		if said := r.restore(path); strings.Contains(said, namedBefore) != (n > 1) {
			t.Errorf("restore %d of the cluster said:\n%s", n, said)
		}
		r.mountClient()
		r.expect(kept)
		if got, err := os.ReadFile(filepath.Join(r.mnt, "gone")); err == nil && slices.ContainsFunc(got, func(b byte) bool { return b != 0 && b != 7 }) {
			t.Errorf("the file unlinked since the export reads another's bytes")
		}
		lost := maps.Clone(handles)
		life(n)
		dir, err := os.Open(r.mnt)
		if err != nil {
			t.Fatal(err)
		}
		for name, h := range lost {
			if fd, err := unix.OpenByHandleAt(int(dir.Fd()), h, unix.O_RDONLY); err == nil {
				_ = unix.Close(fd)
				t.Errorf("the handle of %s, lost by restore %d, opens a file", name, n)
			}
		}
		if err := dir.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Through the kernel, a client stopped (SIGSTOP), as in a paused VM, while its cluster is restored,
// and running again before the restore has loaded anything, with volumes created all the while: the
// restore waits for the client's session to be fenced, no file or volume made then or later takes
// the ID of one of the export, whose files keep their bytes, and the client's open handles, of a
// restored file and of a lost one, write nothing. `volume list` then ends, whatever IDs are skipped.
func TestARestoreUnderAPausedClientAndVolumeCreatesHandsOutNoExportedID(t *testing.T) {
	r := newRestoreRun(t)
	other, err := os.MkdirTemp(os.Getenv("RS_FUSE_DIR"), "paused")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(other, unix.MNT_DETACH); _ = os.Remove(other) })
	var out output
	client := startNode(t, fmt.Sprintf("-node 3 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s",
		r.base, ctlGroup, freeBase(t, 1), r.base+1, other), &out)
	if !within(60*time.Second, func() bool { return mounted(other) }) {
		t.Fatalf("the client never mounted; it said:\n%s", out.String())
	}
	gate, letGo, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.letGo, r.nextOut = letGo, &output{}
	r.next = startNode(t, r.nodeArgs(), r.nextOut, gate)
	_ = gate.Close()
	kept, inos := map[string][]byte{}, map[uint64]string{meta.RootInode: "the root"}
	create := func(name string) (*os.File, uint64, error) {
		f, err := os.OpenFile(filepath.Join(other, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return nil, 0, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, st.Sys().(*syscall.Stat_t).Ino, nil
	}
	var held *os.File
	// Up to where the next create but one asks for another reservation.
	for i, last := 0, uint64(0); last < 57; i++ {
		name := fmt.Sprint("kept", i)
		kept[name] = bytes.Repeat([]byte{byte(i + 1)}, 8192)
		f, ino, err := create(name)
		if err == nil {
			_, err = f.Write(kept[name])
		}
		if err == nil {
			err = f.Sync()
		}
		if err != nil {
			t.Fatal(err)
		}
		if last, inos[ino] = ino, name; held == nil {
			held = f
		} else {
			_ = f.Close()
		}
	}
	path := r.export()
	lost, ino, err := create("lost")
	if err != nil {
		t.Fatal(err)
	}
	inos[ino] = "lost"

	group := func() (id uint64) {
		onCtl(t, r.pc, func(_ *core.Context, c *meta.Control) bool {
			if c != nil {
				id = c.ShardMap().Groups[1].ID
			}
			return true
		})
		return id
	}
	_ = client.Process.Signal(syscall.SIGSTOP)
	old, stop, ended := group(), make(chan struct{}), make(chan struct{}, 3)
	each := func(every time.Duration, do func(n int)) {
		defer func() { ended <- struct{}{} }()
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			case <-time.After(every):
				do(n)
			}
		}
	}
	made := 0
	makeFile := func(name string) {
		f, ino, err := create(name)
		if err != nil {
			return
		}
		if made++; inos[ino] != "" {
			t.Errorf("%s has the inode number %#x of %s", name, ino, inos[ino])
		}
		inos[ino] = name
		_ = f.Close()
	}
	go each(5*time.Millisecond, func(n int) { makeFile(fmt.Sprint("during", n)) })
	go each(100*time.Millisecond, func(int) {
		if _, said := volume(r.base, r.base+1, "-pool", "1", "-size", "1073741824"); strings.Contains(said, "volume 1 created") {
			t.Errorf("a volume created across the restore took the exported one's ID: %s", said)
		}
	})
	go func() {
		for group() == old {
			time.Sleep(50 * time.Millisecond)
		}
		_ = client.Process.Signal(syscall.SIGCONT)
		ended <- struct{}{}
	}()
	r.restore(path)
	time.Sleep(2 * time.Second)
	close(stop)
	for range 3 {
		<-ended
	}
	during := made
	for n := range 150 {
		makeFile(fmt.Sprint("after", n))
	}
	if made-during != 150 {
		t.Errorf("the client made %d of 150 files after the restore; it said:\n%s", made-during, out.String())
	}
	for name, f := range map[string]*os.File{"kept0": held, "lost": lost} {
		_, err := f.WriteAt([]byte("late"), 100)
		if err := errors.Join(err, f.Sync()); err == nil {
			t.Errorf("a write through the handle of %s, open since before the restore, was taken", name)
		}
	}
	var said bytes.Buffer
	if code := runVolume(strings.Fields(fmt.Sprintf("volume list -ctl 1=127.0.0.1:%d -group %d -peers 2=127.0.0.1:%d", r.base, ctlGroup, r.base+1)), &said, &said); code != 0 || !strings.HasPrefix(said.String(), "volume 1: ") {
		t.Errorf("volume list exited %d: %s", code, said.String())
	}
	r.mountClient()
	r.expect(kept)
}
