package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

const (
	// smartPeriod is how often each device's SMART log page is read, off the facts path.
	smartPeriod = time.Minute
	// smartTimeout is the controller's time for one read; a read running longer reads as timed out.
	smartTimeout = 10 * time.Second
	// smartFile is the file in the recorder's directory that keeps the day's samples across restarts.
	smartFile = "smart.json"
)

// smartLog is what the failing predicate, the wear forecast and the nodes screen read of an NVMe
// SMART / Health Information log page: the critical warning, the percentage used, the composite
// temperature in kelvin, data units written in bytes and media errors.
type smartLog struct {
	warning, wear  uint8
	kelvin         uint16
	written, media uint64
}

// parseSMART decodes log page 02h (NVMe base specification, "SMART / Health Information"): byte 0
// critical warning, bytes 1-2 composite temperature, byte 5 percentage used, bytes 48-63 data units
// written in thousands of 512-byte units, bytes 160-175 media and data integrity errors; the
// counters' high halves are left out.
func parseSMART(b *[512]byte) smartLog {
	return smartLog{warning: b[0], wear: b[5], kelvin: binary.LittleEndian.Uint16(b[1:]), written: binary.LittleEndian.Uint64(b[48:]) * 512_000, media: binary.LittleEndian.Uint64(b[160:])}
}

// nvmeAdminCmd is struct nvme_admin_cmd of <linux/nvme_ioctl.h>.
type nvmeAdminCmd struct {
	opcode, flags                            uint8
	rsvd1                                    uint16
	nsid, cdw2, cdw3                         uint32
	metadata, addr                           uint64
	metadataLen, dataLen                     uint32
	cdw10, cdw11, cdw12, cdw13, cdw14, cdw15 uint32
	timeoutMs, result                        uint32
}

// nvmeIoctlAdminCmd is NVME_IOCTL_ADMIN_CMD, _IOWR('N', 0x41, struct nvme_admin_cmd).
const nvmeIoctlAdminCmd = 0xC0484E41

// nvmeStatus is the status a controller answered a command with, which the ioctl returns as a
// positive value rather than an errno.
type nvmeStatus uintptr

func (s nvmeStatus) Error() string { return fmt.Sprintf("NVMe status %#x", uintptr(s)) }

// readSMART reads path's SMART log page into page, which must not move: a heap array, since a
// goroutine's stack can.
func readSMART(path string, page *[512]byte) (smartLog, error) {
	f, err := os.Open(path)
	if err != nil {
		return smartLog{}, err
	}
	defer f.Close()
	*page = [512]byte{}
	cmd := nvmeAdminCmd{opcode: 0x02, nsid: 0xFFFFFFFF, addr: uint64(uintptr(unsafe.Pointer(&page[0]))), dataLen: uint32(len(page)),
		cdw10: uint32(len(page)/4-1)<<16 | 0x02, timeoutMs: uint32(smartTimeout / time.Millisecond)}
	r, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), nvmeIoctlAdminCmd, uintptr(unsafe.Pointer(&cmd)))
	runtime.KeepAlive(page)
	switch {
	case e != 0:
		return smartLog{}, e
	case r != 0:
		return smartLog{}, nvmeStatus(r)
	}
	return parseSMART(page), nil
}

// smartError is why a SMART read failed, as DiskHealth's SMARTError names it.
func smartError(err error) string {
	var st nvmeStatus
	switch {
	case errors.As(err, &st):
		return st.Error()
	case errors.Is(err, unix.ENOTTY), errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
		return "not NVMe"
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return "no CAP_SYS_ADMIN"
	case errors.Is(err, unix.ETIMEDOUT), errors.Is(err, unix.EINTR):
		return "timeout"
	}
	return err.Error()
}

// serialOf is the serial number of the NVMe controller behind path, path itself when sysfs has none.
func serialOf(path string) string { return serialIn("/sys/class/block", path) }

// serialIn is serialOf over the block devices in class, where a partition is a directory of its
// drive's, which alone has the serial.
func serialIn(class, path string) string {
	dev, err := filepath.EvalSymlinks(path)
	if err == nil {
		dev, err = filepath.EvalSymlinks(filepath.Join(class, filepath.Base(dev)))
	}
	if err == nil {
		if _, err := os.Stat(filepath.Join(dev, "partition")); err == nil {
			dev = filepath.Dir(dev)
		}
		if b, err := os.ReadFile(filepath.Join(dev, "device/serial")); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return strings.TrimSpace(string(b))
		}
	}
	return path
}

// smartSample is a drive's counters at one time.
type smartSample struct {
	At      time.Time `json:"at"`
	Written uint64    `json:"written"`
	Media   uint64    `json:"media"`
}

// smartRead is a device's SMART reads: the health its last good one gives and when it ended, why
// the last one failed in health's SMARTError, and when a read still running started, zero for none.
type smartRead struct {
	health  ops.DiskHealth
	at      time.Time
	running time.Time
}

// smart reads each device's SMART log page on a goroutine of its own every smartPeriod, so a
// controller that hangs holds no facts request, and keeps each drive's counters about once an
// hour for a day, by serial number so a drive keeps its history under a new path and a new drive
// at an old path starts its own, in file across restarts.
type smart struct {
	mu      sync.Mutex
	file    string
	samples map[string][]smartSample
	reads   map[string]*smartRead
	stop    chan struct{}
	// read and serial stand in for readSMART and serialOf, nil for them.
	read   func(path string, page *[512]byte) (smartLog, error)
	serial func(path string) string
}

// start reads paths' SMART pages until close, keeping their samples in dir, "" for nowhere.
func (s *smart) start(paths []string, dir string) {
	if dir != "" {
		s.file = filepath.Join(dir, smartFile)
		if b, err := os.ReadFile(s.file); err == nil {
			if err := json.Unmarshal(b, &s.samples); err != nil {
				log.Printf("smart: %s: %v", s.file, err)
				s.samples = nil
			}
			maps.DeleteFunc(s.samples, func(_ string, ss []smartSample) bool { return len(ss) == 0 })
		}
	}
	s.stop = make(chan struct{})
	for _, p := range paths {
		go func() {
			page := new([512]byte)
			for {
				s.sample(p, page, time.Now())
				select {
				case <-s.stop:
					return
				case <-time.After(smartPeriod):
				}
			}
		}()
	}
}

func (s *smart) close() {
	if s.stop != nil {
		close(s.stop)
	}
}

// sample reads path's SMART page at now and records what it gives.
func (s *smart) sample(path string, page *[512]byte, now time.Time) {
	read, serial := s.read, s.serial
	if read == nil {
		read, serial = readSMART, serialOf
	}
	s.mu.Lock()
	if s.reads == nil {
		s.reads = map[string]*smartRead{}
	}
	if s.samples == nil {
		s.samples = map[string][]smartSample{}
	}
	r := s.reads[path]
	if r == nil {
		r = &smartRead{}
		s.reads[path] = r
	}
	r.running = now
	s.mu.Unlock()
	l, err := read(path, page)
	key := ""
	if err == nil {
		key = serial(path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r.running = time.Time{}
	if err != nil {
		r.health.SMARTError = smartError(err)
		return
	}
	h := ops.DiskHealth{CriticalWarning: l.warning, WearPercent: l.wear, TemperatureK: l.kelvin, WrittenBytes: l.written, MediaErrors: l.media}
	ss := s.samples[key]
	grew := len(ss) == 0 || now.Sub(ss[len(ss)-1].At) >= time.Hour
	if grew {
		ss = append(ss, smartSample{now, l.written, l.media})
	}
	base := 0
	for i, x := range ss {
		if now.Sub(x.At) >= 24*time.Hour {
			base = i
		}
	}
	ss = ss[base:]
	s.samples[key] = ss
	h.MediaErrorsDay = l.media - min(ss[0].Media, l.media)
	if span := now.Sub(ss[0].At); span >= time.Hour {
		h.WrittenDayBytes = uint64(float64(l.written-min(ss[0].Written, l.written)) * float64(24*time.Hour) / float64(span))
	}
	r.health, r.at = h, now
	if grew {
		s.save(now)
	}
}

// save writes the samples of the drives sampled within the last day to s.file, called with s.mu held.
func (s *smart) save(now time.Time) {
	if s.file == "" {
		return
	}
	for k, ss := range s.samples {
		if now.Sub(ss[len(ss)-1].At) >= 24*time.Hour {
			delete(s.samples, k)
		}
	}
	b, err := json.Marshal(s.samples)
	if err == nil {
		tmp := s.file + ".tmp"
		if err = os.MkdirAll(filepath.Dir(tmp), 0o755); err == nil {
			err = os.WriteFile(tmp, b, 0o644)
		}
		if err == nil {
			err = os.Rename(tmp, s.file)
		}
	}
	if err != nil {
		log.Printf("smart: %v", err)
	}
}

// fill sets h's SMART fields from path's last good read at now, with its age, and why the last
// read failed: "timeout" while a read has run past smartTimeout, "not read yet" before any.
func (s *smart) fill(path string, now time.Time, h *ops.DiskHealth) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.reads[path]
	if r == nil {
		h.SMARTError = "not read yet"
		return
	}
	h.CriticalWarning, h.WearPercent, h.WrittenBytes, h.MediaErrors = r.health.CriticalWarning, r.health.WearPercent, r.health.WrittenBytes, r.health.MediaErrors
	h.MediaErrorsDay, h.WrittenDayBytes, h.SMARTError, h.TemperatureK = r.health.MediaErrorsDay, r.health.WrittenDayBytes, r.health.SMARTError, r.health.TemperatureK
	if !r.at.IsZero() {
		h.SMARTAgeUs = core.Tick(now.Sub(r.at) / time.Microsecond)
	} else if h.SMARTError == "" {
		h.SMARTError = "not read yet"
	}
	if !r.running.IsZero() && now.Sub(r.running) > smartTimeout {
		h.SMARTError = "timeout"
	}
}
