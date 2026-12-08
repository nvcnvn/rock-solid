package ops

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// Redactor replaces names with tokens, an HMAC-SHA-256 of each under its key, so a name is the same
// token everywhere it replaces it and nobody without the key can test a guess; nil keeps names.
type Redactor struct{ key []byte }

// NewRedactor redacts under key.
func NewRedactor(key []byte) *Redactor { return &Redactor{key: bytes.Clone(key)} }

// Token is the token that replaces name, name itself on a nil Redactor, and "" for "".
func (r *Redactor) Token(name string) string {
	if r == nil || name == "" {
		return name
	}
	return "name-" + hex.EncodeToString(r.sum(name)[:12])
}

// NumberToken is the token that replaces name in a field of unsigned integer type t, an integer
// of t's width, so the redacted document still decodes; name itself on a nil Redactor.
func (r *Redactor) NumberToken(name string, t reflect.Type) string {
	if r == nil {
		return name
	}
	return strconv.FormatUint(binary.BigEndian.Uint64(r.sum(name))>>(64-t.Bits()), 10)
}

func (r *Redactor) sum(name string) []byte {
	m := hmac.New(sha256.New, r.key)
	m.Write([]byte(name))
	return m.Sum(nil)
}

// RedactJSON is doc, a JSON document of type t, cut to t: an object keeps only the keys of its
// type's fields, a value of another shape than its field's type becomes null, and every string of a
// field t's name tags mark as a name is replaced by its token, a number's in a number field
// encoded as a string, such as a device. dropped counts the keys and values
// cut, which a newer daemon's fields this build lacks become, since they may hold names.
func (r *Redactor) RedactJSON(doc []byte, t reflect.Type) (out []byte, dropped uint64, err error) {
	if r == nil {
		return doc, 0, nil
	}
	v, err := decodeAny(doc)
	if err != nil {
		return nil, 0, err
	}
	out, err = json.Marshal(r.byType(v, t, "", &dropped))
	return out, dropped, err
}

func decodeAny(doc []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(doc))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func (r *Redactor) byType(v any, t reflect.Type, tag reflect.StructTag, dropped *uint64) any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	stringy := t.Kind() == reflect.String || strings.Contains(tag.Get("json"), ",string")
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if stringy && tag.Get("name") == "yes" {
			if t.Kind() >= reflect.Uint && t.Kind() <= reflect.Uint64 {
				return r.NumberToken(x, t)
			}
			return r.Token(x)
		}
		if stringy {
			return x
		}
	case json.Number:
		if !stringy && t.Kind() >= reflect.Int && t.Kind() <= reflect.Float64 {
			return x
		}
	case bool:
		if t.Kind() == reflect.Bool {
			return x
		}
	case []any:
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			for i := range x {
				x[i] = r.byType(x[i], t.Elem(), tag, dropped)
			}
			return x
		}
	case map[string]any:
		if t.Kind() == reflect.Struct {
			out := make(map[string]any, len(x))
			for i := range t.NumField() {
				f := t.Field(i)
				key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if fv, ok := x[key]; ok {
					out[key] = r.byType(fv, f.Type, f.Tag, dropped)
				}
			}
			*dropped += uint64(len(x) - len(out))
			return out
		}
	}
	*dropped++
	return nil
}

// KubeField is a field of a Kubernetes object the support bundle keeps: its path from the object,
// dot-separated with [] for each element of a list, and whether it is a name.
type KubeField struct {
	Path string
	Name bool
}

var kubeCommon = []KubeField{{"kind", false}, {"metadata.name", true}, {"metadata.namespace", true}}

// KubeAllowlist is every field of each kind of object the support bundle keeps; nothing else of an
// object enters it. An event's message is free text that may hold any name, so it is one.
var KubeAllowlist = map[string][]KubeField{
	"Pod": append(kubeCommon, KubeField{"spec.nodeName", true}, KubeField{"status.phase", false},
		KubeField{"status.conditions[].type", false}, KubeField{"status.conditions[].status", false},
		KubeField{"spec.volumes[].name", true}, KubeField{"spec.volumes[].persistentVolumeClaim.claimName", true}),
	"PersistentVolumeClaim": append(kubeCommon, KubeField{"spec.volumeName", true}, KubeField{"spec.resources.requests.storage", false},
		KubeField{"status.phase", false}, KubeField{"status.capacity.storage", false}),
	"Node": append(kubeCommon, KubeField{"spec.taints[].key", false}, KubeField{"spec.taints[].value", true}, KubeField{"spec.taints[].effect", false},
		KubeField{"status.conditions[].type", false}, KubeField{"status.conditions[].status", false}),
	"VolumeAttachment": append(kubeCommon, KubeField{"spec.nodeName", true}, KubeField{"spec.source.persistentVolumeName", true},
		KubeField{"status.attached", false}),
	"Event": append(kubeCommon, KubeField{"involvedObject.kind", false}, KubeField{"involvedObject.name", true},
		KubeField{"involvedObject.namespace", true}, KubeField{"reason", false}, KubeField{"type", false},
		KubeField{"firstTimestamp", false}, KubeField{"lastTimestamp", false}, KubeField{"eventTime", false}, KubeField{"message", true}),
}

// FilterKube is the items of list, kubectl's JSON list of objects of kind, each cut to the fields
// the allowlist keeps for kind, their names replaced by r's tokens.
func (r *Redactor) FilterKube(kind string, list []byte) ([]byte, error) {
	fields, ok := KubeAllowlist[kind]
	if !ok {
		return nil, fmt.Errorf("no Kubernetes allowlist for kind %q", kind)
	}
	v, err := decodeAny(list)
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	items, _ := m["items"].([]any)
	out := make([]any, 0, len(items))
	for _, it := range items {
		kept := map[string]any{}
		for _, f := range fields {
			r.keep(kept, it, strings.Split(f.Path, "."), f.Name)
		}
		kept["kind"] = kind
		out = append(out, kept)
	}
	return json.Marshal(out)
}

// keep copies the value at path of src into dst, a name's as its token.
func (r *Redactor) keep(dst map[string]any, src any, path []string, name bool) {
	m, ok := src.(map[string]any)
	if !ok || len(path) == 0 {
		return
	}
	key, list := strings.CutSuffix(path[0], "[]")
	v, ok := m[key]
	if !ok {
		return
	}
	switch {
	case list:
		elems, ok := v.([]any)
		if !ok {
			return
		}
		to, _ := dst[key].([]any)
		for len(to) < len(elems) {
			to = append(to, map[string]any{})
		}
		for i, e := range elems {
			if len(path) == 1 {
				to[i] = r.scalar(e, name)
			} else if d, ok := to[i].(map[string]any); ok {
				r.keep(d, e, path[1:], name)
			}
		}
		dst[key] = to
	case len(path) == 1:
		dst[key] = r.scalar(v, name)
	default:
		d, ok := dst[key].(map[string]any)
		if !ok {
			d = map[string]any{}
			dst[key] = d
		}
		r.keep(d, v, path[1:], name)
	}
}

// scalar is v if it is a string, number or bool, a name's as its token, and nil for anything else,
// so an allowlisted path that holds an object keeps nothing of it.
func (r *Redactor) scalar(v any, name bool) any {
	switch x := v.(type) {
	case string:
		if name {
			return r.Token(x)
		}
		return x
	case json.Number:
		if name {
			return r.Token(x.String())
		}
		return x
	case bool:
		return x
	}
	return nil
}

// BundleManifest is a support bundle's manifest.json: the window, whether names are redacted and
// how many keys and values redaction cut, and which nodes the collector could reach and which
// Kubernetes reads failed.
type BundleManifest struct {
	Schema   string       `json:"schema" name:"no"`
	Since    string       `json:"since" name:"no"`
	Made     string       `json:"made" name:"no"`
	Redacted bool         `json:"redacted"`
	Dropped  uint64       `json:"dropped"`
	Nodes    []BundleNode `json:"nodes"`
	// Kube are the kubectl reads that failed, each its resource and how: "exit N", "timeout" or
	// "not run"; exec's text and kubectl's own output, which may name paths and objects, stay out.
	Kube []string `json:"kubectl_errors" name:"no"`
}

// BundleNode is a node the collector found: its admin address, and once it answered its ID, its
// directory in the bundle and the loops whose rings did not answer in time.
type BundleNode struct {
	Addr       string   `json:"addr" name:"yes"`
	Node       uint32   `json:"node"`
	Dir        string   `json:"dir" name:"no"`
	Error      string   `json:"error" name:"yes"`
	Unanswered []uint32 `json:"unanswered_loops"`
}
