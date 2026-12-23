package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// Node 3 maps files, closes their descriptors, and stores to them after node 2 truncated them, while
// no purge of the files' metadata group ends (RS_PURGES_STUCK stands in for #418). The RELEASEs of
// the munmaps may wait; every call on node 3 on a file nobody truncated still returns. Needs root
// and RS_FUSE_DIR.
func TestAStuckPurgeBehindReleasesStopsNoOtherFile(t *testing.T) {
	if dir := os.Getenv("RS_STICK_DIR"); dir != "" {
		var from, n int
		_, _ = fmt.Sscan(os.Getenv("RS_STICK"), &from, &n)
		maps := make([][]byte, n)
		for i := range maps {
			m, err := mapped(filepath.Join(dir, fmt.Sprint("cut", from+i)))
			if err != nil || m[0] != 'b' {
				t.Fatal("no page of the file", err)
			}
			maps[i] = m
		}
		fmt.Println("mapped")
		_, _ = os.Stdin.Read(make([]byte, 1))
		for i, m := range maps {
			copy(m, "stored")
			if err := unix.Munmap(m); err != nil {
				t.Fatal(err)
			}
			fmt.Println("unmapped", from+i+1)
		}
		return
	}
	base0 := os.Getenv("RS_FUSE_DIR")
	switch {
	case base0 == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	t.Setenv("RS_PURGES_STUCK", "1")
	var mnts [2]string
	for i := range mnts {
		var err error
		if mnts[i], err = os.MkdirTemp(base0, "mnt"); err != nil {
			t.Fatal(err)
		}
	}
	dir := testDir(t)
	base := freeBase(t, 5)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "stuckrelease-dev")
	device(t, dev, false)
	var outs [2]output
	args := fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", base, ctlGroup)
	startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -device %s -mount 1:%s", args, base+1, dev, mnts[0]), &outs[0])
	client := startNode(t, fmt.Sprintf("-node 3 %s -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s", args, base+3, base+1, mnts[1]), &outs[1])
	t.Cleanup(func() {
		for _, mnt := range mnts {
			_ = unix.Unmount(mnt, unix.MNT_DETACH)
		}
	})
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; it said:\n%s", outs[0].String())
	}
	if code, said := admin(pc, "pool", "2", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if code, said := volume(base, base+1, "-pool", "2", "-size", "1073741824"); code != 0 {
		t.Fatalf("the create exited %d: %s", code, said)
	}
	if !within(60*time.Second, func() bool { return mounted(mnts[0]) && mounted(mnts[1]) }) {
		t.Fatalf("the nodes never mounted; they said:\n%s\n%s", outs[0].String(), outs[1].String())
	}
	there, here := mnts[0], mnts[1]
	page := bytes.Repeat([]byte("before.."), 512)
	total := 0
	// stick leaves n more RELEASEs of truncated files on node 3.
	stick := func(n int) {
		for i := range n {
			if err := os.WriteFile(filepath.Join(here, fmt.Sprint("cut", total+i)), page, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command(os.Args[0], "-test.run", "^TestAStuckPurgeBehindReleasesStopsNoOtherFile$", "-test.v")
		c.Env = append(os.Environ(), "RS_STICK_DIR="+here, fmt.Sprintf("RS_STICK=%d %d", total, n))
		var said output
		c.Stdout, c.Stderr = &said, &said
		in, err := c.StdinPipe()
		if err != nil || c.Start() != nil {
			t.Fatal("the mapping process did not start")
		}
		t.Cleanup(func() { _ = c.Process.Kill() })
		if !within(30*time.Second, func() bool { return strings.Contains(said.String(), "mapped") }) {
			t.Fatalf("the mapping process never mapped: %s", said.String())
		}
		for i := range n {
			if err := os.Truncate(filepath.Join(there, fmt.Sprint("cut", total+i)), 0); err != nil {
				t.Fatal(err)
			}
		}
		_, _ = in.Write([]byte("g"))
		all := within(10*time.Second, func() bool { return strings.Contains(said.String(), fmt.Sprintf("unmapped %d\n", total+n)) })
		t.Logf("STUCK munmaps of files %d to %d: all returned in 10 s: %v, %d did", total, total+n-1, all, strings.Count(said.String(), "unmapped "))
		total += n
		time.Sleep(2 * time.Second)
	}
	// calls runs each call on files of their own on node 3 in a process killed after 15 s.
	calls := func(round string) {
		for _, c := range []struct{ name, sh string }{
			{"stat", "stat $D/big$R"},
			{"read4k", "dd if=$D/big$R of=/dev/null bs=4k count=1"},
			{"read8M", "cat $D/big$R >/dev/null"},
			{"direct8M", "dd if=$D/big$R of=/dev/null bs=1M iflag=direct"},
			{"write", "echo hello >$D/new$R"},
			{"fsync", "dd if=/dev/zero of=$D/sync$R bs=4k count=4 conv=fsync"},
			{"other file's munmap", os.Args[0] + " -test.run '^TestTheUnmapOfOneFile$' -test.v"},
			{"truncated file's cat", "cat $D/cut0"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cmd := exec.CommandContext(ctx, "sh", "-c", c.sh)
			cmd.Env = append(os.Environ(), "D="+here, "R="+round, "RS_UNMAP="+filepath.Join(here, "map"+round))
			cmd.WaitDelay = time.Second
			start := time.Now()
			out, err := cmd.CombinedOutput()
			took := time.Since(start).Round(time.Millisecond)
			t.Logf("STUCK round %s, %d releases stuck: %-22s %v err %v", round, total, c.name, took, err)
			if ctx.Err() != nil && c.name != "truncated file's cat" {
				t.Errorf("with %d releases waiting for a purge, %s of another file did not return in 15 s: %s", total, c.name, out)
			}
			cancel()
		}
	}
	for _, r := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(here, "map"+r), page, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(there, "big"+r), bytes.Repeat(page, 2048), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stick(20)
	calls("a")
	stick(60)
	calls("b")
	start := time.Now()
	err := unix.Unmount(here, unix.MNT_DETACH)
	t.Logf("STUCK unmount %v, %v", time.Since(start), err)
	start = time.Now()
	_ = client.Process.Signal(unix.SIGTERM)
	_ = client.Wait()
	t.Logf("STUCK daemon's stop %v", time.Since(start))
}

// TestTheUnmapOfOneFile stores to a mapping of the file RS_UNMAP names and unmaps it.
func TestTheUnmapOfOneFile(t *testing.T) {
	path := os.Getenv("RS_UNMAP")
	if path == "" {
		t.Skip("run by TestAStuckPurgeBehindReleasesStopsNoOtherFile")
	}
	m, err := mapped(path)
	if err != nil {
		t.Fatal(err)
	}
	copy(m, "stored")
	if err := unix.Munmap(m); err != nil {
		t.Fatal(err)
	}
}
