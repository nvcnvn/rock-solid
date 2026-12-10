package node

import "testing"

// BenchmarkDeviceDueWhenNoneIsDue is the check the device loop makes after every event for a job
// to hand out, on a device with none due: it must not allocate.
func BenchmarkDeviceDueWhenNoneIsDue(b *testing.B) {
	r := writingDevice(b)
	for i := range 20 {
		r.write(uint64(i) + 1)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := r.d.Due(&r.ctx); ok {
			b.Fatal("a job was due")
		}
	}
	if n := testing.AllocsPerRun(100, func() { r.d.Due(&r.ctx) }); n != 0 {
		b.Errorf("Due allocates %v times when no job is due", n)
	}
}
