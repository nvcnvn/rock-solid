package ops

import (
	"fmt"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Flicker is how a disk stands against its pool's flicker_limit: the times within WindowUs, or once out of use until it went out, it was
// marked down by its own doing, a stall, a failed log or slowness, and the limit, 0 for never, that takes it out of use.
type Flicker struct {
	Count    uint32    `json:"count"`
	Limit    uint32    `json:"limit"`
	WindowUs core.Tick `json:"window_us"`
	// Out is set while the disk is out of use until an operator takes it back, since OutAgeUs; Kept is why it would stay in use at its limit, "min_live" or "pool".
	Out      bool      `json:"out"`
	OutAgeUs core.Tick `json:"out_age_us,omitempty"`
	Kept     string    `json:"kept,omitempty" name:"no"`
	// Nowhere is set while some PG of the disk has no other disk to refill on.
	Nowhere bool `json:"nowhere,omitempty"`
}

// warned reports whether an operator is told of f.
func (f *Flicker) warned() bool {
	return f.Out || f.Count >= chunkstore.WarnFlickers || f.Limit > 0 && f.Count >= f.Limit
}

// flickers appends the item of each disk that flickers or is out of use for it.
func (st *Status) flickers() {
	for i := range st.Disks {
		d := &st.Disks[i]
		if f := &d.Flicker; f.warned() {
			rule := "flickering_disk"
			if f.Out {
				rule = "disk_out"
			}
			st.Now = append(st.Now, item(rule, fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), st.flickerText(d)), explainDisk(d.Disk)))
		}
	}
}

// flickerText is disk d's flickers, what happens at the limit, and once it is out what to do.
func (st *Status) flickerText(d *DiskStatus) string {
	f := &d.Flicker
	span := func(us core.Tick) string {
		return strings.TrimSuffix((time.Duration(us) * time.Microsecond).Round(time.Second).String(), "0m0s")
	}
	short := ""
	if f.Nowhere {
		short = fmt.Sprintf("; no other disk can take its data, which has %s until it is replaced or taken back", count(st.copiesWithout(d.Disk), "copy"))
	}
	back := fmt.Sprintf("rock-solid disk undrain %d", d.Disk)
	if f.Out {
		return fmt.Sprintf("is out of use: it was taken out %s ago, after it stalled, failed or turned slow %d times. Its data is kept%s. Replace the drive, or if it is good again take it back: %s", span(f.OutAgeUs), f.Count, short, back)
	}
	s := fmt.Sprintf("stalled, failed or turned slow %d times in %s", f.Count, span(f.WindowUs))
	switch {
	case f.Limit == 0:
		return s + "; flicker_limit is 0, so it is never taken out of use"
	case f.Kept == chunkstore.KeptMinLive:
		return s + fmt.Sprintf("; its limit is %d, but it stays in use while a PG would go below min_live without it", f.Limit)
	case f.Kept == chunkstore.KeptShared:
		return s + fmt.Sprintf("; its limit is %d, but it stays in use while more than half its pool's disks flicker: look for what they share", f.Limit)
	case f.Count >= f.Limit:
		return s + fmt.Sprintf("; at its next one, past its limit of %d, it is taken out of use until %s%s", f.Limit, back, short)
	}
	return s + fmt.Sprintf("; at %d it is taken out of use until %s%s", f.Limit, back, short)
}

// copiesWithout is the fewest members a PG of disk has beside it.
func (st *Status) copiesWithout(disk uint32) int {
	n := -1
	for _, p := range st.PGs {
		on := 0
		for _, m := range p.Members {
			if m.Disk == disk {
				on = 1
			}
		}
		if k := len(p.Members) - on; on == 1 && (n < 0 || k < n) {
			n = k
		}
	}
	return max(n, 0)
}

// flickerMetrics is each disk that flickered, with its limit, and whether it is out of use.
func (st *Status) flickerMetrics(b *strings.Builder) {
	b.WriteString("# HELP rock_solid_disk_flickers Times within flicker_window the disk stalled, failed or turned slow by itself, or once out of use until it went out; limit is the count that takes it out of use, 0 for never.\n")
	b.WriteString("# TYPE rock_solid_disk_flickers gauge\n")
	for _, d := range st.Disks {
		if d.Flicker.Count > 0 {
			b.WriteString(fmt.Sprintf("rock_solid_disk_flickers{disk=\"%d\",node=%q,limit=\"%d\"} %d\n", d.Disk, NodeName(d.Node), d.Flicker.Limit, d.Flicker.Count))
		}
	}
	b.WriteString("# HELP rock_solid_disk_out 1 while the disk is out of use for its flickers, until an operator takes it back.\n")
	b.WriteString("# TYPE rock_solid_disk_out gauge\n")
	for _, d := range st.Disks {
		if d.Flicker.Out {
			b.WriteString(fmt.Sprintf("rock_solid_disk_out{disk=\"%d\",node=%q} 1\n", d.Disk, NodeName(d.Node)))
		}
	}
}
