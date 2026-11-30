// Command vbench measures what the RDMA spike's questions 2 and 3 ask: the cost of one call into
// libibverbs from Go (purego, and cgo when built with it), and a 64-byte SEND ping-pong between
// two QPs of one Soft-RoCE device, busy-polled and in event mode on the completion channel's fd
// in epoll: latency, CPU and Go heap allocations per round trip.
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/spikes/rdma/cgopoll"
	"github.com/nvcnvn/rock-solid/spikes/rdma/verbs"
)

func must(err error) {
	if err != nil {
		fmt.Println("[FAIL]", err)
		os.Exit(1)
	}
}

func cpu() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func mallocs() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Mallocs
}

func main() {
	n := flag.Int("n", 20000, "round trips per mode")
	size := flag.Int("size", 64, "message bytes")
	flag.Parse()
	runtime.LockOSThread()
	t0 := time.Now()
	err := verbs.Load()
	fmt.Printf("[%s] load libibverbs: %v (%v)\n", ok(err == nil), err, time.Since(t0))
	if err != nil {
		fmt.Println("transport = TCP")
		return
	}
	d, err := verbs.OpenFirst()
	if err != nil {
		fmt.Println("[OK ] no usable device:", err, "-> transport = TCP")
		return
	}
	fmt.Printf("[OK ] device %s port %d gid index %d mtu enum %d cgo=%v\n", d.Name, d.Port, d.GIDIndex, d.MTU, cgopoll.Have)

	a, err := verbs.NewArena(1 << 20)
	must(err)
	ch, err := d.NewChannel()
	must(err)
	cq, err := d.NewCQ(1024, ch)
	must(err)
	wcs := a.Take(16 * verbs.WCSize)

	calls := 2_000_000
	for _, way := range []struct {
		name string
		poll func(uintptr, int) int
	}{{"purego.SyscallN", cq.PollPurego}, {"own trampoline", cq.Poll}} {
		m0, t := mallocs(), time.Now()
		for range calls {
			way.poll(wcs, 16)
		}
		pd := time.Since(t)
		fmt.Printf("[OK ] poll_cq on an empty CQ via %s: %.1f ns/call, %d allocs in %d calls\n", way.name, float64(pd.Nanoseconds())/float64(calls), mallocs()-m0, calls)
	}
	if cgopoll.Have {
		f, p := cq.PollFn()
		m0, t := mallocs(), time.Now()
		for range calls {
			cgopoll.Poll(f, p, 16, wcs)
		}
		cd := time.Since(t)
		fmt.Printf("[OK ] poll_cq on an empty CQ via cgo: %.1f ns/call, %d allocs in %d calls\n", float64(cd.Nanoseconds())/float64(calls), mallocs()-m0, calls)
	}

	buf, err := unix.Mmap(-1, 0, 4<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	must(err)
	t := time.Now()
	mr, err := d.RegMR(buf, verbs.AccessLocalWrite)
	fmt.Printf("[%s] reg_mr 4 MiB: %v (%v)\n", ok(err == nil), err, time.Since(t))
	must(err)

	qa, err := d.NewQP(a, cq, 64, 64, 1)
	must(err)
	qb, err := d.NewQP(a, cq, 64, 64, 1)
	must(err)
	must(qa.Connect(100, verbs.Remote{QPN: qb.Num, PSN: 200, GID: d.GID}))
	must(qb.Connect(200, verbs.Remote{QPN: qa.Num, PSN: 100, GID: d.GID}))

	sge, swr := a.Take(verbs.SGESize), a.Take(verbs.SendWRSize)
	rsge, rwr := a.Take(verbs.SGESize), a.Take(verbs.RecvWRSize)
	base := uint64(verbs.Addr(buf))
	post := func(q *verbs.QP, to uint64) {
		verbs.SetRecvWR(rwr, rsge, 1, 0, base+to, uint32(*size), mr.Lkey)
		must(q.PostRecv(rwr))
	}
	send := func(q *verbs.QP, from uint64) {
		verbs.SetSendWR(swr, sge, 2, 0, base+from, uint32(*size), mr.Lkey, verbs.OpSend, verbs.FlagSignaled, 0)
		must(q.PostSend(swr))
	}
	ep, err := unix.EpollCreate1(0)
	must(err)
	must(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, ch.Fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(ch.Fd)}))
	evs := make([]unix.EpollEvent, 4)
	sleeps := 0

	// wait collects k completions, every one successful, busy polling or sleeping in epoll.
	wait := func(k int, event bool) {
		for k > 0 {
			got := cq.Poll(wcs, 16)
			for i := range got {
				if wc := verbs.ReadWC(wcs, i); wc.Status != 0 {
					must(fmt.Errorf("completion %+v", wc))
				}
			}
			k -= got
			if k == 0 || got > 0 || !event {
				continue
			}
			must(cq.Arm())
			if got = cq.Poll(wcs, 16); got > 0 {
				k -= got
				continue
			}
			sleeps++
			for {
				_, err := unix.EpollWait(ep, evs, -1)
				if err != unix.EINTR {
					break
				}
			}
			cq.Events(ch)
		}
	}
	for _, event := range []bool{false, true} {
		mode := "poll "
		if event {
			mode = "event"
		}
		lat := make([]time.Duration, *n)
		post(qb, 1<<20)
		post(qa, 2<<20)
		sleeps = 0
		m0, c0, w0 := mallocs(), cpu(), time.Now()
		for i := range *n {
			t := time.Now()
			send(qa, 0)
			wait(2, event) // a's send, b's receive
			post(qb, 1<<20)
			send(qb, 1<<20)
			wait(2, event) // b's send, a's receive
			post(qa, 2<<20)
			lat[i] = time.Since(t)
		}
		wall, used, allocs := time.Since(w0), cpu()-c0, mallocs()-m0
		slices.Sort(lat)
		fmt.Printf("[OK ] %s %dB round trip: p50 %.1f µs p99 %.1f µs, CPU %.1f µs per round trip (%.0f%% of wall), %d allocs in %d round trips, %d sleeps in epoll\n",
			mode, *size, us(lat[len(lat)/2]), us(lat[len(lat)*99/100]), us(used)/float64(*n), 100*used.Seconds()/wall.Seconds(), allocs, *n, sleeps)
		// fresh QPs, without the receives left posted, for the next mode
		qa.Destroy()
		qb.Destroy()
		qa, err = d.NewQP(a, cq, 64, 64, 1)
		must(err)
		qb, err = d.NewQP(a, cq, 64, 64, 1)
		must(err)
		must(qa.Connect(100, verbs.Remote{QPN: qb.Num, PSN: 200, GID: d.GID}))
		must(qb.Connect(200, verbs.Remote{QPN: qa.Num, PSN: 100, GID: d.GID}))
		for cq.Poll(wcs, 16) > 0 {
		}
	}
}

func us(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1000 }

func ok(b bool) string {
	if b {
		return "OK "
	}
	return "FAIL"
}
