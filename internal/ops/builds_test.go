package ops

import (
	"fmt"
	"strings"
	"testing"
)

// behind is a Kubernetes read, decoded as kubectl prints it, whose storage DaemonSet rs-storage-2
// holds revisions 1 and 2 with its pod on revision 1, beside a mounter pod on its DaemonSet's
// newest and a pod of another app behind its own.
func behind() *Kube {
	pod := func(ns, name, node, app, ds, hash string) string {
		return fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q,"labels":{"app.kubernetes.io/name":%q,"controller-revision-hash":%q},"ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":%q}]},"spec":{"nodeName":%q}}`, ns, name, app, hash, ds, node)
	}
	rev := func(ns, ds, hash string, n int) string {
		return fmt.Sprintf(`{"metadata":{"namespace":%q,"name":"%s-%s","labels":{"controller-revision-hash":%q},"ownerReferences":[{"kind":"DaemonSet","name":%q}]},"revision":%d}`, ns, ds, hash, hash, ds, n)
	}
	pods := `{"items":[` + strings.Join([]string{pod("rock-solid", "rs-storage-2-x7k", "worker-2", "rock-solid-storage", "rs-storage-2", "6d9f"),
		pod("rock-solid", "rs-mounter-abc", "worker-1", "rock-solid-mounter", "rs-mounter", "77aa"),
		pod("kube-system", "kube-proxy-q", "worker-1", "kube-proxy", "kube-proxy", "old")}, ",") + `]}`
	k, err := DecodeKube([]byte(`{"items":[]}`), []byte(pods), []byte(`{"items":[]}`))
	if err != nil {
		panic(err)
	}
	revs := `{"items":[` + strings.Join([]string{rev("rock-solid", "rs-storage-2", "6d9f", 1), rev("rock-solid", "rs-storage-2", "84c2", 2),
		rev("rock-solid", "rs-mounter", "77aa", 3), rev("kube-system", "kube-proxy", "new", 9)}, ",") + `]}`
	if k.Revisions, err = DecodeRevisions([]byte(revs)); err != nil {
		panic(err)
	}
	return k
}

func FuzzDecodeRevisions(f *testing.F) {
	f.Add([]byte(`{"items":[{"metadata":{"namespace":"rock-solid","labels":{"controller-revision-hash":"84c2"},"ownerReferences":[{"kind":"DaemonSet","name":"rs-mounter"}]},"revision":2}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		rs, err := DecodeRevisions(b)
		if err == nil && len(rs) > 0 && rs[0].DaemonSet == "" && !strings.Contains(string(b), "DaemonSet") {
			t.Fatal("a revision with no DaemonSet owner")
		}
	})
}

// Two builds in one cluster outside an upgrade are each named with the nodes that run them, on the
// releases line and in the mixed_releases item.
func TestStatusNamesEachBuild(t *testing.T) {
	c := newCluster(1)
	c.node(1).Node.Build, c.node(2).Node.Build, c.node(3).Node.Build, c.node(10).Node.Build = "a1b2c3", "d4e5f6", "a1b2c3", "a1b2c3"
	st := c.status()
	text := st.Text()
	if !strings.Contains(text, "releases  7 (a1b2c3) on node-1, node-3, node-10; 7 (d4e5f6) on node-2") ||
		!strings.Contains(text, "nodes run different builds with no upgrade in progress: 7 (a1b2c3) on node-1, node-3, node-10; 7 (d4e5f6) on node-2") || !st.Fires("mixed_releases") {
		t.Fatalf("two builds:\n%s", text)
	}
}

// A daemon pod behind its DaemonSet's newest revision is listed with the restart that applies it;
// one on its newest, and another app's pod, are not.
func TestStatusListsAPodOnAnOlderSpec(t *testing.T) {
	c := newCluster(1)
	c.kube = behind()
	st := c.status()
	var older []string
	for _, it := range st.Now {
		if it.Rule == "older_spec" {
			older = append(older, it.Text)
		}
	}
	if len(older) != 1 || older[0] != "pod rock-solid/rs-storage-2-x7k on worker-2 runs an older spec of DaemonSet rs-storage-2 than its revision 2; kubectl -n rock-solid delete pod rs-storage-2-x7k restarts it on that spec" || st.State != Healthy {
		t.Fatalf("older specs %q, state %s:\n%s", older, st.Name, st.Text())
	}
}
