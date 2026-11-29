package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// On a running cluster of a voter and two storage nodes, facts --diff finds nothing, then, with a
// node stopped, a member down awaiting refill: settling, dated by the down mark, hidden from the
// text and listed by -o json, while status and explain name the same disk.
func TestFactsDiffOnARunningCluster(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	var addrs []string
	var stops []func()
	base := freeBase(t, 4)
	for _, n := range []uint32{2, 3} {
		dev := filepath.Join(dir, fmt.Sprintf("factsdiff-dev-%d", n))
		device(t, dev, false)
		other := 5 - n
		p, stop := runNodeStop(t, nodeConfig{Node: n, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(base + 2*int(n-2)),
			Peers: []voter{{other, local(base + 2*int(other-2))}}, Devices: []string{dev}, Class: "ssd", Pool: 1})
		addrs, stops = append(addrs, p.facts.ln.Addr().String()), append(stops, stop)
	}
	if !within(60*time.Second, func() bool {
		return onCtl(t, c, func(_ *core.Context, k *meta.Control) bool {
			return k != nil && len(upDisks(k, 2)) == 1 && len(upDisks(k, 3)) == 1
		})
	}) {
		t.Fatal("the nodes' disks never joined")
	}
	if code, said := admin(c, "pool", "1", "-replicas", "2", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "4"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	flags := []string{"--nodes", c.facts.ln.Addr().String() + "," + addrs[0] + "," + addrs[1], "--kubectl", "/nonexistent"}
	cmds := map[string]func([]string, io.Writer, io.Writer) int{"facts": runFacts, "status": runStatus, "explain": runExplain}
	run := func(cmd string, args ...string) (int, string) {
		var out bytes.Buffer
		code := cmds[cmd](append(args, flags...), &out, &out)
		t.Logf("$ rock-solid %s %s (exit %d)\n%s", cmd, strings.Join(args, " "), code, out.String())
		return code, out.String()
	}
	if !within(90*time.Second, func() bool {
		var out bytes.Buffer
		var st ops.Status
		runStatus(append([]string{"-o", "json"}, flags...), &out, &out)
		return json.Unmarshal(out.Bytes(), &st) == nil && healthyButFewNodes(&st)
	}) {
		run("status")
		run("explain", "pg", "1.0")
		run("facts", "--diff", "-o", "json")
		t.Fatal("the cluster never read healthy")
	}
	if code, _ := run("facts", "--diff"); code != 0 {
		t.Fatal("a healthy cluster disagrees")
	}
	run("facts", "node-2")
	stops[1]()
	var df ops.Diff
	if !within(30*time.Second, func() bool {
		var out bytes.Buffer
		runFacts(append([]string{"--diff", "-o", "json"}, flags...), &out, &out)
		return json.Unmarshal(out.Bytes(), &df) == nil && len(df.Rows) > 0 && df.Rows[0].Kind == "member-down"
	}) {
		run("facts", "--diff", "-o", "json")
		t.Fatal("no member-down row for the stopped node's disk")
	}
	r := df.Rows[0]
	if code, text := run("facts", "--diff"); code != 0 || r.Class != ops.Settling || r.SinceFrom != "facts" || r.Node != 3 || bytes.Contains([]byte(text), []byte(r.Text)) {
		t.Fatalf("a member down within refill_after: exit %d, %+v", code, r)
	}
	run("facts", "--diff", "-o", "json")
	run("status")
	run("explain", "disk", r.Subject[len("disk "):])
	if code, said := run("facts", "node-3"); code != 1 || !strings.Contains(said, "can't reach node-3") {
		t.Fatalf("facts of a stopped node exits %d: %s", code, said)
	}
}
