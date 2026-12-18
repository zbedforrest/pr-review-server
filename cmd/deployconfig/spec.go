package main

import (
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type node = map[string]any

var placeholder = regexp.MustCompile(`\$\{(PRISM_[A-Z0-9_]+)\}`)

// optionalPlaceholders may be unset or empty. An env entry whose whole value
// is one of them is then left out of the rendered spec.
var optionalPlaceholders = map[string]bool{"PRISM_REVIEW_EXTRA_TARGETS": true}

// Server-written fields that differ on every deploy and say nothing about config.
var (
	volatileAnnotations = []string{
		"run.googleapis.com/client-name", "run.googleapis.com/client-version",
		"run.googleapis.com/ingress-status", "run.googleapis.com/urls",
		"run.googleapis.com/operation-id", "run.googleapis.com/lastModifier",
		"serving.knative.dev/creator", "serving.knative.dev/lastModifier",
	}
	volatileLabels = []string{
		"cloud.googleapis.com/location", "client.knative.dev/nonce",
		"run.googleapis.com/startupProbeType",
	}
	volatileMetadata = []string{"namespace", "uid", "resourceVersion", "generation", "creationTimestamp", "selfLink"}
)

type Traffic struct {
	Revision    string
	PinRevision string
	Tag         string
}

func placeholderValues(environ []string) map[string]string {
	vals := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "PRISM_") {
			vals[k] = v
		}
	}
	return vals
}

// Render substitutes placeholders inside parsed string scalars, so a value can
// hold any characters without breaking the YAML, and sets the revision name and
// traffic. Every placeholder must resolve to a non-empty value, except an
// optional one that is a whole env value, whose entry is dropped instead.
func Render(raw []byte, vals map[string]string, t Traffic) (node, error) {
	var svc node
	if err := yaml.Unmarshal(raw, &svc); err != nil {
		return nil, err
	}
	dropEmptyOptionalEnv(svc, vals)
	var missing []string
	resolved := substitute(svc, vals, &missing).(node)
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("unset placeholders: %s", strings.Join(uniq(missing), ", "))
	}
	if t.PinRevision != "" && t.Revision == "" {
		return nil, fmt.Errorf("-pin needs -revision")
	}
	if t.Tag != "" && (t.PinRevision == "" || t.Revision == "") {
		return nil, fmt.Errorf("-tag needs -pin and -revision")
	}
	if t.Revision != "" {
		child(child(resolved, "spec"), "template", "metadata")["name"] = t.Revision
	}
	spec := child(resolved, "spec")
	switch {
	case t.PinRevision != "":
		next := node{"revisionName": t.Revision, "percent": 0}
		if t.Tag != "" {
			next["tag"] = t.Tag
		}
		spec["traffic"] = []any{node{"revisionName": t.PinRevision, "percent": 100}, next}
	default:
		spec["traffic"] = []any{node{"latestRevision": true, "percent": 100}}
	}
	return resolved, nil
}

func dropEmptyOptionalEnv(svc node, vals map[string]string) {
	c := container(svc)
	env, ok := c["env"].([]any)
	if !ok {
		return
	}
	kept := make([]any, 0, len(env))
	for _, e := range env {
		m, _ := e.(node)
		value, _ := m["value"].(string)
		if sub := placeholder.FindStringSubmatch(value); sub != nil && sub[0] == value && optionalPlaceholders[sub[1]] && vals[sub[1]] == "" {
			continue
		}
		kept = append(kept, e)
	}
	c["env"] = kept
}

func substitute(v any, vals map[string]string, missing *[]string) any {
	switch x := v.(type) {
	case node:
		for k, child := range x {
			x[k] = substitute(child, vals, missing)
		}
		return x
	case []any:
		for i, child := range x {
			x[i] = substitute(child, vals, missing)
		}
		return x
	case string:
		return placeholder.ReplaceAllStringFunc(x, func(m string) string {
			name := placeholder.FindStringSubmatch(m)[1]
			val, ok := vals[name]
			if !ok || val == "" {
				*missing = append(*missing, name)
				return m
			}
			return val
		})
	default:
		return v
	}
}

// Reroll turns a saved live spec into one that starts a fresh revision of the
// same config and image with all traffic. A fresh revision is the only way back
// after a failed deploy: the poller lease refuses an older boot generation.
func Reroll(live node, revision string) node {
	svc := normalize(live)
	child(child(svc, "spec"), "template", "metadata")["name"] = revision
	child(svc, "spec")["traffic"] = []any{node{"latestRevision": true, "percent": 100}}
	return svc
}

// Diff lists what would change going from live to want, naming fields and env
// vars but never printing values.
func Diff(want, live node) []string {
	w, l := normalize(want), normalize(live)
	var out []string
	wi, li := imageOf(w), imageOf(l)
	if wi != li {
		out = append(out, fmt.Sprintf("image: %s -> %s", li, wi))
	}
	we, le := envMap(w), envMap(l)
	for _, name := range sortedKeys(we, le) {
		a, inW := we[name]
		b, inL := le[name]
		switch {
		case !inL:
			out = append(out, "env "+name+": added")
		case !inW:
			out = append(out, "env "+name+": removed")
		case !reflect.DeepEqual(a, b):
			out = append(out, "env "+name+": changed")
		}
	}
	stripEnvAndImage(w)
	stripEnvAndImage(l)
	delete(child(w, "spec"), "traffic")
	delete(child(l, "spec"), "traffic")
	delete(child(child(w, "spec"), "template", "metadata"), "name")
	delete(child(child(l, "spec"), "template", "metadata"), "name")
	walkDiff("", w, l, &out)
	return out
}

func normalize(in node) node {
	svc := deepCopy(in).(node)
	delete(svc, "status")
	scrubMetadata(child(svc, "metadata"))
	scrubMetadata(child(child(svc, "spec"), "template", "metadata"))
	return svc
}

func scrubMetadata(md node) {
	for _, k := range volatileMetadata {
		delete(md, k)
	}
	for _, field := range []struct {
		key  string
		drop []string
	}{{"annotations", volatileAnnotations}, {"labels", volatileLabels}} {
		m, ok := md[field.key].(node)
		if !ok {
			continue
		}
		for _, k := range field.drop {
			delete(m, k)
		}
		if len(m) == 0 {
			delete(md, field.key)
		}
	}
}

func container(svc node) node {
	cs, _ := child(child(svc, "spec"), "template", "spec")["containers"].([]any)
	if len(cs) == 0 {
		return node{}
	}
	c, _ := cs[0].(node)
	if c == nil {
		return node{}
	}
	return c
}

func imageOf(svc node) string {
	s, _ := container(svc)["image"].(string)
	return s
}

func envMap(svc node) map[string]any {
	out := map[string]any{}
	env, _ := container(svc)["env"].([]any)
	for _, e := range env {
		m, _ := e.(node)
		name, _ := m["name"].(string)
		if v, ok := m["valueFrom"]; ok {
			out[name] = v
		} else {
			out[name] = fmt.Sprint(m["value"])
		}
	}
	return out
}

func stripEnvAndImage(svc node) {
	c := container(svc)
	delete(c, "env")
	delete(c, "image")
}

func walkDiff(path string, a, b any, out *[]string) {
	am, aok := a.(node)
	bm, bok := b.(node)
	if aok && bok {
		for _, k := range sortedKeys(am, bm) {
			walkDiff(join(path, k), am[k], bm[k], out)
		}
		return
	}
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok && len(as) == len(bs) {
		for i := range as {
			walkDiff(fmt.Sprintf("%s[%d]", path, i), as[i], bs[i], out)
		}
		return
	}
	if fmt.Sprint(a) != fmt.Sprint(b) {
		*out = append(*out, path+": changed")
	}
}

func child(m node, keys ...string) node {
	cur := m
	for _, k := range keys {
		next, ok := cur[k].(node)
		if !ok {
			next = node{}
			cur[k] = next
		}
		cur = next
	}
	return cur
}

func deepCopy(v any) any {
	switch x := v.(type) {
	case node:
		out := node{}
		for k, c := range x {
			out[k] = deepCopy(c)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, c := range x {
			out[i] = deepCopy(c)
		}
		return out
	default:
		return v
	}
}

func sortedKeys[V any](maps ...map[string]V) []string {
	seen := map[string]bool{}
	var keys []string
	for _, m := range maps {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func uniq(s []string) []string {
	var out []string
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func readYAML(path string) (node, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var n node
	if err := yaml.Unmarshal(raw, &n); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return n, nil
}

func writeYAML(out io.Writer, n node) error {
	enc := yaml.NewEncoder(out)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return err
	}
	return enc.Close()
}
