package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Through the kernel, files unlinked after an export are freed, the node is killed and the cluster
// restored: each file that then reads other bytes than at the export is on the list -disks prints.
func TestEveryFileThatLostDataIsListedByTheRestore(t *testing.T) {
	r := newRestoreRun(t)
	files := filesOf(map[string]int{"kept": 5000, "small": 5000, "d/big": 3*core.ChunkSize + 12345, "d/one": core.ChunkSize})
	r.write(files)
	path := r.export()
	for _, name := range []string{"small", "d/big", "d/one"} {
		if err := os.Remove(filepath.Join(r.mnt, name)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Second)
	said := r.restore(path)
	if strings.Contains(said, "not read here") {
		t.Errorf("the cluster's one disk counts as not read:\n%s", said)
	}
	r.mountClient()
	lost := 0
	for name, data := range files {
		got, err := os.ReadFile(filepath.Join(r.mnt, name))
		if err == nil && bytes.Equal(got, data) {
			continue
		}
		lost++
		if !strings.Contains(said, "/"+name+": ") {
			t.Errorf("%s reads %d bytes that are not its own (%v) and is not listed", name, len(got), err)
		}
	}
	if lost == 0 {
		t.Fatal("no file lost data: the test proves nothing")
	}
}
