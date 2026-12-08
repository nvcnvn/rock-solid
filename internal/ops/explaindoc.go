package ops

import (
	"slices"
	"strconv"
	"strings"
)

// ExplainV1 is the schema of `rock-solid explain -o json`.
const ExplainV1 = "rock-solid.io/explain/v1"

// ExplainDoc is what `rock-solid explain` says of one thing, for a reader that renders it: its
// kind and name as asked, the status it was explained from (cluster and time), the text's lines as
// the CLI prints them, title first, and the status object behind them: the PG, the node with its
// disks, the disk or the disk the record holds gone, the pool, the group, or the mounts of a mount
// or volume.
type ExplainDoc struct {
	Schema  string        `json:"schema" name:"no"`
	Cluster string        `json:"cluster" name:"yes"`
	At      string        `json:"at" name:"no"`
	Kind    string        `json:"kind" name:"no"`
	Name    string        `json:"name" name:"yes"`
	Lines   []string      `json:"lines" name:"yes"`
	PG      *PGStatus     `json:"pg,omitempty"`
	Node    *NodeStatus   `json:"node,omitempty"`
	Disks   []DiskStatus  `json:"disks,omitempty"`
	Retired *RetiredDisk  `json:"retired,omitempty"`
	Pool    *PoolState    `json:"pool,omitempty"`
	Group   *GroupStatus  `json:"group,omitempty"`
	Mounts  []MountStatus `json:"mounts,omitempty"`
}

// ExplainDoc is Explain's answer of kind and name as a document.
func (st *Status) ExplainDoc(kind, name string) (*ExplainDoc, error) {
	text, err := st.Explain(kind, name)
	if err != nil {
		return nil, err
	}
	d := &ExplainDoc{Schema: ExplainV1, Cluster: st.Cluster, At: st.At, Kind: kind, Name: name, Lines: strings.Split(strings.TrimSuffix(text, "\n"), "\n")}
	switch kind {
	case "pg":
		if i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return strconv.Itoa(int(p.Pool))+"."+strconv.Itoa(int(p.PG)) == name }); i >= 0 {
			d.PG = &st.PGs[i]
		}
	case "node":
		if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool {
			return strconv.Itoa(int(n.Node)) == strings.TrimPrefix(name, "node-") || n.Addr == name
		}); i >= 0 {
			d.Node = &st.Nodes[i]
			for _, k := range st.Disks {
				if k.Node == d.Node.Node {
					d.Disks = append(d.Disks, k)
				}
			}
		}
	case "disk":
		if i := slices.IndexFunc(st.Disks, func(k DiskStatus) bool { return strconv.Itoa(int(k.Disk)) == name }); i >= 0 {
			d.Disks = st.Disks[i : i+1]
		} else if r := slices.IndexFunc(st.Retired, func(k RetiredDisk) bool { return strconv.Itoa(int(k.Disk)) == name }); r >= 0 {
			d.Retired = &st.Retired[r]
		}
	case "pool":
		if i := slices.IndexFunc(st.Pools, func(p PoolState) bool { return strconv.Itoa(int(p.Pool)) == name }); i >= 0 {
			d.Pool = &st.Pools[i]
		}
	case "group":
		if i := slices.IndexFunc(st.Groups, func(g GroupStatus) bool {
			return g.Control && name == "control-plane" || !g.Control && strconv.FormatUint(g.Group, 10) == name
		}); i >= 0 {
			d.Group = &st.Groups[i]
		}
	case "mount", "volume":
		for _, m := range st.Mounts {
			if kind == "mount" && (m.Pod == name || strconv.Itoa(int(m.Volume)) == name) || kind == "volume" && (m.Name == name || strconv.Itoa(int(m.Volume)) == name) {
				d.Mounts = append(d.Mounts, m)
			}
		}
	}
	return d, nil
}
