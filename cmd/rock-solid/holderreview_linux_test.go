package main

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"golang.org/x/sys/unix"
)

// A process that holds a drive names itself: control characters of its name do not reach an operator's terminal.
func TestAHoldersNameIsPrintable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dev-a")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(dir, "x\x1b[2J\ny")
	sh(t, "cp", "/bin/sleep", cp)
	f, _ := os.Open(path)
	defer f.Close()
	cmd := exec.Command(cp, "30")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	time.Sleep(200 * time.Millisecond)
	if got := heldDrive(path); strings.ContainsAny(got, "\x1b\n") {
		t.Errorf("%q", got)
	}
}

func hold(t *testing.T, path string) func() {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_EXCL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = unix.Close(fd) }
}

// Every holder of a block device a Linux host commonly has is named.
func TestTheHolderOfARealBlockDevice(t *testing.T) {
	dir := t.TempDir()
	dev := loopDrive(t, dir, "mkfs.ext4", "mkswap")
	t.Run("process", func(t *testing.T) {
		let := hold(t, dev)
		defer let()
		if got := heldDrive(dev); !strings.Contains(got, fmt.Sprintf("open in process %d (", os.Getpid())) {
			t.Errorf("%q", got)
		}
	})
	t.Run("nothing, while a process has another device open", func(t *testing.T) {
		f, err := os.Open("/dev/null")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if got := heldDrive(dev); strings.Contains(got, "open in process") {
			t.Errorf("%q", got)
		}
	})
	t.Run("process that opened it by another name", func(t *testing.T) {
		alias := filepath.Join(dir, "alias")
		var st unix.Stat_t
		_ = unix.Stat(dev, &st)
		if err := unix.Mknod(alias, unix.S_IFBLK|0o600, int(st.Rdev)); err != nil {
			t.Skip(err)
		}
		let := hold(t, alias)
		defer let()
		if got := heldDrive(dev); !strings.Contains(got, "open in process") {
			t.Errorf("%q", got)
		}
	})
	t.Run("mount", func(t *testing.T) {
		at := filepath.Join(dir, "a b")
		_ = os.Mkdir(at, 0o755)
		sh(t, "mkfs.ext4", "-q", "-F", dev)
		sh(t, "mount", dev, at)
		defer sh(t, "umount", at)
		if got := heldDrive(dev); !strings.Contains(got, "mounted at "+at) {
			t.Errorf("%q", got)
		}
	})
	// As a storage pod sees a drive its host has mounted.
	t.Run("mount of another namespace", func(t *testing.T) {
		at := filepath.Join(dir, "other")
		_ = os.Mkdir(at, 0o755)
		sh(t, "mkfs.ext4", "-q", "-F", dev)
		cmd := exec.Command("unshare", "-m", "sh", "-c", "mount "+dev+" "+at+" && exec sleep 30")
		if err := cmd.Start(); err != nil {
			t.Skip(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		if !within(5*time.Second, func() bool {
			fd, err := unix.Open(dev, unix.O_RDWR|unix.O_EXCL, 0)
			if err == nil {
				_ = unix.Close(fd)
			}
			return errors.Is(err, unix.EBUSY)
		}) {
			t.Skip("the drive was never held")
		}
		if got := heldDrive(dev); !strings.Contains(got, "mount") {
			t.Errorf("%q", got)
		}
	})
	t.Run("swap", func(t *testing.T) {
		sh(t, "mkswap", dev)
		if b, err := exec.Command("swapon", dev).CombinedOutput(); err != nil {
			t.Skipf("%v %s", err, b)
		}
		defer sh(t, "swapoff", dev)
		if got := heldDrive(dev); !strings.Contains(got, "swap") {
			t.Errorf("%q", got)
		}
	})
}

// Looking for the holder stats no file of a mount that answers nothing.
func TestAHungMountDoesNotStopTheSearch(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	at := filepath.Join(dir, "dead")
	_ = os.Mkdir(at, 0o755)
	fuse, err := unix.Open("/dev/fuse", unix.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	if err := unix.Mount("x", at, "fuse", 0, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fuse)); err != nil {
		t.Skip(err)
	}
	defer func() { _ = unix.Close(fuse); _ = unix.Unmount(at, unix.MNT_DETACH) }()
	fd, err := unix.Open(at, unix.O_PATH, 0)
	if err != nil {
		t.Skip(err)
	}
	defer unix.Close(fd)
	file := filepath.Join(dir, "drive")
	_ = os.WriteFile(file, nil, 0o600)
	devs := []string{file}
	if dev := loopDrive(t, dir); dev != "" {
		devs = append(devs, dev)
	}
	for _, dev := range devs {
		done := make(chan string, 1)
		go func() { done <- heldDrive(dev) }()
		select {
		case s := <-done:
			t.Log(s)
		case <-time.After(5 * time.Second):
			t.Errorf("the search for the holder of %s hangs", dev)
		}
	}
}

// A node looks for the holders before its loops run, so until then it serves nothing and its disks fall silent: 24 held drives on
// a host with 300 processes of 200 descriptors each may not cost it seconds, as its disks are marked down after 5.
func TestManyHeldDrivesDoNotHoldUpANodesStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev-a")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	null, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	extra := make([]*os.File, 200)
	for i := range extra {
		extra[i] = null
	}
	for range 300 {
		cmd := exec.Command("/bin/sleep", "120")
		cmd.ExtraFiles = extra
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	at := time.Now()
	for range 24 {
		heldDrive(path)
	}
	if took := time.Since(at); took > time.Second {
		t.Errorf("%v for 24 drives", took)
	}
}

// One drive given by two paths holds a pool back until one path is taken off, as the refusal says.
func TestADriveGivenByTwoPathsIsNamed(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "by-id-a")
	device(t, a, false)
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	var out output
	cmd := nodeOf(t, p, &out, a, b)
	if !joined(t, p, 1, 30*time.Second) {
		t.Fatal(out.String())
	}
	code, said := admin(p, "pool", "1", "-preset", "none")
	t.Logf("exit %d: %s", code, said)
	if code == 0 || !strings.Contains(said, b) || !strings.Contains(said, fmt.Sprint("process ", cmd.Process.Pid)) {
		t.Errorf("not named")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	var again output
	nodeOf(t, p, &again, a)
	if !within(20*time.Second, func() bool { code, said = admin(p, "pool", "1", "-preset", "none"); return code == 0 }) {
		t.Errorf("one path off: exit %d: %s", code, said)
	}
}

// A held drive that is taken out while its node waits is failed, and holds no pool back.
func TestAHeldDriveTakenOutHoldsNoPoolBack(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	holdDrive(t, b)
	var out output
	nodeOf(t, p, &out, a, b)
	if !joined(t, p, 1, 30*time.Second) {
		t.Fatal(out.String())
	}
	if code, said := admin(p, "pool", "1", "-preset", "none"); code == 0 {
		t.Errorf("made with one drive held: %s", said)
	}
	_ = os.Remove(b)
	code, said := 0, ""
	if !within(10*time.Second, func() bool { code, said = admin(p, "pool", "1", "-preset", "none"); return code == 0 }) {
		t.Errorf("exit %d: %s\n%s", code, said, out.String())
	}
	if n := onCtl(t, p, func(_ *core.Context, c *meta.Control) int { return len(c.FailedDevices()) }); n != 1 {
		t.Errorf("%d drives failed", n)
	}
}

// A daemon gives its node each drive of its command line, held or not, for the reports. Red with the free ones left out, which every
// other test passes.
func TestADaemonsNodeKnowsEachDriveOfItsCommandLine(t *testing.T) {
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
	ds := p.nm.nl.Cfg.Devices
	if len(ds) != 2 || ds[0] != (meta.PendingDrive{Device: deviceID(a)}) || ds[1].Device != deviceID(b) || !strings.HasPrefix(ds[1].Held, b+", ") {
		t.Errorf("%+v", ds)
	}
}
