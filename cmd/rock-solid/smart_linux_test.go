package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A log page decodes at the specification's offsets, and media errors and bytes written grow over
// the samples of the last day: growth older than a day drops out, and bytes per day scale from an
// hour on. The samples are the drive's, by serial, and outlive a restart.
func TestSMARTGrowthOverADay(t *testing.T) {
	var page [512]byte
	page[0], page[5] = 0x04, 7
	binary.LittleEndian.PutUint64(page[48:], 3)
	binary.LittleEndian.PutUint64(page[160:], 9)
	if l := parseSMART(&page); l != (smartLog{warning: 4, wear: 7, written: 1_536_000, media: 9}) {
		t.Fatalf("decoded %+v", l)
	}
	dir := t.TempDir()
	cur, serial := smartLog{written: 1000, media: 2}, "S1"
	fake := func() *smart {
		s := &smart{read: func(string, *[512]byte) (smartLog, error) { return cur, nil }, serial: func(string) string { return serial }}
		s.start(nil, dir)
		return s
	}
	s := fake()
	t0 := time.Unix(0, 0)
	check := func(path string, at time.Duration, written, media uint64, wantDay, wantMedia uint64) {
		t.Helper()
		cur.written, cur.media = written, media
		s.sample(path, nil, t0.Add(at))
		var h ops.DiskHealth
		s.fill(path, t0.Add(at+time.Second), &h)
		if h.WrittenDayBytes != wantDay || h.MediaErrorsDay != wantMedia || h.MediaErrors != media || h.WrittenBytes != written || h.SMARTAgeUs != 1_000_000 || h.SMARTError != "" {
			t.Fatalf("%s at %v: %+v", path, at, h)
		}
	}
	check("/dev/nvme0n1", 0, 1000, 2, 0, 0)
	check("/dev/nvme0n1", 30*time.Minute, 1500, 2, 0, 0)
	s = fake()
	check("/dev/nvme1n1", 2*time.Hour, 2000, 3, 12000, 1)
	check("/dev/nvme1n1", 26*time.Hour, 26000, 3, 24000, 0)
	serial = "S2"
	check("/dev/nvme1n1", 27*time.Hour, 100, 1, 0, 0)
}

// A read that fails or hangs leaves the SMART fields 0 and says why.
func TestSMARTErrors(t *testing.T) {
	if unsafe.Sizeof(nvmeAdminCmd{}) != 72 {
		t.Fatalf("nvmeAdminCmd is %d bytes, struct nvme_admin_cmd 72", unsafe.Sizeof(nvmeAdminCmd{}))
	}
	file := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(file, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	page := new([512]byte)
	page[0] = 0xFF
	if _, err := readSMART(file, page); smartError(err) != "not NVMe" || page[0] != 0 {
		t.Fatalf("a regular file: %v, page left %#x", err, page[0])
	}
	t0 := time.Unix(0, 0)
	for err, want := range map[error]string{nvmeStatus(0x4002): "NVMe status 0x4002", unix.EACCES: "no CAP_SYS_ADMIN", unix.ENOTTY: "not NVMe", unix.ETIMEDOUT: "timeout"} {
		s := &smart{read: func(string, *[512]byte) (smartLog, error) { return smartLog{warning: 4, media: 9}, err }}
		s.sample("/dev/nvme0n1", nil, t0)
		var h ops.DiskHealth
		s.fill("/dev/nvme0n1", t0, &h)
		if h.SMARTError != want || h.CriticalWarning != 0 || h.MediaErrors != 0 {
			t.Errorf("%v: %+v", err, h)
		}
	}
	var h ops.DiskHealth
	if new(smart).fill("/dev/nvme0n1", t0, &h); h.SMARTError != "not read yet" {
		t.Fatalf("before a read: %+v", h)
	}
	hung, done := make(chan struct{}), make(chan struct{})
	s := &smart{read: func(string, *[512]byte) (smartLog, error) { <-hung; return smartLog{}, nil }, serial: func(p string) string { return p }}
	go func() { s.sample("/dev/nvme0n1", nil, t0); close(done) }()
	for {
		s.mu.Lock()
		started := s.reads["/dev/nvme0n1"] != nil
		s.mu.Unlock()
		if started {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.fill("/dev/nvme0n1", t0.Add(smartTimeout+time.Second), &h)
	close(hung)
	<-done
	if h.SMARTError != "timeout" {
		t.Fatalf("a read hung past its timeout: %+v", h)
	}
}
