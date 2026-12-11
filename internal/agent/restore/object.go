package restore

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/application"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// provisionedByAnnotation is set on a PersistentVolume that a provisioner
// created for a claim. Such a volume is never restored: the claim gets a
// new one from its storage class.
const provisionedByAnnotation = "pv.kubernetes.io/provisioned-by"

// decodeObject parses the YAML file of one object.
func decodeObject(data []byte) (map[string]any, error) {
	converted, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("the file is not valid YAML: %w", err)
	}
	// This decoder keeps whole numbers as int64, as the API machinery
	// expects them in an unstructured object.
	var obj map[string]any
	if err := utiljson.Unmarshal(converted, &obj); err != nil {
		return nil, fmt.Errorf("the file does not hold an object: %w", err)
	}
	if obj == nil {
		return nil, errors.New("the file does not hold an object")
	}
	return obj, nil
}

// checkRecord verifies that obj is the object its index record describes.
// The plan was made from the record, so a file that holds something else
// must not be applied in its place.
func checkRecord(e layout.ManifestEntry, obj map[string]any) error {
	apiVersion, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)
	metadata, _ := obj["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)
	namespace, _ := metadata["namespace"].(string)
	want := schema.GroupVersion{Group: e.Group, Version: e.Version}.String()
	if apiVersion != want || kind != e.Kind || name != e.Name || namespace != e.Namespace {
		return fmt.Errorf("the file holds %s, its index record says %s",
			describe(apiVersion, kind, namespace, name), describe(want, e.Kind, e.Namespace, e.Name))
	}
	return nil
}

func describe(apiVersion, kind, namespace, name string) string {
	if namespace != "" {
		name = namespace + "/" + name
	}
	return fmt.Sprintf("%s %s %q", apiVersion, kind, name)
}

// objectLabels returns the labels of obj. Values that are not strings are
// not labels and are left out.
func objectLabels(obj map[string]any) labels.Set {
	stored, _, _ := unstructured.NestedMap(obj, "metadata", "labels")
	set := labels.Set{}
	for k, v := range stored {
		if s, ok := v.(string); ok {
			set[k] = s
		}
	}
	return set
}

// wanted reports whether the object of a planned item is restored, now
// that the object itself is known, and if not, why.
func (r *runner) wanted(it *item, obj map[string]any) (bool, string) {
	if it.required {
		return true, ""
	}
	res := filter.Resource{Group: it.entry.Group, Resource: it.entry.Resource}
	if it.entry.Namespace == "" && res == resVolumes {
		if _, dynamic, _ := unstructured.NestedFieldNoCopy(obj, "metadata", "annotations", provisionedByAnnotation); dynamic {
			return false, "a dynamically provisioned PersistentVolume is never restored: its claim gets a new one"
		}
		namespace, _, _ := unstructured.NestedString(obj, "spec", "claimRef", "namespace")
		name, _, _ := unstructured.NestedString(obj, "spec", "claimRef", "name")
		if _, bound := r.plan.claims[claimKey{namespace, name}]; bound {
			return true, ""
		}
		switch {
		case r.sel.objects != nil && !r.sel.names(it.entry):
			return false, ""
		case r.sel.objects == nil && (r.sel.policy != kbov1.ClusterResourcesAll || !r.sel.resource(res)):
			return false, ""
		case !r.sel.resource(res):
			return false, "left out by the resource filter"
		}
	}
	if !r.sel.labels.Matches(objectLabels(obj)) {
		return false, "left out by the label selector"
	}
	return true, ""
}

// prepare turns a stored object into the one that is sent to the cluster:
// cleaned, without the fields only a server sets, labelled with the
// Restore and moved to the namespace the mapping gives it.
func (r *runner) prepare(e layout.ManifestEntry, obj map[string]any) (map[string]any, error) {
	if r.opts.Clean != nil {
		obj = r.opts.Clean(obj)
	}
	metadata, ok := obj["metadata"].(map[string]any)
	if !ok {
		return nil, errors.New("the object has no metadata")
	}
	// The backup may have been stored without cleaning, and the cleaning
	// of the caller may keep some of these (the status, for one). A server
	// refuses or misreads them on a create.
	for _, field := range []string{"resourceVersion", "uid", "creationTimestamp", "managedFields", "ownerReferences"} {
		delete(metadata, field)
	}
	delete(obj, "status")

	stored, ok := metadata["labels"].(map[string]any)
	if !ok {
		if metadata["labels"] != nil {
			return nil, errors.New("metadata.labels is not a map")
		}
		stored = map[string]any{}
		metadata["labels"] = stored
	}
	stored[kbov1.LabelRestore] = r.opts.Restore

	r.mapping.rewrite(e, obj, metadata)
	return obj, nil
}

// namespaceMapping maps namespaces of the backup to namespaces of the
// cluster. A namespace without an entry keeps its name.
type namespaceMapping map[string]string

// target returns the name in the cluster of a namespace of the backup.
func (m namespaceMapping) target(namespace string) string {
	if to := m[namespace]; to != "" {
		return to
	}
	return namespace
}

// rewrite applies the mapping to every place of obj that names a
// namespace: its own, the name of a Namespace, the subjects of role
// bindings and the claim a PersistentVolume is bound to.
func (m namespaceMapping) rewrite(e layout.ManifestEntry, obj, metadata map[string]any) {
	if len(m) == 0 {
		return
	}
	if namespace, _ := metadata["namespace"].(string); namespace != "" {
		metadata["namespace"] = m.target(namespace)
	}
	// An object of a Helm release names the namespace of its release; it
	// moves with the release's namespace.
	if annotations, _ := metadata["annotations"].(map[string]any); annotations != nil {
		if namespace, _ := annotations[application.AnnotationReleaseNamespace].(string); namespace != "" {
			annotations[application.AnnotationReleaseNamespace] = m.target(namespace)
		}
	}
	switch (filter.Resource{Group: e.Group, Resource: e.Resource}) {
	case resNamespaces:
		if name, _ := metadata["name"].(string); name != "" && e.Namespace == "" {
			metadata["name"] = m.target(name)
		}
	case resRoleBindings, resClusterRoleBindings:
		subjects, _ := obj["subjects"].([]any)
		for _, s := range subjects {
			m.rewriteNamespace(s)
		}
	case resVolumes:
		spec, _ := obj["spec"].(map[string]any)
		m.rewriteNamespace(spec["claimRef"])
	}
}

// rewriteNamespace maps the field "namespace" of ref, if ref is a map that
// names a namespace.
func (m namespaceMapping) rewriteNamespace(ref any) {
	fields, _ := ref.(map[string]any)
	if namespace, _ := fields["namespace"].(string); namespace != "" {
		fields["namespace"] = m.target(namespace)
	}
}

// identity returns the report entry of the object of an index record, as
// it is called in the cluster.
func (r *runner) identity(e layout.ManifestEntry) layout.ReportObject {
	res := filter.Resource{Group: e.Group, Resource: e.Resource}
	name := e.Name
	if res == resNamespaces && e.Namespace == "" {
		name = r.mapping.target(name)
	}
	namespace := e.Namespace
	if namespace != "" {
		namespace = r.mapping.target(namespace)
	}
	return layout.ReportObject{Resource: res.String(), Namespace: namespace, Name: name}
}
