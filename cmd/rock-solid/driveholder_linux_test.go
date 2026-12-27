package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// holderOf is what a node says of the drive at path once it looked for its holder.
func holderOf(t *testing.T, path string) string {
	t.Helper()
	return heldDrive(path, driveHolders(t.Context(), []string{path})[0])
}

// openIn starts name, a sleep, with files open, until the test ends, and returns its process ID.
func openIn(t *testing.T, name string, files ...*os.File) int {
	t.Helper()
	cmd := exec.Command(name, "120")
	cmd.ExtraFiles = files
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

// openFile is the new file at path, open until the test ends.
func openFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// The control characters a holder gave its own name reach neither the log nor the operator's terminal.
func TestAHoldersNameIsPrintable(t *testing.T) {
	dir := t.TempDir()
	path, shell := filepath.Join(dir, "dev-a"), filepath.Join(dir, "x\x1b[2J\ny")
	// Not a copy of sleep: where the coreutils are one program, it goes by the name it is run under and ends at once.
	sh(t, "cp", "/bin/sh", shell)
	f := openFile(t, path)
	cmd := exec.Command(shell, "-c", "read x")
	cmd.ExtraFiles = []*os.File{f}
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := cmd.Process.Pid
	_ = f.Close()
	want, got := fmt.Sprintf(`%s, which is open in process %d ("x\x1b[2J\ny")`, path, pid), ""
	if !within(10*time.Second, func() bool { got = holderOf(t, path); return got == want }) {
		t.Errorf("%q, want %q", got, want)
	}
}

// The search goes through no more processes once its node stops.
func TestTheSearchForAHolderEndsWithItsNode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev-a")
	d := &wantedDrive{name: path}
	if err := unix.Fstat(int(openFile(t, path).Fd()), &d.st); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if findOpeners(ctx, "/proc", []*wantedDrive{d}); len(d.procs) > 0 {
		t.Errorf("%q: the search went on", d.procs)
	}
	if findOpeners(t.Context(), "/proc", []*wantedDrive{d}); len(d.procs) == 0 {
		t.Error("a search that goes on does not find this process")
	}
}

// deadMount mounts at at a file system that answers nothing, and opens it, until the test ends or what it returns fails all that waits for it.
func deadMount(t *testing.T, at string) func() {
	t.Helper()
	if unix.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	fuse, err := unix.Open("/dev/fuse", unix.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	end := sync.OnceFunc(func() { _ = unix.Close(fuse) })
	t.Cleanup(end)
	if err := unix.Mount("x", at, "fuse", 0, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fuse)); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(at, unix.MNT_DETACH) })
	fd, err := unix.Open(at, unix.O_PATH, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return end
}

// A node stops though its search for the holder of a drive is stuck in the stat of a file that has the drive's name, on a mount that
// answers nothing.
func TestAStuckSearchDoesNotKeepANodeFromStopping(t *testing.T) {
	dir := testDir(t)
	a := filepath.Join(dir, "dev-a")
	device(t, a, false)
	holdDrive(t, a)
	end := deadMount(t, filepath.Join(dir, "dead", "dev-a"))
	c := runCtl(t, dir)
	_, stop := runNodeStop(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a}, Class: "ssd"})
	stacks := make([]byte, 1<<20)
	searches := func() bool { return strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), ".findOpeners(") }
	if !within(10*time.Second, func() bool {
		was := searches()
		time.Sleep(500 * time.Millisecond)
		return was && searches()
	}) {
		end()
		t.Fatal("the search is not stuck")
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Error("the node goes on 10 s after it was told to stop")
		end()
		<-stopped
	}
}

// The mount point in a refusal is one word of a shell's command line, whatever its name, and prints on one line.
func TestAMountPointCanBePasted(t *testing.T) {
	for name, want := range map[string]string{"/mnt/old": "/mnt/old", "/mnt/ổ-đĩa_1": "/mnt/ổ-đĩa_1", "/mnt/a b": "'/mnt/a b'", "/mnt/$(x);`y`*": "'/mnt/$(x);`y`*'",
		"/mnt/a\u00a0b": `$'/mnt/a\xc2\xa0b'`, "/mnt/it's": `$'/mnt/it\x27s'`, "/mnt/a\tb\nc\\040\x1b\xff0": `$'/mnt/a\x09b\x0ac\x5c040\x1b\xff0'`} {
		got := blockHolder(t.TempDir(), "36 22 8:1 / "+asKernel(name)+" rw - ext4 /dev/sda1 rw\n", "8:1")
		if got != "which is mounted at "+want {
			t.Errorf("%q: %q, want the mount point as %s", name, got, want)
		}
		if out, err := exec.Command("bash", "-c", "printf %s "+want).Output(); err == nil && string(out) != name {
			t.Errorf("a shell reads %s as %q, want %q", want, out, name)
		}
	}
}

// asKernel is name as mountinfo writes it.
func asKernel(name string) string {
	return strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`, "#", `\043`).Replace(name)
}

// A long mount point is given whole or not at all: the first part of one is another directory's name, or leaves a quote open. The path of
// a drive that does not fit shows that it was cut.
func TestALongMountPointIsNamedWholeOrNotAtAll(t *testing.T) {
	drive := "/dev/disk/by-id/nvme-SAMSUNG_MZQL23T8HCLS-00A07_S64HNE0T123456_1"
	whole, left := 0, 0
	for n := range 300 {
		for _, dir := range []string{"/var/lib/kubelet/", "/mnt/a b/", "/mnt/it's/"} {
			at := dir + strings.Repeat("d", n)
			held := heldDrive(drive, blockHolder("/nonexistent", "36 22 8:1 / "+asKernel(at)+" rw - ext4 /dev/sda1 rw\n", "8:1"))
			switch {
			case len(held) > maxHolder:
				t.Fatalf("%d bytes for a mount point of %d", len(held), len(at))
			case held == drive+", "+heldFar:
				left++
			case held != drive+", which is mounted at "+shellWord(at):
				t.Fatalf("a mount point of %d bytes prints as %q", len(at), held)
			default:
				whole++
			}
		}
	}
	if whole < 300 || left < 300 {
		t.Errorf("%d mount points given whole and %d left out, want 300 of each", whole, left)
	}
	long := "/dev/" + strings.Repeat("long/", 100) + "end"
	if held := heldDrive("/dev/"+strings.Repeat("d", 240), heldMounted+"/mnt/old"); strings.Contains(held, "too long") || !strings.HasSuffix(held, heldFar) {
		t.Errorf("a short mount point with no room beside a long path prints as %q", held)
	}
	for _, by := range []string{heldUnseen, heldMounted + "/mnt/old"} {
		if held := heldDrive(long, by); !strings.HasPrefix(held, "...") || !strings.Contains(held, "/end, which ") || len(held) > maxHolder {
			t.Errorf("a drive's path of %d bytes prints as %q", len(long), held)
		}
	}
}

// FuzzMountPoint checks that a shell reads the printed mount point as the one the kernel has, and that it prints in printable characters.
func FuzzMountPoint(f *testing.F) {
	for _, s := range []string{"/a b", "/it's", "/$(x)", "/\\x41", "/\xff\xfe", "/a\\040b", "/-rf", "/~", "/!x", "/{a,b}", "/\u202ex", "/\u3164", "/é", "/a\rb", "/'\"`$"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		name = "/" + strings.ReplaceAll(name, "\x00", "")
		by := blockHolder("/nonexistent", "36 22 8:1 /r "+asKernel(name)+" rw - ext4 /dev/sda1 rw\n", "8:1")
		word, ok := strings.CutPrefix(by, heldMounted)
		if !ok {
			t.Fatalf("%q: %q", name, by)
		}
		if strings.ContainsFunc(word, func(r rune) bool { return r == utf8.RuneError || !unicode.IsPrint(r) }) {
			t.Fatalf("%q prints as %q", name, word)
		}
		if out, err := exec.Command("bash", "-c", "printf %s "+word).Output(); err != nil || string(out) != name {
			t.Fatalf("a shell reads %s as %q, want %q (%v)", word, out, name, err)
		}
	})
}

// FuzzMountinfo checks that no mountinfo, however malformed, panics or gives a holder of more than one line.
func FuzzMountinfo(f *testing.F) {
	f.Add("36 22 8:1 / /mnt/a\\040b rw - ext4 /dev/sda1 rw\n", "8:1")
	f.Add("36 22 8:1 / \\", "8:1")
	f.Add("36 22 8:1 / \\9999\\777", "8:1")
	f.Fuzz(func(t *testing.T, mounts, dev string) {
		if strings.ContainsAny(dev, "/\x00") {
			return
		}
		if by := blockHolder("/nonexistent", mounts, dev); strings.ContainsAny(by, "\n\r\x1b") {
			t.Fatalf("%q", by)
		}
	})
}

// The holders of a block device that a Linux host commonly has are named, or, where the daemon cannot see them, are among those it says it cannot see.
func TestTheHolderOfARealBlockDevice(t *testing.T) {
	dir := testDir(t)
	dev := loopDrive(t, dir, "mkfs.ext4", "mkswap", "unshare")
	claimed := func() bool {
		fd, err := unix.Open(dev, unix.O_RDWR|unix.O_EXCL, 0)
		if err == nil {
			_ = unix.Close(fd)
		}
		return errors.Is(err, unix.EBUSY)
	}
	unseen := dev + ", " + heldUnseen
	// udev opens a drive for a moment each time something wrote to it, and is then its holder in truth.
	onceUdevIsGone := func(t *testing.T) (got string) {
		within(10*time.Second, func() bool { got = holderOf(t, dev); return got == unseen })
		return got
	}
	t.Run("process", func(t *testing.T) {
		fd, err := unix.Open(dev, unix.O_RDWR|unix.O_EXCL, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		if got := holderOf(t, dev); !strings.Contains(got, fmt.Sprintf("open in process %d (", os.Getpid())) {
			t.Errorf("%q", got)
		}
	})
	t.Run("none, while a process has another block device open", func(t *testing.T) {
		f, err := os.Open(loopDrive(t, testDir(t)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if got := onceUdevIsGone(t); got != unseen {
			t.Errorf("%q, want %q", got, unseen)
		}
	})
	t.Run("mount", func(t *testing.T) {
		at := filepath.Join(dir, "a b")
		if err := os.Mkdir(at, 0o755); err != nil {
			t.Fatal(err)
		}
		sh(t, "mkfs.ext4", "-q", "-F", dev)
		if out, err := exec.Command("mount", dev, at).CombinedOutput(); err != nil {
			t.Skipf("mount: %v: %s", err, out)
		}
		defer sh(t, "umount", at)
		if got := holderOf(t, dev); !strings.HasSuffix(got, "mounted at '"+at+"'") {
			t.Errorf("%q", got)
		}
	})
	t.Run("mount of another namespace, as a pod sees its host's", func(t *testing.T) {
		at := filepath.Join(dir, "other")
		if err := os.Mkdir(at, 0o755); err != nil {
			t.Fatal(err)
		}
		sh(t, "mkfs.ext4", "-q", "-F", dev)
		cmd := exec.Command("unshare", "-m", "sh", "-c", `mount "$0" "$1" && exec sleep 30`, dev, at)
		if err := cmd.Start(); err != nil {
			t.Skip(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			within(10*time.Second, func() bool { return !claimed() })
		}()
		if !within(5*time.Second, claimed) {
			t.Skip("the other namespace's mount never held the drive")
		}
		if got := onceUdevIsGone(t); got != unseen || !strings.Contains(got, "a mount or a process of the host") {
			t.Errorf("%q, want %q", got, unseen)
		}
	})
	t.Run("swap", func(t *testing.T) {
		sh(t, "mkswap", dev)
		if out, err := exec.Command("swapon", dev).CombinedOutput(); err != nil {
			t.Skipf("swapon: %v: %s", err, out)
		}
		defer sh(t, "swapoff", dev)
		if got := onceUdevIsGone(t); got != unseen || !strings.Contains(got, "swap") {
			t.Errorf("%q, want %q", got, unseen)
		}
	})
}

// The search touches no file of a mount that answers nothing, as it would never end.
func TestAHungMountDoesNotStopTheSearchForAHolder(t *testing.T) {
	dir := testDir(t)
	deadMount(t, filepath.Join(dir, "dead"))
	drive := filepath.Join(dir, "drive")
	if err := os.WriteFile(drive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{drive, loopDrive(t, dir)} {
		done := make(chan struct{})
		go func() { driveHolders(context.Background(), []string{path}); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("the search for the holder of %s hangs", path)
		}
	}
}

// 24 held drives on a host of 300 processes with 200 descriptors each are looked for in one pass over them, not one a drive, and
// each still gets its own holder.
func TestTheHoldersOfManyDrivesAreFoundInOnePass(t *testing.T) {
	dir := t.TempDir()
	null, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	for range 300 {
		openIn(t, "/bin/sleep", slices.Repeat([]*os.File{null}, 200)...)
	}
	var paths, want []string
	for i := range 24 {
		paths = append(paths, filepath.Join(dir, fmt.Sprintf("dev-%d", i)))
		f := openFile(t, paths[i])
		want = append(want, fmt.Sprintf("process %d (sleep)", openIn(t, "/bin/sleep", f)))
		_ = f.Close()
	}
	least := func(paths []string) (by []string, took time.Duration) {
		took = time.Hour
		for range 3 {
			at := time.Now()
			by = driveHolders(t.Context(), paths)
			took = min(took, time.Since(at))
		}
		return by, took
	}
	_, one := least(paths[:1])
	by, all := least(paths)
	for i := range by {
		if by[i] != "which is open in "+want[i] {
			t.Errorf("drive %d: %q, want it open in %s", i, by[i], want[i])
		}
	}
	if t.Logf("1 drive in %v, 24 in %v", one, all); all > 8*one {
		t.Errorf("%v for 24 drives and %v for one: more than one pass", all, one)
	}
}

// A daemon gives its node each drive of its command line, held or not, for the reports. It does not wait for the search for a
// holder before the loops run, as its disks are marked down meanwhile.
func TestADaemonsNodeKnowsEachDriveBeforeItsLoopsRun(t *testing.T) {
	dir := testDir(t)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	holdDrive(t, b)
	base := freeBase(t, 4)
	at := func(port int) netip.AddrPort {
		return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
	}
	p, err := newNode(nodeConfig{Node: 2, Ctls: []voter{{1, at(base + 3)}}, Group: ctlGroup, Listen: at(base), Devices: []string{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if got, want := p.nm.nl.Cfg.Devices, []meta.PendingDrive{{Device: deviceID(a)}, {Device: deviceID(b), Held: b + ", which something else holds"}}; !slices.Equal(got, want) {
		t.Errorf("the node knows the drives %+v, want %+v", got, want)
	}
}
