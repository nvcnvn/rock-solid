package ops

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Read is one node's answer to this collector, or that it got none: the error, and whether the
// node's loop port and admin port accepted a connection.
type Read struct {
	// Body is the answer as the node gave it.
	Body      []byte
	Addr      string
	Node      uint32
	Facts     *Facts
	Err       string
	LoopPort  bool
	AdminPort bool
	// Sent and Got are when the collector sent the read and got its answer, in microseconds on its own clock.
	Sent, Got core.Tick
	// Answered is set when the node answered with what is not a report: Err says why, and Body holds it.
	Answered bool
}

// Discovery finds every node from seeds: each answer names the hosts its node knows, and the admin
// port is the one every node shares, the port of the address that answered.
type Discovery struct {
	port    string
	asked   []asked
	pending []string
	reads   []Read
	// hosts are the nodes the answers named, by node ID, with their loop addresses.
	hosts []Host
}

// asked is an admin address asked and its node: the one that answered there, else the one a host
// list named at it, 0 for a seed neither names.
type asked struct {
	addr string
	node uint32
}

// NewDiscovery starts from seeds, host:port admin addresses; a seed without a port takes port.
func NewDiscovery(seeds []string, port string) *Discovery {
	d := &Discovery{port: port}
	for _, s := range seeds {
		if _, _, ok := splitPort(s); !ok {
			s = joinPort(s, port)
		}
		d.ask(s, 0)
	}
	return d
}

func (d *Discovery) ask(addr string, node uint32) {
	if i := slices.IndexFunc(d.asked, func(a asked) bool { return a.addr == addr }); i >= 0 {
		d.asked[i].node = cmp.Or(d.asked[i].node, node)
		return
	}
	d.asked = append(d.asked, asked{addr, node})
	d.pending = append(d.pending, addr)
}

// Next is the admin addresses to read now, none once every node named has been asked.
func (d *Discovery) Next() []string {
	p := d.pending
	d.pending = nil
	return p
}

// Took records r, the read of an address Next gave, and asks every host its answer names but CSI
// mount daemons, which have no admin port. A host named with a port 0 gives way to one naming its
// loop address.
func (d *Discovery) Took(r Read) {
	if r.Facts == nil {
		d.reads = append(d.reads, r)
		return
	}
	r.Node = r.Facts.Node.ID
	if i := slices.IndexFunc(d.asked, func(a asked) bool { return a.addr == r.Addr }); i >= 0 {
		d.asked[i].node = r.Node
	}
	if d.answered(r.Node) {
		return
	}
	d.reads = append(d.reads, r)
	_, port, ok := splitPort(r.Addr)
	if !ok {
		port = d.port
	}
	for _, h := range r.Facts.Node.Hosts {
		switch i := slices.IndexFunc(d.hosts, func(x Host) bool { return x.Node == h.Node }); {
		case i < 0:
			d.hosts = append(d.hosts, h)
		case loopPort(d.hosts[i].Addr) == "" && loopPort(h.Addr) != "":
			d.hosts[i].Addr = h.Addr
		}
		if host, _, ok := splitPort(h.Addr); ok && !d.answered(h.Node) && h.Node < core.FirstClientNode {
			d.ask(joinPort(host, port), h.Node)
		}
	}
}

// loopPort is the port of a host's address, "" for none or 0.
func loopPort(addr string) string {
	if _, p, ok := splitPort(addr); ok && p != "0" {
		return p
	}
	return ""
}

func (d *Discovery) answered(node uint32) bool {
	return slices.ContainsFunc(d.reads, func(x Read) bool { return x.Facts != nil && x.Node == node })
}

// nodeAt is the node a host list named at admin address addr, 0 for none.
func (d *Discovery) nodeAt(addr string) uint32 {
	if i := slices.IndexFunc(d.asked, func(a asked) bool { return a.addr == addr }); i >= 0 {
		return d.asked[i].node
	}
	return 0
}

// LoopAddr is the loop address the answers name for the node at admin address addr, "" for none.
func (d *Discovery) LoopAddr(addr string) string {
	node := d.nodeAt(addr)
	if i := slices.IndexFunc(d.hosts, func(h Host) bool { return h.Node == node }); node != 0 && i >= 0 && loopPort(d.hosts[i].Addr) != "" {
		return d.hosts[i].Addr
	}
	return ""
}

// Reads is every read taken, one per node that answered, each unanswered address named by the
// node a host list named at it; an unanswered address of a node that answered elsewhere is dropped.
func (d *Discovery) Reads() []Read {
	var out []Read
	for _, r := range d.reads {
		if r.Facts == nil {
			if r.Node = d.nodeAt(r.Addr); r.Node != 0 && d.answered(r.Node) {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

// Full reports whether this collector holds every node: a voter's cluster map was read, and every
// node it names (the disk record's and the session table's, but CSI mount daemons) and every host
// an answer named answered or has an address.
func (d *Discovery) Full() bool {
	var named []uint32
	for _, r := range d.reads {
		if k := r.Facts; k != nil && k.Ctl != nil {
			for _, x := range k.Ctl.Disks {
				if !x.Gone {
					named = append(named, x.Node)
				}
			}
			for _, e := range k.Ctl.Sessions.Sessions {
				named = append(named, e.Node)
			}
		}
	}
	if len(named) == 0 {
		return false
	}
	for _, h := range d.hosts {
		named = append(named, h.Node)
	}
	for _, n := range named {
		if n < core.FirstClientNode && !d.answered(n) && !slices.ContainsFunc(d.asked, func(a asked) bool { return a.node == n }) {
			return false
		}
	}
	return true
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

// Saved is the list to save after a full read: prev, the list saved before, and every admin
// address that answered or that a host list named a node at, less the addresses of nodes the
// cluster map marks gone that did not answer.
func (d *Discovery) Saved(prev []string) SavedNodes {
	s := SavedNodes{Schema: NodesV1}
	add := func(a string) {
		if !slices.Contains(s.Nodes, a) && !d.gone(d.nodeAt(a)) {
			s.Nodes = append(s.Nodes, a)
		}
	}
	for _, a := range prev {
		add(a)
	}
	for _, r := range d.reads {
		if r.Facts != nil {
			add(r.Addr)
		}
	}
	for _, a := range d.asked {
		if a.node != 0 {
			add(a.addr)
		}
	}
	return s
}

// gone reports whether node did not answer and a cluster map read records disks of it and marks
// every one gone.
func (d *Discovery) gone(node uint32) bool {
	if slices.ContainsFunc(d.reads, func(r Read) bool { return r.Facts != nil && r.Node == node }) {
		return false
	}
	for _, r := range d.reads {
		if k := r.Facts; node != 0 && k != nil && k.Ctl != nil && slices.ContainsFunc(k.Ctl.Disks, func(x RecordedDisk) bool { return x.Node == node }) {
			return !slices.ContainsFunc(k.Ctl.Disks, func(x RecordedDisk) bool { return x.Node == node && !x.Gone })
		}
	}
	return false
}

// DecodeSaved decodes a saved node list.
func DecodeSaved(b []byte) (SavedNodes, error) {
	var s SavedNodes
	return s, decode(b, &s, &s.Schema, NodesV1)
}

// Kube is what `kubectl get -o json` gave of nodes, pods, persistent volumes and volume
// attachments; nil Kube is a cluster whose API did not answer.
type Kube struct {
	Nodes       []KubeNode
	Pods        []KubePod
	Volumes     []KubeVolume
	Attachments []KubeAttachment
	// AttachmentsErr is why the volume attachments were not read, "" when they were.
	AttachmentsErr string
	// Revisions are the DaemonSets' ControllerRevisions, none when kubectl could not list them.
	Revisions []KubeRevision
	// RevisionsErr is why the ControllerRevisions were not read, "" when they were.
	RevisionsErr string
}

// KubeNode is a Kubernetes node: its name, its Ready condition's status and since when, its addresses.
type KubeNode struct {
	Name, Ready, Since string
	Addrs              []string
}

// KubePod is a pod: its namespace, name, UID, node and host IP, its app label, and the DaemonSet
// that owns it, "" for none, with the controller-revision-hash of the spec it runs; Claims the
// persistent volume claims it mounts, as namespace/name, a generic ephemeral volume's by the name
// Kubernetes gives it (pod-volume), Phase its status.phase, and Scheduled when its PodScheduled
// condition turned true, zero before.
type KubePod struct {
	Namespace, Name, UID, Node, HostIP, App string
	DaemonSet, Revision, Phase              string
	Claims                                  []string
	Scheduled                               time.Time
}

// KubeVolume is a persistent volume: its name, its CSI volume handle and its claim as
// namespace/name; Volume its handle as this cluster's volume, 0 for another driver's, Size its
// capacity in bytes (0 when unreadable), Pool the pool its volume attributes name, 0 for none, and
// Phase its status.phase.
type KubeVolume struct {
	Name, Handle, Claim, Phase string
	Volume, Pool               uint32
	Size                       uint64
}

// CSIDriver is the CSI driver's name (internal/csi.Name), which names this cluster's persistent volumes.
const CSIDriver = "csi.rock-solid.io"

type kubeList struct {
	Items []struct {
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			UID       string            `json:"uid"`
			Labels    map[string]string `json:"labels"`
			Owners    []struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
			CSI      struct {
				Driver     string            `json:"driver"`
				Handle     string            `json:"volumeHandle"`
				Attributes map[string]string `json:"volumeAttributes"`
			} `json:"csi"`
			Capacity struct {
				Storage string `json:"storage"`
			} `json:"capacity"`
			Volumes []struct {
				Name  string `json:"name"`
				Claim struct {
					Name string `json:"claimName"`
				} `json:"persistentVolumeClaim"`
				Ephemeral *struct{} `json:"ephemeral"`
			} `json:"volumes"`
			ClaimRef struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"claimRef"`
		} `json:"spec"`
		Status struct {
			Phase      string `json:"phase"`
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
		p := KubePod{Namespace: it.Metadata.Namespace, Name: it.Metadata.Name, UID: it.Metadata.UID,
			Node: it.Spec.NodeName, HostIP: it.Status.HostIP, Phase: it.Status.Phase, App: it.Metadata.Labels["app.kubernetes.io/name"], Revision: it.Metadata.Labels[revisionHash]}
		for _, c := range it.Status.Conditions {
			if c.Type == "PodScheduled" && c.Status == "True" {
				p.Scheduled, _ = time.Parse(time.RFC3339, c.Since)
			}
		}
		for _, o := range it.Metadata.Owners {
			if o.Kind == "DaemonSet" {
				p.DaemonSet = o.Name
			}
		}
		for _, v := range it.Spec.Volumes {
			switch {
			case v.Claim.Name != "":
				p.Claims = append(p.Claims, p.Namespace+"/"+v.Claim.Name)
			case v.Ephemeral != nil:
				p.Claims = append(p.Claims, p.Namespace+"/"+p.Name+"-"+v.Name)
			}
		}
		k.Pods = append(k.Pods, p)
	}
	for _, it := range ls[2].Items {
		v := KubeVolume{Name: it.Metadata.Name, Handle: it.Spec.CSI.Handle, Phase: it.Status.Phase, Size: quantity(it.Spec.Capacity.Storage)}
		if id, err := strconv.ParseUint(v.Handle, 10, 32); err == nil && it.Spec.CSI.Driver == CSIDriver {
			v.Volume = uint32(id)
			if p, err := strconv.ParseUint(it.Spec.CSI.Attributes["pool"], 10, 32); err == nil {
				v.Pool = uint32(p)
			}
		}
		if it.Spec.ClaimRef.Name != "" {
			v.Claim = it.Spec.ClaimRef.Namespace + "/" + it.Spec.ClaimRef.Name
		}
		k.Volumes = append(k.Volumes, v)
	}
	return k, nil
}

// quantity is a Kubernetes quantity of bytes, such as 10Gi or 500M, 0 when it is not a whole number of bytes.
func quantity(q string) uint64 {
	mult := uint64(1)
	for i, suffix := range []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei", "k", "M", "G", "T", "P", "E"} {
		if n, ok := strings.CutSuffix(q, suffix); ok {
			q = n
			if i < 6 {
				mult = 1 << (10 * (i + 1))
			} else {
				mult = uint64(math.Pow10(3 * (i - 5)))
			}
			break
		}
	}
	n, err := strconv.ParseUint(q, 10, 64)
	if err != nil || n > math.MaxUint64/mult {
		return 0
	}
	return n * mult
}

// Hosts is the host IPs of the daemon's storage and voter pods, seeds while the API answers; a
// mounter's host is a client's.
func (k *Kube) Hosts() []string {
	var out []string
	for _, p := range k.Pods {
		if slices.Contains([]string{DaemonApp, DaemonApp + "-storage", DaemonApp + "-voter"}, p.App) && p.HostIP != "" && !slices.Contains(out, p.HostIP) {
			out = append(out, p.HostIP)
		}
	}
	return out
}

// AdminURL is the URL of path, which starts with a slash, at the admin address addr, host:port: an IPv6 address's interface is
// escaped as a URL writes it.
func AdminURL(addr, path string) string {
	return "http://" + strings.Replace(addr, "%", "%25", 1) + path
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

// DiskFailedV1 is the schema of `rock-solid disk failed -o json`.
const DiskFailedV1 = "rock-solid.io/disk-failed/v1"

// DiskFailed is the devices the control-plane leader lists failed, each with what its node's facts say of it.
type DiskFailed struct {
	Schema  string         `json:"schema" name:"no"`
	Devices []FailedDevice `json:"devices"`
}

// FailedDevice is a device a node reported failed at start, or opened under a log the leader's
// record refuses, by its node and stable identity; Read is whether its node's facts were read,
// which give its path, its state there, why it failed and whether it ever held rock-solid data
// (yes, no or unknown; one opened under a refused log did).
type FailedDevice struct {
	Node     uint32 `json:"node"`
	Device   uint64 `json:"device,string" name:"yes"`
	Read     bool   `json:"read"`
	Path     string `json:"path" name:"yes"`
	State    string `json:"state" name:"no"`
	Error    string `json:"error" name:"no"`
	HeldData string `json:"held_data" name:"no"`
}

// heldData is how disk failed's text says whether a device ever held rock-solid data.
var heldData = map[string]string{"yes": "; it held rock-solid data", "no": "; it never held rock-solid data", "unknown": "; it may have held rock-solid data"}

// Describe fills each of d's devices from reads, its nodes' facts.
func (d *DiskFailed) Describe(reads []Read) {
	d.Schema = DiskFailedV1
	for i := range d.Devices {
		f := &d.Devices[i]
		f.HeldData = "unknown"
		for _, r := range reads {
			if r.Node != f.Node || r.Facts == nil {
				continue
			}
			f.Read = true
			for _, k := range r.Facts.Disks {
				if k.Device == f.Device {
					f.Path, f.State, f.Error, f.HeldData = k.Path, k.State, k.Error, cmp.Or(k.HeldData, f.HeldData)
					if k.State == "open" {
						f.HeldData = "yes"
					}
				}
			}
		}
	}
}

// Text is a line per device: its node, path, why it failed and whether it ever held rock-solid data.
func (d *DiskFailed) Text() string {
	if len(d.Devices) == 0 {
		return "no failed devices\n"
	}
	var b strings.Builder
	for _, f := range d.Devices {
		s := DeviceStatus{Path: f.Path, Device: f.Device}
		b.WriteString(fmt.Sprintf("%s: device %s failed: ", NodeName(f.Node), s.name()))
		switch {
		case !f.Read:
			b.WriteString("its node's facts, which give its path and why, were not read: give its admin address in -nodes\n")
		case f.State == "open":
			b.WriteString("its node opened it, and the control-plane leader refused its log" + heldData[f.HeldData] + "\n")
		default:
			b.WriteString(cmp.Or(f.Error, "its node reports no reason") + heldData[f.HeldData] + "\n")
		}
	}
	return b.String()
}
