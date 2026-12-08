// Package clean removes from an exported object everything the API server
// and the controllers filled in, so that the object reads like the manifest
// it was created from and can be applied again, to the same or to another
// cluster: server-maintained metadata, the status, bookkeeping annotations,
// allocated addresses, node assignments and the like.
//
// The functions work on the JSON form of an object (map[string]any, as in
// unstructured.Unstructured.Object) and never fail: a field that does not
// have the expected shape is left as it is.
package clean

import "strings"

// Options select the optional parts of cleaning.
type Options struct {
	// KeepStatus keeps the status of the object.
	KeepStatus bool
	// RemoveAnnotations lists more annotation keys to remove; an entry
	// ending in "*" matches every key with that prefix.
	RemoveAnnotations []string
	// RemoveLabels lists label keys to remove, in the same notation.
	RemoveLabels []string
}

// metadataFields are maintained by the API server; a manifest that carries
// them is refused (resourceVersion) or misleading (the rest).
// ownerReferences go as well: they name owners by uid, and no uid survives
// a restore.
var metadataFields = []string{
	"uid",
	"resourceVersion",
	"generation",
	"creationTimestamp",
	"deletionTimestamp",
	"deletionGracePeriodSeconds",
	"selfLink",
	"managedFields",
	"ownerReferences",
}

// transientFinalizers are set and removed by the control plane itself. A
// restored object must not wait for a deletion that is not happening.
var transientFinalizers = map[string]bool{
	"kubernetes.io/pvc-protection": true,
	"kubernetes.io/pv-protection":  true,
	"foregroundDeletion":           true,
	"orphan":                       true,
}

// bookkeepingAnnotations record what a tool or a controller did to the
// object in the cluster it was exported from.
var bookkeepingAnnotations = map[string]bool{
	"kubectl.kubernetes.io/last-applied-configuration": true,
	"deployment.kubernetes.io/revision":                true,
	"control-plane.alpha.kubernetes.io/leader":         true,
	"pv.kubernetes.io/bind-completed":                  true,
	"pv.kubernetes.io/bound-by-controller":             true,
	"volume.kubernetes.io/selected-node":               true,
	provisionerAnnotation:                              true,
	betaProvisionerAnnotation:                          true,
}

// Object returns a cleaned deep copy of obj; obj is not modified. It never
// fails and never panics: a field that does not have the expected shape is
// left as it is.
func Object(obj map[string]any, opts Options) map[string]any {
	out := copyMap(obj)
	if meta, ok := out["metadata"].(map[string]any); ok {
		cleanMetadata(meta, opts)
	}
	if !opts.KeepStatus {
		delete(out, "status")
	}
	dropNullTimestamps(out)
	// The rules of a kind may depend on what the general rules removed
	// (a claim's provisioner annotation), so they also see the original.
	cleanKind(out, obj)
	return out
}

func cleanMetadata(meta map[string]any, opts Options) {
	for _, field := range metadataFields {
		delete(meta, field)
	}
	// With a name the prefix it was generated from only invites a second
	// object; without one the prefix is all the object has.
	if name, ok := meta["name"].(string); ok && name != "" {
		delete(meta, "generateName")
	}
	filterList(meta, "finalizers", func(item any) bool {
		name, ok := item.(string)
		return ok && transientFinalizers[name]
	})
	filterMap(meta, "annotations", func(key string) bool {
		return bookkeepingAnnotations[key] || matchesAny(opts.RemoveAnnotations, key)
	})
	filterMap(meta, "labels", func(key string) bool {
		return matchesAny(opts.RemoveLabels, key)
	})
}

// matchesAny reports whether key equals an entry, or starts with the prefix
// of an entry that ends in "*".
func matchesAny(entries []string, key string) bool {
	for _, entry := range entries {
		if prefix, isPrefix := strings.CutSuffix(entry, "*"); isPrefix {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		} else if entry == key {
			return true
		}
	}
	return false
}

// dropNullTimestamps removes "creationTimestamp: null" from every nested
// metadata map: the zero time of templates, which carry metadata but are
// never stored as objects of their own.
func dropNullTimestamps(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if meta, ok := child.(map[string]any); ok && key == "metadata" {
				if ts, found := meta["creationTimestamp"]; found && ts == nil {
					delete(meta, "creationTimestamp")
				}
			}
			dropNullTimestamps(child)
		}
	case []any:
		for _, child := range v {
			dropNullTimestamps(child)
		}
	}
}

// filterMap removes the keys that drop selects from the map parent[field],
// and the map itself when nothing is left in it.
func filterMap(parent map[string]any, field string, drop func(key string) bool) {
	m, ok := parent[field].(map[string]any)
	if !ok {
		return
	}
	for key := range m {
		if drop(key) {
			delete(m, key)
		}
	}
	if len(m) == 0 {
		delete(parent, field)
	}
}

// filterList removes the items that drop selects from the list
// parent[field], and the list itself when nothing is left in it.
func filterList(parent map[string]any, field string, drop func(item any) bool) {
	list, ok := parent[field].([]any)
	if !ok {
		return
	}
	kept := make([]any, 0, len(list))
	for _, item := range list {
		if !drop(item) {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		delete(parent, field)
		return
	}
	parent[field] = kept
}

// nestedMap returns the map found by following fields from m, or nil when
// a step is missing or not a map.
func nestedMap(m map[string]any, fields ...string) map[string]any {
	for _, field := range fields {
		next, ok := m[field].(map[string]any)
		if !ok {
			return nil
		}
		m = next
	}
	return m
}

// copyMap copies the maps and lists of a JSON value; everything else is a
// scalar and shared. Unlike the deep copy of apimachinery it accepts any
// value, so that cleaning cannot panic on an object that was built by hand.
func copyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for key, value := range m {
		out[key] = copyValue(value)
	}
	return out
}

func copyValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return copyMap(v)
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = copyValue(item)
		}
		return out
	}
	return value
}
