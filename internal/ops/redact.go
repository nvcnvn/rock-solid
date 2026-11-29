package ops

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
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
	m := hmac.New(sha256.New, r.key)
	m.Write([]byte(name))
	return "name-" + hex.EncodeToString(m.Sum(nil)[:12])
}

// RedactJSON is doc, a JSON document of type t, with every string of a field t's name tags mark as
// a name replaced by its token; the facts schema's test holds every such field to a string.
func (r *Redactor) RedactJSON(doc []byte, t reflect.Type) ([]byte, error) {
	if r == nil {
		return doc, nil
	}
	v, err := decodeAny(doc)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r.byType(v, t, false))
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

func (r *Redactor) byType(v any, t reflect.Type, name bool) any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch x := v.(type) {
	case []any:
		if t.Kind() == reflect.Slice {
			for i := range x {
				x[i] = r.byType(x[i], t.Elem(), name)
			}
		}
	case map[string]any:
		if t.Kind() != reflect.Struct {
			return x
		}
		for i := range t.NumField() {
			f := t.Field(i)
			key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if fv, ok := x[key]; ok {
				x[key] = r.byType(fv, f.Type, f.Tag.Get("name") == "yes")
			}
		}
	case string:
		if name {
			return r.Token(x)
		}
	}
	return v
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
