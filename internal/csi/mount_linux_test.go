package csi

import "testing"

// Mounted reads the mount table, so it knows /proc as a mount and a plain directory as none, and
// undoes the table's escapes.
func TestMountedReadsTheMountTable(t *testing.T) {
	if !Mounted("/proc") || Mounted(t.TempDir()) {
		t.Fatalf("/proc mounted %v, a new directory mounted %v", Mounted("/proc"), Mounted(t.TempDir()))
	}
	if got := mountinfoEscapes.Replace(`/a\040b\134c`); got != `/a b\c` {
		t.Fatalf("unescaped %q", got)
	}
}
