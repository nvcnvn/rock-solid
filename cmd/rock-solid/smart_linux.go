package main

import (
	"encoding/binary"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// smartLog is what the failing predicate and the wear forecast read of an NVMe SMART / Health
// Information log page: the critical warning, the percentage used, data units written in bytes and
// media errors.
type smartLog struct {
	warning, wear  uint8
	written, media uint64
}

// parseSMART decodes log page 02h (NVMe base specification, "SMART / Health Information"): byte 0
// critical warning, byte 5 percentage used, bytes 48-63 data units written in thousands of 512-byte
// units, bytes 160-175 media and data integrity errors; the counters' high halves are left out.
func parseSMART(b []byte) smartLog {
	return smartLog{warning: b[0], wear: b[5], written: binary.LittleEndian.Uint64(b[48:]) * 512_000, media: binary.LittleEndian.Uint64(b[160:])}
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

// smartPage is the log page's buffer, a package variable so the kernel's copy lands where the
// command says: a local array could move with its goroutine's stack before the ioctl.
var smartPage struct {
	sync.Mutex
	b [512]byte
}

// readSMART reads path's SMART log page, failing on a device that is not NVMe.
func readSMART(path string) (smartLog, error) {
	f, err := os.Open(path)
	if err != nil {
		return smartLog{}, err
	}
	defer f.Close()
	smartPage.Lock()
	defer smartPage.Unlock()
	page := &smartPage.b
	cmd := nvmeAdminCmd{opcode: 0x02, nsid: 0xFFFFFFFF, addr: uint64(uintptr(unsafe.Pointer(&page[0]))), dataLen: uint32(len(page)),
		cdw10: uint32(len(page)/4-1)<<16 | 0x02}
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), nvmeIoctlAdminCmd, uintptr(unsafe.Pointer(&cmd))); e != 0 {
		return smartLog{}, e
	}
	return parseSMART(page[:]), nil
}

// smartSample is a device's counters at one time.
type smartSample struct {
	at             time.Time
	written, media uint64
}

// smartHistory keeps each device's counters about once an hour for a day, for their growth over it.
type smartHistory struct {
	mu      sync.Mutex
	samples map[string][]smartSample
	// read stands in for readSMART, nil for it.
	read func(string) (smartLog, error)
}

// fill sets h's SMART fields from path's log page read at now; a device that does not answer leaves them 0.
func (s *smartHistory) fill(path string, now time.Time, h *ops.DiskHealth) {
	read := s.read
	if read == nil {
		read = readSMART
	}
	l, err := read(path)
	if err != nil {
		return
	}
	h.CriticalWarning, h.WearPercent, h.WrittenBytes, h.MediaErrors = l.warning, l.wear, l.written, l.media
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samples == nil {
		s.samples = map[string][]smartSample{}
	}
	ss := s.samples[path]
	if len(ss) == 0 || now.Sub(ss[len(ss)-1].at) >= time.Hour {
		ss = append(ss, smartSample{now, l.written, l.media})
	}
	base := 0
	for i, x := range ss {
		if now.Sub(x.at) >= 24*time.Hour {
			base = i
		}
	}
	ss = ss[base:]
	s.samples[path] = ss
	h.MediaErrorsDay = l.media - min(ss[0].media, l.media)
	if span := now.Sub(ss[0].at); span >= time.Hour {
		h.WrittenDayBytes = uint64(float64(l.written-min(ss[0].written, l.written)) * float64(24*time.Hour) / float64(span))
	}
}
