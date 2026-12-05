package main

import (
	"strings"
	"testing"
	"time"
)

const fleetFile = `# name cores mem reserve policy reach
mac   12 52 0 always      local
sys2   8 20 1 always      ssh -i ~/.ssh/key -o IdentitiesOnly=yes claude@box   # capped at 8 of 12
lap    8  8 0 22:00-07:00 ssh lap
lent   4  8 0 idle-only   ssh lent
`

func TestTheFleetFileParses(t *testing.T) {
	hosts, err := parseHosts(strings.NewReader(fleetFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 4 || hosts[0].ssh != nil || hosts[1].reserve != 1 || hosts[2].policy != "22:00-07:00" ||
		strings.Join(hosts[1].ssh, " ") != "ssh -i ~/.ssh/key -o IdentitiesOnly=yes claude@box" || hosts[3].memGB != 8 {
		t.Fatalf("parsed %+v", hosts)
	}
	for _, bad := range []string{
		"a 4 8 0 always",
		"a four 8 0 always local",
		"a 4 8 0 nights local",
		"a 4 8 0 22:00-7 local",
		"a 4 8 0 always rsh a",
		"a 4 8 0 always local\na 2 4 0 always local",
	} {
		if _, err := parseHosts(strings.NewReader(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func at(hhmm string) time.Time {
	t, _ := time.Parse("15:04", hhmm)
	return t
}

func TestIdleCoresFollowLoadResAndPolicy(t *testing.T) {
	hosts, err := parseHosts(strings.NewReader(fleetFile))
	if err != nil {
		t.Fatal(err)
	}
	mac, sys2, lap, lent := hosts[0], hosts[1], hosts[2], hosts[3]
	resLs := func(lines ...string) probe {
		p, err := parseProbe("arch arm64\n" + strings.Join(lines, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	linux := func(nproc, load, mem string, extra ...string) probe {
		p, err := parseProbe(strings.Join(append([]string{"arch x86_64", "nproc " + nproc, "load " + load, "mem " + mem}, extra...), "\n"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		name  string
		h     host
		p     probe
		now   string
		cores int
		mem   float64
		why   string
	}{
		{"the box caps the cores and keeps its reserve", sys2, linux("12", "1.24", "26.9"), "12:00", 7, 20, ""},
		{"load takes cores", sys2, linux("12", "6.5", "26.9"), "12:00", 4, 20, ""},
		{"a busy box", sys2, linux("12", "11.2", "26.9"), "12:00", 0, 0, "no idle core"},
		{"boxrun holds the lock", sys2, linux("12", "0.1", "26.9", "lock"), "12:00", 0, 0, "a boxrun run holds the heavy lock"},
		{"in the window", lap, linux("14", "0.3", "6.5"), "23:30", 8, 6.5, ""},
		{"past midnight", lap, linux("14", "0.3", "6.5"), "03:00", 8, 6.5, ""},
		{"by day", lap, linux("14", "0.3", "6.5"), "07:00", 0, 0, "outside 22:00-07:00"},
		{"an idle lent machine", lent, linux("8", "0.4", "12"), "12:00", 4, 8, ""},
		{"its owner is back", lent, linux("8", "1.5", "12"), "12:00", 0, 0, "in use, and its policy is idle-only"},
		{"res leaves free", mac, resLs(
			"res capacity 12 cpu 52 GB; running 9 cpu 26 GB; free 3 cpu 26 GB",
			"res running     1 cpu    16 GB   428m  pid 53405  rock-solid: lima rs-test",
			"res running     8 cpu     10 GB     1m  pid 86763  rock-solid ciroute: lint"), "12:00", 3, 26, ""},
		{"the fleet's own request is not an agent", mac, resLs(
			"res capacity 12 cpu 52 GB; running 0 cpu 0 GB; free 12 cpu 52 GB",
			"res waiting     4 cpu     6 GB     0m  pid 1  rock-solid fleet: range 1073741824 part 0/8"), "12:00", 12, 52, ""},
		{"an agent waits in res", mac, resLs(
			"res capacity 12 cpu 52 GB; running 2 cpu 6 GB; free 10 cpu 46 GB",
			"res running     2 cpu     6 GB     5m  pid 2  rock-solid a: lint",
			"res waiting     4 cpu     6 GB     0m  pid 3  rock-solid b: models"), "12:00", 0, 0, "1 waiting in res"},
	}
	for _, c := range cases {
		cores, mem, why := idle(c.h, c.p, at(c.now))
		if cores != c.cores || mem != c.mem || why != c.why {
			t.Errorf("%s: idle is %d cores %g GB %q, not %d %g %q", c.name, cores, mem, why, c.cores, c.mem, c.why)
		}
	}
	if why := yield(lap, linux("14", "9", "2"), at("07:00")); why != "outside 22:00-07:00" {
		t.Errorf("a chunk on the laptop at 07:00 yields for %q", why)
	}
	if why := yield(sys2, linux("12", "9", "2"), at("12:00")); why != "" {
		t.Errorf("a chunk whose own load fills the box yields for %q", why)
	}
	if got := jobs(8, 6.5); got != 3 {
		t.Errorf("6.5 GB runs %d processes, not 3", got)
	}
	if got := jobs(7, 20); got != 7 {
		t.Errorf("7 cores and 20 GB run %d processes, not 7", got)
	}
}

func TestSeedHoursCountRecordedChunksByDayAndWeek(t *testing.T) {
	log := chunkLogHeader + `
2026-12-04T10:00:00Z	sys2	abc	1073741824	8	6	1200	ok
2026-12-05T10:00:00Z	sys2	abc	1073741832	8	6	600	fail
2026-12-05T11:00:00Z	sys2	abc	1073741840	8	6	600	killed
2026-12-05T11:00:00Z	mac	abc	1073741848	4	3	1200	ok
2026-11-30T11:00:00Z	mac	abc	1073741852	4	3	1200	ok
`
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	week := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	h, err := seedHours(strings.NewReader(log), day, week)
	if err != nil {
		t.Fatal(err)
	}
	if s := h["sys2"]; s[0] != 1 || s[1] != 3 {
		t.Errorf("sys2 has %v seed-hours, not 1 today and 3 this week", s)
	}
	if m := h["mac"]; m[0] != 1 || m[1] != 2 {
		t.Errorf("mac has %v seed-hours, not 1 today and 2 this week", m)
	}
}
