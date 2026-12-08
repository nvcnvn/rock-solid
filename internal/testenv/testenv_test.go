package testenv

import "testing"

type outcome struct {
	testing.TB
	got string
}

func (o *outcome) Helper()                        {}
func (o *outcome) Fatalf(format string, _ ...any) { o.got = "fail: " + format }
func (o *outcome) Skipf(format string, _ ...any)  { o.got = "skip: " + format }

func TestAMissingEnvironmentSkipsButFailsUnderCI(t *testing.T) {
	for ci, want := range map[string]string{"": "skip: no %s", "1": "skip: no %s", "true": "fail: no %s (CI=true: the job must provide it)"} {
		t.Setenv("CI", ci)
		o := &outcome{TB: t}
		Skip(o, "no %s", "jar")
		if o.got != want {
			t.Errorf("CI=%q: %q, want %q", ci, o.got, want)
		}
	}
}
