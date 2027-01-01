package fuse

import (
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The kernel's own OPEN for FS_IOC_GETFLAGS ends in a RELEASE with no FLUSH, and drops no page though it was answered without
// keep_cache, where an open(2) answered so does, and its close sends a FLUSH. Needs root and RS_FUSE_DIR.
func TestAFileattrsOpenDropsNoPage(t *testing.T) {
	f := newOneFile(t)
	fd := f.open(t)
	if v := readV(fd); v != 0 {
		t.Fatalf("read %d", v)
	}
	f.v.Store(1)
	f.drops.Store(true)
	opens := f.opens.Load()
	_, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
	for end := time.Now().Add(5 * time.Second); f.releases.Load() == 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	t.Logf("ioctl: %v; %d OPENs, %d FLUSHes, %d RELEASEs", err, f.opens.Load()-opens, f.flushes.Load(), f.releases.Load())
	if f.opens.Load() != opens+1 || f.releases.Load() != 1 || f.flushes.Load() != 0 {
		t.Error("the ioctl sent no OPEN and RELEASE of its own")
	}
	if v := readV(fd); v != 0 {
		t.Errorf("the ioctl's open dropped the page: read %d", v)
	}
	other, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if v := readV(other); v != 1 {
		t.Errorf("an open answered without keep_cache left the page: read %d", v)
	}
	_ = unix.Close(other)
	if f.flushes.Load() != 1 {
		t.Errorf("%d FLUSHes at a close", f.flushes.Load())
	}
}
