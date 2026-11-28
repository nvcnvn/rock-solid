package ops

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Read is one node's answer to this collector, or that it got none: the error, and whether the
// node's loop port and admin port accepted a connection.
type Read struct {
	Addr      string
	Node      uint32
	Facts     *Facts
	Err       string
	LoopPort  bool
	AdminPort bool
}

// Discovery finds every node from seeds: each answer names the hosts its node knows, and the admin
// port is the one every node shares, the port of the address that answered.
type Discovery struct {
	port    string
	asked   []string
	pending []string
	reads   []Read
	// hosts are the nodes the answers named, by node ID, with their loop addresses.
	hosts []Host
}

// NewDiscovery starts from seeds, host:port admin addresses; a seed without a port takes port.
func NewDiscovery(seeds []string, port string) *Discovery {
	d := &Discovery{port: port}
	for _, s := range seeds {
		if _, _, ok := splitPort(s); !ok {
			s = joinPort(s, port)
		}
		d.ask(s)
	}
	return d
}

func (d *Discovery) ask(addr string) {
	if !slices.Contains(d.asked, addr) {
		d.asked = append(d.asked, addr)
		d.pending = append(d.pending, addr)
	}
}

// Next is the admin addresses to read now, none once every node named has been asked.
func (d *Discovery) Next() []string {
	p := d.pending
	d.pending = nil
	return p
}

// Took records r, the read of an address Next gave, and asks every host its answer names.
func (d *Discovery) Took(r Read) {
	if r.Facts == nil {
		d.reads = append(d.reads, r)
		return
	}
	r.Node = r.Facts.Node.ID
	if slices.ContainsFunc(d.reads, func(x Read) bool { return x.Facts != nil && x.Node == r.Node }) {
		return
	}
	d.reads = append(d.reads, r)
	_, port, ok := splitPort(r.Addr)
	if !ok {
		port = d.port
	}
	for _, h := range r.Facts.Node.Hosts {
		if !slices.ContainsFunc(d.hosts, func(x Host) bool { return x.Node == h.Node }) {
			d.hosts = append(d.hosts, h)
		}
		if host, _, ok := splitPort(h.Addr); ok && !d.answered(h.Node) {
			d.ask(joinPort(host, port))
		}
	}
}

func (d *Discovery) answered(node uint32) bool {
	return slices.ContainsFunc(d.reads, func(x Read) bool { return x.Facts != nil && x.Node == node })
}

// LoopAddr is the loop address the answers name for the node at admin address addr, "" for none.
func (d *Discovery) LoopAddr(addr string) string {
	host, _, _ := splitPort(addr)
	for _, h := range d.hosts {
		if hh, _, _ := splitPort(h.Addr); hh == host {
			return h.Addr
		}
	}
	return ""
}

// Reads is every read taken, one per node that answered, each unanswered address named by node
// where an answer named its host; an unanswered address of a node that answered elsewhere is dropped.
func (d *Discovery) Reads() []Read {
	var out []Read
	for _, r := range d.reads {
		if r.Facts == nil {
			host, _, _ := splitPort(r.Addr)
			for _, h := range d.hosts {
				if hh, _, _ := splitPort(h.Addr); hh == host {
					r.Node = h.Node
				}
			}
			if r.Node != 0 && d.answered(r.Node) {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

// Full reports whether every node an answer named answered.
func (d *Discovery) Full() bool {
	for _, h := range d.hosts {
		if !d.answered(h.Node) {
			return false
		}
	}
	return len(d.reads) > 0
}

// Seeds is where a collector starts: --nodes, else ROCK_SOLID_NODES, else the saved node list and
// the daemon pods' hosts while the Kubernetes API answers. Each is comma-separated.
func Seeds(flag, env string, saved, kube []string) []string {
	for _, s := range []string{flag, env} {
		if s != "" {
			return strings.Split(s, ",")
		}
	}
	out := slices.Clone(saved)
	for _, k := range kube {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// NodesV1 is the schema of the node list a collector saves after a full read.
const NodesV1 = "rock-solid.io/nodes/v1"

// SavedNodes is the node list a collector saves, ~/.config/rock-solid/<cluster>.json.
type SavedNodes struct {
	Schema string   `json:"schema" name:"no"`
	Nodes  []string `json:"nodes" name:"yes"`
}

// Saved is the list to save after a full read: every admin address that answered.
func (d *Discovery) Saved() SavedNodes {
	s := SavedNodes{Schema: NodesV1}
	for _, r := range d.reads {
		if r.Facts != nil {
			s.Nodes = append(s.Nodes, r.Addr)
		}
	}
	return s
}

// DecodeSaved decodes a saved node list.
func DecodeSaved(b []byte) (SavedNodes, error) {
	var s SavedNodes
	return s, decode(b, &s, &s.Schema, NodesV1)
}

// Kube is what `kubectl get -o json` gave of nodes, pods and persistent volumes; nil Kube is
// a cluster whose API did not answer.
type Kube struct {
	Nodes   []KubeNode
	Pods    []KubePod
	Volumes []KubeVolume
}

// KubeNode is a Kubernetes node: its name, its Ready condition's status and since when, its addresses.
type KubeNode struct {
	Name, Ready, Since string
	Addrs              []string
}

// KubePod is a pod: its namespace, name, UID, node and host IP, and its app label.
type KubePod struct {
	Namespace, Name, UID, Node, HostIP, App string
}

// KubeVolume is a persistent volume: its name, its CSI volume handle and its claim as namespace/name.
type KubeVolume struct {
	Name, Handle, Claim string
}

type kubeList struct {
	Items []struct {
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			UID       string            `json:"uid"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
			CSI      struct {
				Handle string `json:"volumeHandle"`
			} `json:"csi"`
			ClaimRef struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"claimRef"`
		} `json:"spec"`
		Status struct {
			HostIP     string `json:"hostIP"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Since  string `json:"lastTransitionTime"`
			} `json:"conditions"`
			Addresses []struct {
				Address string `json:"address"`
			} `json:"addresses"`
		} `json:"status"`
	} `json:"items"`
}

// DaemonApp is the app.kubernetes.io/name label of the daemon's pods.
const DaemonApp = "rock-solid"

// DecodeKube decodes the lists `kubectl get nodes|pods -A|pv -o json` printed.
func DecodeKube(nodes, pods, pvs []byte) (*Kube, error) {
	var ls [3]kubeList
	for i, b := range [][]byte{nodes, pods, pvs} {
		if err := json.Unmarshal(b, &ls[i]); err != nil {
			return nil, fmt.Errorf("ops: kubectl: %w", err)
		}
	}
	k := &Kube{}
	for _, it := range ls[0].Items {
		n := KubeNode{Name: it.Metadata.Name, Ready: "Unknown"}
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" {
				n.Ready, n.Since = c.Status, c.Since
			}
		}
		for _, a := range it.Status.Addresses {
			n.Addrs = append(n.Addrs, a.Address)
		}
		k.Nodes = append(k.Nodes, n)
	}
	for _, it := range ls[1].Items {
		k.Pods = append(k.Pods, KubePod{Namespace: it.Metadata.Namespace, Name: it.Metadata.Name, UID: it.Metadata.UID,
			Node: it.Spec.NodeName, HostIP: it.Status.HostIP, App: it.Metadata.Labels["app.kubernetes.io/name"]})
	}
	for _, it := range ls[2].Items {
		v := KubeVolume{Name: it.Metadata.Name, Handle: it.Spec.CSI.Handle}
		if it.Spec.ClaimRef.Name != "" {
			v.Claim = it.Spec.ClaimRef.Namespace + "/" + it.Spec.ClaimRef.Name
		}
		k.Volumes = append(k.Volumes, v)
	}
	return k, nil
}

// Hosts is the host IPs of the daemon's pods, seeds while the API answers.
func (k *Kube) Hosts() []string {
	var out []string
	for _, p := range k.Pods {
		if p.App == DaemonApp && p.HostIP != "" && !slices.Contains(out, p.HostIP) {
			out = append(out, p.HostIP)
		}
	}
	return out
}

// splitPort splits host:port, [v6]:port included.
func splitPort(a string) (host, port string, ok bool) {
	i := strings.LastIndexByte(a, ':')
	if i < 0 {
		return a, "", false
	}
	h := a[:i]
	switch {
	case strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]"):
		h = h[1 : len(h)-1]
	case strings.Contains(h, ":"):
		return a, "", false
	}
	return h, a[i+1:], true
}

func joinPort(host, port string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}
