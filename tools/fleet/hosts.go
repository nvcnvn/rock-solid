package main

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// host is one line of what scripts/dev/env.sh fleet makes of the list of machines: name, the cores and GB of memory the fleet may take there at
// most, cores always left to its owner, its policy and how to reach it ("local" or an ssh command).
type host struct {
	name    string
	cores   int
	memGB   float64
	reserve int
	policy  string
	ssh     []string
}

func parseHosts(r io.Reader) ([]host, error) {
	var hosts []host
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 6 {
			return nil, fmt.Errorf("fleet list line %d: want name cores mem-gb reserve policy ssh..., got %q", n, line)
		}
		h := host{name: f[0], policy: f[4]}
		var err error
		h.cores, err = strconv.Atoi(f[1])
		if err == nil {
			h.memGB, err = strconv.ParseFloat(f[2], 64)
		}
		if err == nil {
			h.reserve, err = strconv.Atoi(f[3])
		}
		if err == nil && h.policy != "always" && h.policy != "idle-only" {
			_, err = window(h.policy, time.Time{})
		}
		if err != nil {
			return nil, fmt.Errorf("fleet list line %d: %v", n, err)
		}
		switch {
		case len(f) == 6 && f[5] == "local":
		case f[5] == "ssh" && len(f) > 6:
			h.ssh = f[5:]
		default:
			return nil, fmt.Errorf("fleet list line %d: reach a host by \"local\" or an ssh command, not %q", n, strings.Join(f[5:], " "))
		}
		for _, o := range hosts {
			if o.name == h.name {
				return nil, fmt.Errorf("fleet list line %d: host %s twice", n, h.name)
			}
		}
		hosts = append(hosts, h)
	}
	return hosts, sc.Err()
}

// window reports whether now falls in the policy "HH:MM-HH:MM", in the fleet's local time; a window
// may span midnight.
func window(policy string, now time.Time) (bool, error) {
	from, to, ok := strings.Cut(policy, "-")
	a, err1 := time.Parse("15:04", from)
	b, err2 := time.Parse("15:04", to)
	if !ok || err1 != nil || err2 != nil {
		return false, fmt.Errorf("policy %q is not always, idle-only or HH:MM-HH:MM", policy)
	}
	m := now.Hour()*60 + now.Minute()
	lo, hi := a.Hour()*60+a.Minute(), b.Hour()*60+b.Minute()
	if lo <= hi {
		return lo <= m && m < hi, nil
	}
	return m >= lo || m < hi, nil
}

// probe is what a host says of itself each minute: on Linux its threads, 1-minute load, available
// memory and whether a boxrun run holds its heavy lock; on the Mac what the resource ledger (res)
// leaves free; and the state of the fleet's chunk there, if any.
type probe struct {
	arch                 string
	nproc                int
	load, memGB          float64
	lock                 bool
	res                  bool
	resCPU, resMem       float64
	resWaiting, resOther int
	exit                 string
	meta, alive          bool
}

// fleetName starts the name of every reservation the fleet makes in res.
const fleetName = "rock-solid fleet:"

func parseProbe(s string) (probe, error) {
	var p probe
	var err error
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "arch":
			p.arch = val
		case "nproc":
			p.nproc, err = strconv.Atoi(val)
		case "load":
			p.load, err = strconv.ParseFloat(val, 64)
		case "mem":
			p.memGB, err = strconv.ParseFloat(val, 64)
		case "lock":
			p.lock = true
		case "exit":
			p.exit = val
		case "meta":
			p.meta = true
		case "alive":
			p.alive = true
		case "res":
			p.res = true
			err = p.resLine(val)
		}
		if err != nil {
			return p, fmt.Errorf("probe line %q: %v", line, err)
		}
	}
	if !p.res && p.nproc == 0 {
		return p, fmt.Errorf("probe said neither its threads nor res: %q", s)
	}
	return p, nil
}

// resLine reads a line of `res ls`: the capacity line, or a request of another session or the fleet.
func (p *probe) resLine(l string) error {
	if strings.HasPrefix(l, "capacity ") {
		var c, m, uc, um float64
		_, err := fmt.Sscanf(l, "capacity %g cpu %g GB; running %g cpu %g GB;", &c, &m, &uc, &um)
		p.resCPU += c - uc
		p.resMem += m - um
		return err
	}
	f := strings.Fields(l)
	if len(f) < 9 {
		return fmt.Errorf("not a res request")
	}
	if strings.HasPrefix(strings.Join(f[8:], " "), fleetName) {
		return nil
	}
	cpu, err := strconv.ParseFloat(f[1], 64)
	if err != nil {
		return err
	}
	mem, err := strconv.ParseFloat(f[3], 64)
	if err != nil {
		return err
	}
	p.resOther++
	if f[0] == "waiting" {
		p.resWaiting++
		p.resCPU -= cpu
		p.resMem -= mem
	}
	return nil
}

// idle is the cores and memory the fleet may take on h now, or why it takes none. Linux counts the
// threads less the 1-minute load; the Mac what res leaves free after every waiting request, so the
// fleet never queues ahead of an agent.
func idle(h host, p probe, now time.Time) (cores int, memGB float64, why string) {
	if why := yield(h, p, now); why != "" {
		return 0, 0, why
	}
	free, mem := float64(p.nproc)-math.Ceil(p.load), p.memGB
	inUse := p.load >= 1
	if p.res {
		free, mem, inUse = math.Floor(p.resCPU), p.resMem, p.resOther > 0
	}
	if h.policy == "idle-only" && inUse {
		return 0, 0, "in use, and its policy is idle-only"
	}
	cores = min(h.cores, int(free)) - h.reserve
	if cores < 1 {
		return 0, 0, "no idle core"
	}
	return cores, min(h.memGB, mem), ""
}

// jobs is the seeds.sh processes a chunk runs on cores and memGB: each test process is held near
// 1 GiB (GOMEMLIMIT), sized as the night lane sizes its runner.
func jobs(cores int, memGB float64) int {
	return min(cores, int((memGB-2)*2/3))
}

// yield is why the fleet must give h back now, ending its chunk there if one runs: its window
// closed, an agent's boxrun run holds the heavy lock, or an agent waits in res.
func yield(h host, p probe, now time.Time) string {
	if open, err := window(h.policy, now); err == nil && !open {
		return "outside " + h.policy
	}
	if p.lock {
		return "a boxrun run holds the heavy lock"
	}
	if p.resWaiting > 0 {
		return fmt.Sprintf("%d waiting in res", p.resWaiting)
	}
	return ""
}
