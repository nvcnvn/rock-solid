package ops

import (
	"fmt"
	"slices"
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

// A daemon pod behind its DaemonSet's newest revision is listed with the restart that applies it,
// explained by the node on its Kubernetes node; one on its newest, and another app's pod, are not.
// Revisions not read say no pod was checked.
func TestStatusListsAPodOnAnOlderSpec(t *testing.T) {
	c := newCluster(1)
	c.kube = behind()
	c.kube.Nodes = []KubeNode{{Name: "worker-2", Ready: "True", Addrs: []string{"10.0.0.2"}}}
	older := func() (texts, explains []string) {
		for _, it := range c.status().Now {
			if it.Rule == "older_spec" {
				texts, explains = append(texts, it.Text), append(explains, it.Explain)
			}
		}
		return texts, explains
	}
	if texts, explains := older(); len(texts) != 1 || texts[0] != "pod rock-solid/rs-storage-2-x7k on worker-2 runs an older spec of DaemonSet rs-storage-2 than its revision 2; kubectl -n rock-solid delete pod rs-storage-2-x7k restarts it on that spec" ||
		explains[0] != "rock-solid explain node node-2" || c.status().State != Healthy {
		t.Fatalf("older specs %q, explained %q:\n%s", texts, explains, c.status().Text())
	}
	c.kube.Revisions, c.kube.RevisionsErr = nil, "kubectl get controllerrevisions: forbidden"
	if texts, _ := older(); len(texts) != 1 || texts[0] != "no daemon pod's spec was checked against its DaemonSet: kubectl get controllerrevisions: forbidden" {
		t.Fatalf("revisions not read: %q", texts)
	}
}

// Kubernetes seeds are the hosts of the chart's storage and voter pods, never a mounter's.
func TestKubeHostsAreTheChartsDaemonPods(t *testing.T) {
	pod := func(app, ip string) string {
		return fmt.Sprintf(`{"metadata":{"namespace":"rock-solid","name":%q,"labels":{"app.kubernetes.io/name":%q}},"status":{"hostIP":%q}}`, app+"-x", app, ip)
	}
	pods := `{"items":[` + strings.Join([]string{pod("rock-solid-storage", "10.0.0.1"), pod("rock-solid-voter", "10.0.0.2"), pod("rock-solid-mounter", "10.0.0.3"), pod("rock-solid-storage", "10.0.0.1")}, ",") + `]}`
	k, err := DecodeKube([]byte(`{"items":[]}`), []byte(pods), []byte(`{"items":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if h := k.Hosts(); !slices.Equal(h, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Fatalf("hosts %q", h)
	}
}
