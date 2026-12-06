package ops

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// revisionHash is the label a DaemonSet gives each pod and ControllerRevision of its spec.
const revisionHash = "controller-revision-hash"

// KubeRevision is a ControllerRevision of a DaemonSet: its namespace, its owner, its spec's hash
// and its revision number, which the newest spec holds highest.
type KubeRevision struct {
	Namespace, DaemonSet, Hash string
	Revision                   int64
}

// DecodeRevisions decodes the list `kubectl get controllerrevisions -A -o json` printed.
func DecodeRevisions(b []byte) ([]KubeRevision, error) {
	var l struct {
		Items []struct {
			Metadata struct {
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
				Owners    []struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Revision int64 `json:"revision"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("ops: kubectl: %w", err)
	}
	var out []KubeRevision
	for _, it := range l.Items {
		for _, o := range it.Metadata.Owners {
			if o.Kind == "DaemonSet" {
				out = append(out, KubeRevision{Namespace: it.Metadata.Namespace, DaemonSet: o.Name, Hash: it.Metadata.Labels[revisionHash], Revision: it.Revision})
			}
		}
	}
	return out, nil
}

// olderSpecs lists each of the cluster's daemon pods whose spec is not the newest its DaemonSet
// owns, as kubectl rollout status reads it: an OnDelete DaemonSet applies a new spec only to a pod
// deleted. An item says so when the revisions could not be read.
func olderSpecs(k *Kube, st *Status) {
	switch {
	case k == nil:
		return
	case k.RevisionsErr != "":
		st.Now = append(st.Now, item("older_spec", "no daemon pod's spec was checked against its DaemonSet: "+k.RevisionsErr, ""))
		return
	}
	for _, p := range k.Pods {
		if p.DaemonSet == "" || !strings.HasPrefix(p.App, DaemonApp) {
			continue
		}
		var newest *KubeRevision
		for i, r := range k.Revisions {
			if r.Namespace == p.Namespace && r.DaemonSet == p.DaemonSet && (newest == nil || r.Revision > newest.Revision) {
				newest = &k.Revisions[i]
			}
		}
		if newest != nil && p.Revision != newest.Hash {
			explain := ""
			if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Name == p.Node }); i >= 0 && p.Node != "" {
				explain = explainNode(st.Nodes[i].Node)
			}
			st.Now = append(st.Now, item("older_spec", fmt.Sprintf("pod %s/%s on %s runs an older spec of DaemonSet %s than its revision %d; kubectl -n %s delete pod %s restarts it on that spec",
				p.Namespace, p.Name, p.Node, p.DaemonSet, newest.Revision, p.Namespace, p.Name), explain))
		}
	}
}

// builds is each release and build the nodes read run, with the nodes that run it.
func builds(st *Status) (names []string, nodes [][]string) {
	for i := range st.Nodes {
		n := &st.Nodes[i]
		if !n.Read || n.Release == 0 {
			continue
		}
		j := slices.Index(names, n.release())
		if j < 0 {
			j, names, nodes = len(names), append(names, n.release()), append(nodes, nil)
		}
		nodes[j] = append(nodes[j], n.name())
	}
	return names, nodes
}
