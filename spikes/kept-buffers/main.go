// Kept: what a write-back buffer in memory another process holds costs per write, and what a kill -9 leaves of it.
package main

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	area   = 32 << 20 // a mount's write-back share
	slot   = 128      // one copy of an entry; an entry is two
	fields = 96       // its bytes under the checksum
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func memfd(size int) int {
	name := []byte("kept\x00")
	nr := uintptr(319)
	if runtime.GOARCH == "arm64" {
		nr = 279
	}
	fd, _, e := syscall.Syscall(nr, uintptr(unsafe.Pointer(&name[0])), 0, 0)
	if e != 0 {
		panic(e)
	}
	must(syscall.Ftruncate(int(fd), int64(size)))
	return int(fd)
}

func shared(fd, size int) []byte {
	b, err := syscall.Mmap(fd, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	must(err)
	return b
}

func touch(b []byte) {
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
}

// setEntry writes an entry's next copy beside the last: eleven fields, their checksum, then its number, atomically and last.
func setEntry(e []byte, seq, id, at, n uint64, sum uint32) {
	s := e[(seq%2)*slot:][:slot:slot]
	le := binary.LittleEndian
	for i, v := range [...]uint64{id, 7, at, n, at, at + n, at + n, 1, 2, uint64(sum), 3} {
		le.PutUint64(s[8+8*i:], v)
	}
	le.PutUint32(s[fields:], crc32.Update(uint32(seq), castagnoli, s[8:fields]))
	atomic.StoreUint64((*uint64)(unsafe.Pointer(&s[0])), seq)
}

// entry is the number of the newest whole copy's write, and whether a copy was not whole.
func entry(e []byte) (id uint64, torn bool) {
	var best uint64
	for i := range 2 {
		s := e[i*slot:][:slot]
		seq := binary.LittleEndian.Uint64(s)
		if crc32.Update(uint32(seq), castagnoli, s[8:fields]) != binary.LittleEndian.Uint32(s[fields:]) {
			torn = true
			continue
		}
		if seq >= best {
			best, id = seq, binary.LittleEndian.Uint64(s[8:])
		}
	}
	return id, torn
}

func costs() {
	anon, err := syscall.Mmap(-1, 0, area, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	must(err)
	touch(anon)
	fd := memfd(area)
	t := time.Now()
	kept := shared(fd, area)
	touch(kept)
	fmt.Printf("C0   first touch of a 32 MiB shared mapping: %.1f ms, %.2f µs a page\n", time.Since(t).Seconds()*1e3, time.Since(t).Seconds()*1e6/(area/4096))
	ents := shared(memfd(1<<20), 1<<20)
	touch(ents)
	state := make([]byte, 100*41+100) // a state of 100 open files, as AppendState lays it out
	sfd := memfd(1 << 20)
	frame := make([]byte, 128<<10)
	for i := range frame {
		frame[i] = byte(i * 7)
	}
	var seq uint64
	cases := []struct {
		id, what string
		run      func(at, n int)
	}{
		{"C1", "copy, private memory (today)", func(at, n int) { copy(anon[at:at+n], frame[:n]) }},
		{"C2", "copy, shared mapping", func(at, n int) { copy(kept[at:at+n], frame[:n]) }},
		{"C3", "C2 and an entry", func(at, n int) {
			copy(kept[at:at+n], frame[:n])
			seq++
			setEntry(ents[(seq/64%64)*2*slot:], seq, seq, uint64(at), uint64(n), 0)
		}},
		{"C4", "C3 and a checksum of the bytes", func(at, n int) {
			copy(kept[at:at+n], frame[:n])
			seq++
			setEntry(ents[(seq/64%64)*2*slot:], seq, seq, uint64(at), uint64(n), crc32.Checksum(frame[:n], castagnoli))
		}},
		{"C5", "C2 and the whole state rewritten", func(at, n int) {
			copy(kept[at:at+n], frame[:n])
			binary.LittleEndian.PutUint32(state[len(state)-4:], crc32.Checksum(state[:len(state)-4], castagnoli))
			_, err := syscall.Pwrite(sfd, state, 0)
			must(err)
		}},
		{"C6", "C3, the bytes by pwrite", func(at, n int) {
			_, err := syscall.Pwrite(fd, frame[:n], int64(at))
			must(err)
			seq++
			setEntry(ents[(seq/64%64)*2*slot:], seq, seq, uint64(at), uint64(n), 0)
		}},
		{"C7", "an entry alone", func(at, n int) {
			seq++
			setEntry(ents[(seq/64%64)*2*slot:], seq, seq, uint64(at), uint64(n), 0)
		}},
	}
	for _, n := range []int{4 << 10, 128 << 10} {
		got := make([][]float64, len(cases))
		for range 9 {
			for i, c := range cases {
				ops, at := 0, 0
				t := time.Now()
				for time.Since(t) < 100*time.Millisecond {
					for range 64 {
						c.run(at, n)
						if at += n; at == area {
							at = 0
						}
					}
					ops += 64
				}
				got[i] = append(got[i], float64(time.Since(t).Nanoseconds())/float64(ops))
			}
		}
		for i, c := range cases {
			slices.Sort(got[i])
			fmt.Printf("%s %4d KiB  %-34s median %8.0f ns  (%.0f to %.0f)\n", c.id, n>>10, c.what, got[i][4], got[i][0], got[i][8])
		}
	}
}

const (
	threads = 2
	bytesN  = 128 << 10
	part    = bytesN + 4096
)

// write is the process that is killed: each thread changes its buffer in place with write id's words, sets its entry, then
// answers on its pipe. Descriptor 3 is the memory, 4 on the pipes. planted sets the entry first.
func write(planted bool) {
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	must(syscall.FcntlFlock(3, syscall.F_SETLK, &lk))
	mem := shared(3, threads*part)
	for th := range threads {
		go func() {
			runtime.LockOSThread()
			b, e := mem[th*part:][:bytesN], mem[th*part+bytesN:]
			src, ans := make([]byte, bytesN), make([]byte, 8)
			for id := uint64(1); ; id++ {
				for i := 0; i < bytesN; i += 8 {
					binary.LittleEndian.PutUint64(src[i:], id)
				}
				if planted {
					setEntry(e, id, id, 0, bytesN, 0)
				}
				copy(b, src)
				if !planted {
					setEntry(e, id, id, 0, bytesN, 0)
				}
				binary.LittleEndian.PutUint64(ans, id)
				_, err := syscall.Write(4+th, ans)
				must(err)
			}
		}()
	}
	select {}
}

func kills(name string, planted bool, runs int) bool {
	var lost, early, mixed, torn, strange, held, free, answers int
	for range runs {
		fd := memfd(threads * part)
		mem := shared(fd, threads*part)
		var pipes [threads][2]int
		files := []*os.File{os.NewFile(uintptr(fd), "mem")}
		for th := range threads {
			must(syscall.Pipe2(pipes[th][:], syscall.O_CLOEXEC))
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, uintptr(pipes[th][1]), 1031, 1<<20) // F_SETPIPE_SZ
			files = append(files, os.NewFile(uintptr(pipes[th][1]), "ans"))
		}
		c := exec.Command("/proc/self/exe", "write", fmt.Sprint(planted))
		c.ExtraFiles = files
		c.Stderr = os.Stderr
		must(c.Start())
		first := make([]byte, 8)
		_, err := syscall.Read(pipes[0][0], first)
		must(err)
		lk := syscall.Flock_t{Type: syscall.F_WRLCK}
		if err := syscall.FcntlFlock(uintptr(fd), syscall.F_SETLK, &lk); err == syscall.EAGAIN || err == syscall.EACCES {
			held++
		}
		time.Sleep(time.Duration(rand.IntN(2000)) * time.Microsecond)
		must(c.Process.Kill())
		_ = c.Wait()
		if syscall.FcntlFlock(uintptr(fd), syscall.F_SETLK, &lk) == nil {
			free++
		}
		for th := range threads {
			files[1+th].Close()
			var last uint64
			if th == 0 {
				last = binary.LittleEndian.Uint64(first)
			}
			buf := make([]byte, 1<<20)
			for {
				n, err := syscall.Read(pipes[th][0], buf)
				must(err)
				if n == 0 {
					break
				}
				last = binary.LittleEndian.Uint64(buf[n-8:])
			}
			syscall.Close(pipes[th][0])
			answers += int(last)
			id, t := entry(mem[th*part+bytesN:])
			lo, hi := ^uint64(0), uint64(0)
			for i := 0; i < bytesN; i += 8 {
				w := binary.LittleEndian.Uint64(mem[th*part+i:])
				lo, hi = min(lo, w), max(hi, w)
			}
			if t {
				torn++
			}
			if lo != hi {
				mixed++
			}
			if id < last || lo < last {
				lost++
			}
			if lo < id {
				early++
			}
			if hi > lo+1 || id > last+1 {
				strange++
			}
		}
		must(syscall.Munmap(mem))
		files[0].Close()
	}
	fmt.Printf("%s  %d kills, %d threads, %d answered writes: %d answered write lost, %d entry before its bytes, %d copy half done, %d entry copy half written, %d other; lock held %d, free after %d\n",
		name, runs, threads, answers, lost, early, mixed, torn, strange, held, free)
	return lost == 0 && early == 0 && strange == 0 && held == runs && free == runs
}

func verdict(ok bool, what string) {
	s := "[OK ]"
	if !ok {
		s = "[FAIL]"
	}
	fmt.Println(s, what)
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "write" {
		write(os.Args[2] == "true")
	}
	var u syscall.Utsname
	must(syscall.Uname(&u))
	var rel []byte
	for _, c := range u.Release {
		if c != 0 {
			rel = append(rel, byte(c))
		}
	}
	cpu := "?"
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for l := range strings.Lines(string(b)) {
			if strings.HasPrefix(l, "model name") {
				cpu = strings.TrimSpace(l[strings.Index(l, ":")+1:])
				break
			}
		}
	}
	fmt.Printf("Linux %s, %s, %s/%s, %d CPUs, %s, %s\n", rel, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), cpu, time.Now().UTC().Format("2006-01-02"))
	costs()
	verdict(kills("K1", false, 1500), "K1 bytes, entry, answer: want no answered write lost, no entry before its bytes, the lock held until the kill")
	verdict(!kills("K2", true, 500), "K2 planted, entry before bytes: want it found")
}
