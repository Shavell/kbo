package manifests

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/clean"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// ownedKinds are recreated by the controller that owns them; restoring
// them next to their owner would make two of each.
var ownedKinds = map[filter.Resource]bool{
	{Resource: "pods"}:                               true,
	{Group: "apps", Resource: "replicasets"}:         true,
	{Group: "apps", Resource: "controllerrevisions"}: true,
	{Group: "batch", Resource: "jobs"}:               true,
}

const (
	flowControlGroup    = "flowcontrol.apiserver.k8s.io"
	autoUpdateSpec      = "apf.kubernetes.io/autoupdate-spec"
	automanagedService  = "kube-aggregator.kubernetes.io/automanaged"
	rootCAConfigMapName = "kube-root-ca.crt"
)

// leftOut reports whether the object is one the cluster makes by itself:
// it comes back on its own, and a copy from another time or cluster would
// only fight the controller that maintains it.
func leftOut(r filter.Resource, obj *unstructured.Unstructured) bool {
	// A VolumeSnapshot or temporary claim of a backup in progress: a copy
	// would take a snapshot again, or wait for one that is gone.
	if labels := obj.GetLabels(); labels[kbov1.LabelManagedBy] == kbov1.ManagedByValue &&
		labels[kbov1.LabelComponent] == kbov1.ComponentVolumeSnapshot {
		return true
	}
	switch {
	case ownedKinds[r]:
		for _, owner := range obj.GetOwnerReferences() {
			if owner.Controller != nil && *owner.Controller {
				return true
			}
		}
	case r == filter.Resource{Resource: "configmaps"}:
		return obj.GetName() == rootCAConfigMapName
	case r == filter.Resource{Group: "apiregistration.k8s.io", Resource: "apiservices"}:
		_, automanaged := obj.GetLabels()[automanagedService]
		return automanaged
	case r.Group == flowControlGroup && (r.Resource == "flowschemas" || r.Resource == "prioritylevelconfigurations"):
		return obj.GetAnnotations()[autoUpdateSpec] == "true"
	}
	return false
}

// file is one entry of the archive: an object as YAML.
type file struct {
	entry layout.ManifestEntry
	data  []byte
}

// render turns an object that was listed in namespace (empty for a
// cluster-scoped resource) into its file. It returns false for an object
// that does not belong in the archive; when that is not by design, it is
// reported.
func (e *exporter) render(r resource, namespace string, obj *unstructured.Unstructured) (file, bool) {
	name := obj.GetName()
	if r.namespaced && obj.GetNamespace() != namespace {
		e.report.warn(fmt.Sprintf("%s is left out: the list returned it with the namespace %q",
			describe(r, namespace, name), obj.GetNamespace()))
		return file{}, false
	}
	if !safeSegment(name) {
		e.report.warn(fmt.Sprintf("%s is left out: its name cannot be part of a path in the archive",
			describe(r, namespace, name)))
		return file{}, false
	}
	// A Namespace is exported with its contents or not at all.
	if r.Resource == namespaces.Resource && !e.inNamespace(name) {
		return file{}, false
	}
	if leftOut(r.Resource, obj) {
		return file{}, false
	}

	// An item of a list may come without the type the list implies; the
	// file is of no use without it.
	if obj.GetAPIVersion() == "" {
		obj.SetAPIVersion(r.gvr().GroupVersion().String())
	}
	if obj.GetKind() == "" {
		obj.SetKind(r.kind)
	}
	if obj.GetKind() == "" {
		e.report.warn(fmt.Sprintf("%s is left out: neither the object nor the discovery of its resource says what kind it is",
			describe(r, namespace, name)))
		return file{}, false
	}
	content := obj.Object
	if e.cleaned {
		content = clean.Object(content, e.cleanOptions)
	}
	data, err := yaml.Marshal(content)
	if err != nil {
		e.report.warn(fmt.Sprintf("%s is left out: %v", describe(r, namespace, name), err))
		return file{}, false
	}
	return file{
		entry: layout.ManifestEntry{
			Group:     r.Group,
			Version:   r.version,
			Kind:      obj.GetKind(),
			Resource:  r.Resource.Resource,
			Namespace: namespace,
			Name:      name,
			Path:      layout.ManifestPath(r.Group, r.Resource.Resource, namespace, name),
		},
		data: data,
	}, true
}

// describe names an object in a warning.
func describe(r resource, namespace, name string) string {
	if namespace == "" {
		return fmt.Sprintf("%s %q", r, name)
	}
	return fmt.Sprintf("%s %q in namespace %q", r, name, namespace)
}

// safeSegment reports whether s can be one segment of a path in the
// archive. The API server refuses names that fail this, but the archive is
// unpacked with ordinary tools, and one entry that leaves its directory is
// one too many.
func safeSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}
