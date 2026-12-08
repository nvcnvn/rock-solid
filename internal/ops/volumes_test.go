package ops

import (
	"slices"
	"strings"
	"testing"
)

// A volume's verdict is the worst of its pool's PGs and its mounts: a cut-off mount names its pod
// and its failed handles; a volume only a persistent volume names shows, its pool and size from it.
func TestVolumeVerdictWeighsItsPoolAndMounts(t *testing.T) {
	st := &Status{
		PGs: []PGStatus{{Pool: 1, PG: 0, Known: true}, {Pool: 1, PG: 1, Known: true, Health: AtRisk}, {Pool: 2, PG: 0, Known: true}},
		Mounts: []MountStatus{{Node: 4, Volume: 3, Pool: 1, Pod: "web/a", Name: "web/shared", State: "cut off", PendingErrors: 2, LatencyP99Us: 900, AnsweredPerSec: 10},
			{Node: 5, Volume: 3, Pool: 1, State: "working", LatencyP99Us: 300, AnsweredPerSec: 5}},
		Capacity: []Capacity{{Pool: 1, Free: 1 << 30}, {Pool: 2, Free: 2 << 30}},
	}
	k := &Kube{Volumes: []KubeVolume{{Volume: 3, Claim: "web/shared", Size: 10 << 30}, {Volume: 7, Pool: 2, Claim: "db/data", Size: 1 << 30}, {Handle: "other"}}}
	vs := volumes(st, k)
	if len(vs) != 2 {
		t.Fatalf("volumes %+v, want 3 and 7", vs)
	}
	v := vs[0]
	if v.Volume != 3 || v.Claim != "web/shared" || v.Size != 10<<30 || v.Free != 1<<30 || !v.FreeKnown || v.Mounts != 2 || v.LatencyP99Us != 900 || v.PerSec != 15 || v.State != AtRisk {
		t.Errorf("volume 3: %+v", v)
	}
	joined := strings.Join(v.Concerns, "\n")
	for _, want := range []string{"web/a's mount on node-4 is cut off", "2 file handles whose next request fails", "1 PG of pool 1 with one clean copy of some chunk"} {
		if !strings.Contains(joined, want) {
			t.Errorf("volume 3's concerns %q lack %q", v.Concerns, want)
		}
	}
	if v := vs[1]; v.Volume != 7 || v.Pool != 2 || v.Mounts != 0 || v.State != Healthy || len(v.Concerns) != 0 {
		t.Errorf("unmounted volume 7: %+v", v)
	}
	if vs := volumes(&Status{Mounts: []MountStatus{{Volume: 9}}}, nil); vs[0].State != NotEnoughRead {
		t.Errorf("a volume of no known pool reads %+v", vs[0])
	}
	if got := []uint64{quantity("10Gi"), quantity("500M"), quantity("1073741824"), quantity("1.5Gi"), quantity("100m")}; !slices.Equal(got, []uint64{10 << 30, 500e6, 1 << 30, 0, 0}) {
		t.Errorf("quantities %v", got)
	}
}

// A persistent volume of this cluster's driver gives its volume, pool and size, another driver's
// none, and a pod the claims it mounts.
func TestDecodeKubeReadsVolumesAndClaims(t *testing.T) {
	k, err := DecodeKube([]byte(`{"items":[]}`),
		[]byte(`{"items":[{"metadata":{"namespace":"web","name":"web-0"},"spec":{"nodeName":"w1","volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"shared"}},{"name":"tmp","emptyDir":{}},{"name":"scratch","ephemeral":{}}]},"status":{"phase":"Running"}}]}`),
		[]byte(`{"items":[{"metadata":{"name":"pvc-3"},"spec":{"csi":{"driver":"csi.rock-solid.io","volumeHandle":"3","volumeAttributes":{"pool":"2"}},"capacity":{"storage":"10Gi"},"claimRef":{"namespace":"web","name":"shared"}}},`+
			`{"metadata":{"name":"pvc-4"},"spec":{"csi":{"driver":"ebs.csi.aws.com","volumeHandle":"4"},"capacity":{"storage":"1Gi"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v := k.Volumes[0]; v.Volume != 3 || v.Pool != 2 || v.Size != 10<<30 || v.Claim != "web/shared" || k.Volumes[1].Volume != 0 {
		t.Errorf("volumes %+v", k.Volumes)
	}
	if !slices.Equal(k.Pods[0].Claims, []string{"web/shared", "web/web-0-scratch"}) || k.Pods[0].Phase != "Running" {
		t.Errorf("pod claims %v", k.Pods[0].Claims)
	}
}

// A mount's p99 is the lower bound of the bucket holding its 99th-percentile request.
func TestMountP99(t *testing.T) {
	if us, n := p99([]LatencyCount{{FloorUs: 96, Count: 99}, {FloorUs: 49152, Count: 1}}); us != 96 || n != 100 {
		t.Errorf("p99 of 99 fast and 1 slow: %d over %d", us, n)
	}
	if us, n := p99([]LatencyCount{{FloorUs: 96, Count: 98}, {FloorUs: 49152, Count: 2}}); us != 49152 || n != 100 {
		t.Errorf("p99 of 98 fast and 2 slow: %d over %d", us, n)
	}
	if us, n := p99(nil); us != 0 || n != 0 {
		t.Errorf("p99 of none: %d over %d", us, n)
	}
}

// A mount whose locks are its node's only is the mount_locks_local rule's Degraded fact, so its
// volume, the worst of its mounts, is degraded too, with a concern saying why.
func TestVolumeVerdictWeighsAMountsNodeLocalLocks(t *testing.T) {
	st := &Status{PGs: []PGStatus{{Pool: 1, Known: true}}, Capacity: []Capacity{{Pool: 1}},
		Mounts: []MountStatus{{Node: 4, Volume: 3, Pool: 1, State: "working", Locks: "node-local until remount"}}}
	v := volumes(st, nil)[0]
	if v.State != Degraded || !slices.ContainsFunc(v.Concerns, func(c string) bool { return strings.Contains(c, "node") && strings.Contains(c, "lock") }) {
		t.Errorf("volume 3 with a mount whose locks are node-local reads %s, concerns %q; the rule mount_locks_local is Degraded", StateName(v.State), v.Concerns)
	}
}

// A mount stopped because its node's release is below the cluster's format level serves nothing:
// its health and its volume's verdict say so, as the page read it (s1) before health replaced the
// page's own rating.
func TestAStoppedMountIsNotHealthy(t *testing.T) {
	m := MountStatus{Node: 4, Volume: 3, Pool: 1, State: "stopped", Why: "meta: the cluster's format level is above this release"}
	st := &Status{PGs: []PGStatus{{Pool: 1, Known: true}}, Capacity: []Capacity{{Pool: 1}}, Mounts: []MountStatus{m}}
	if h := mountHealth(m); h == Healthy {
		t.Errorf("a stopped mount's health is %s", StateName(h))
	}
	if v := volumes(st, nil)[0]; v.State == Healthy {
		t.Errorf("volume 3, whose only mount is stopped, reads %s, concerns %q", StateName(v.State), v.Concerns)
	}
}

// A mount's pods are the pods on its node that use its claim and have not finished: a Pending pod
// whose init containers use the mount counts, a Succeeded or Failed one does not.
func TestAMountsPodsAreThoseNotFinished(t *testing.T) {
	c := degraded()
	c.kube.Pods = nil
	for _, p := range []struct{ name, phase string }{{"run", "Running"}, {"init", "Pending"}, {"done", "Succeeded"}, {"crashed", "Failed"}} {
		c.kube.Pods = append(c.kube.Pods, KubePod{Namespace: "web", Name: p.name, Node: "worker-1", Phase: p.phase, Claims: []string{"web/shared"}})
	}
	st := c.status()
	i := slices.IndexFunc(st.Mounts, func(m MountStatus) bool { return m.Name == "web/shared" })
	if i < 0 || !slices.Equal(st.Mounts[i].Pods, []string{"web/run", "web/init"}) {
		t.Errorf("mounts %+v, want web/shared's pods web/run and web/init", st.Mounts)
	}
}
