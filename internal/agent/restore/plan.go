package restore

import (
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/labels"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// systemNamespaces are restored only when includedNamespaces names them:
// they belong to the cluster, not to its workloads.
var systemNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// neverRestored are resource types an API server serves read-only. kbo
// 0.5.0 and older exported them; restoring them could only fail.
var neverRestored = map[filter.Resource]bool{
	{Resource: "componentstatuses"}: true,
}

// ownObject reports whether an index record is one of kbo's own objects:
// an object of a kind of kbo's API group (BackupStorage, BackupSchedule),
// or the CustomResourceDefinition of such a kind. They belong to the
// operator that runs the restore, as it is configured now; a storage or
// a schedule brought back from a backup points at a destination as it was
// then (a schedule restored onto a read-only storage fails every run).
// The manifests agent exports them, but they are restored only when
// includedResources names their resource type.
func ownObject(e layout.ManifestEntry) bool {
	return e.Group == kbov1.GroupName ||
		(filter.Resource{Group: e.Group, Resource: e.Resource} == resDefinitions && strings.HasSuffix(e.Name, "."+kbov1.GroupName))
}

// selection is the compiled form of what the Restore selects.
type selection struct {
	stage Stage
	// namespace reports whether a namespace of the backup is restored.
	namespace func(string) bool
	// resource reports whether a resource type passes the resource filter.
	resource func(filter.Resource) bool
	// excluded reports whether the resource filter excludes a type. What
	// selected objects depend on is restored unless it is excluded.
	excluded func(filter.Resource) bool
	// named reports whether includedResources names a resource type
	// itself, not through a wildcard: kbo's own objects need that.
	named  func(filter.Resource) bool
	labels labels.Selector
	policy kbov1.ClusterResourcesPolicy
}

func newSelection(opts Options, selector labels.Selector) selection {
	spec := opts.Spec
	selected := filter.Namespaces(spec.NamespaceFilter)
	system := map[string]struct{}{}
	for _, ns := range systemNamespaces {
		system[ns] = struct{}{}
	}
	if opts.OperatorNamespace != "" {
		system[opts.OperatorNamespace] = struct{}{}
	}
	notExcluded := filter.Resources(kbov1.ResourceFilter{ExcludedResources: spec.Manifests.ExcludedResources})
	return selection{
		stage: opts.Stage,
		namespace: func(ns string) bool {
			if _, ok := system[ns]; ok && !filter.NamesNamespace(spec.NamespaceFilter, ns) {
				return false
			}
			return selected(ns)
		},
		resource: filter.Resources(spec.Manifests.ResourceFilter),
		excluded: func(res filter.Resource) bool { return !notExcluded(res) },
		named:    func(res filter.Resource) bool { return filter.NamesResource(spec.Manifests.ResourceFilter, res) },
		labels:   selector,
		policy:   spec.Manifests.ClusterResourcesOrDefault(),
	}
}

// leavesOut reports whether the run leaves out the object of an index
// record whatever else selects it: a type an API server serves read-only,
// or one of kbo's own objects whose type includedResources does not name.
func (s selection) leavesOut(e layout.ManifestEntry) bool {
	res := filter.Resource{Group: e.Group, Resource: e.Resource}
	return neverRestored[res] || (ownObject(e) && !s.named(res))
}

// includes reports whether the run applies the objects of bucket b.
func (s selection) includes(b bucket) bool {
	return s.stage == StageAll || s.stage == b.stage()
}

// item is one object of the archive the run may apply.
type item struct {
	entry  layout.ManifestEntry
	bucket bucket
	// required marks what selected objects depend on. It is applied
	// whatever the inclusions and the label selector say.
	required bool
	// done is set when the object streamed by, so that a path that occurs
	// twice in an archive is applied once.
	done bool
}

// claimKey names a PersistentVolumeClaim of the backup.
type claimKey struct{ namespace, name string }

// plan is what a run applies, decided from the index. The label selector
// and the rules for PersistentVolumes need the object itself and are
// evaluated when it streams by (runner.wanted).
type plan struct {
	// items by the path of their file in the archive.
	items map[string]*item
	// pending counts the items of each bucket that did not stream by yet.
	pending [bucketCount]int
	// claims are the selected PersistentVolumeClaims; a statically
	// provisioned PersistentVolume bound to one of them is restored.
	claims map[claimKey]struct{}
	// bareNamespaces are the selected namespaces that have objects but no
	// Namespace object in the archive, sorted. They are created empty.
	bareNamespaces []string
}

func newPlan(index layout.ManifestIndex, sel selection) *plan {
	p := &plan{items: map[string]*item{}, claims: map[claimKey]struct{}{}}

	// First the namespaced objects: what they select decides which
	// cluster-scoped objects are needed.
	populated := map[string]struct{}{}   // selected namespaces with selected objects
	definitions := map[string]struct{}{} // names of the definitions of selected custom resources
	archived := map[string]struct{}{}    // namespaces that have a Namespace object
	for _, e := range index.Objects {
		res := filter.Resource{Group: e.Group, Resource: e.Resource}
		if sel.leavesOut(e) {
			continue
		}
		if e.Namespace == "" {
			if res == resNamespaces {
				archived[e.Name] = struct{}{}
			}
			continue
		}
		if !sel.namespace(e.Namespace) || !sel.resource(res) {
			continue
		}
		populated[e.Namespace] = struct{}{}
		if e.Group != "" {
			// A definition is called <plural>.<group>.
			definitions[res.String()] = struct{}{}
		}
		if res == resClaims {
			p.claims[claimKey{e.Namespace, e.Name}] = struct{}{}
		}
		p.add(e, false, sel)
	}

	for _, e := range index.Objects {
		res := filter.Resource{Group: e.Group, Resource: e.Resource}
		if e.Namespace != "" || sel.leavesOut(e) {
			continue
		}
		_, needed := definitions[e.Name]
		switch {
		case res == resNamespaces:
			if sel.namespace(e.Name) && !sel.excluded(res) {
				p.add(e, true, sel)
			}
		case sel.policy == kbov1.ClusterResourcesNone:
			// Nothing but the Namespace objects.
		case res == resDefinitions && needed && !sel.excluded(res):
			p.add(e, true, sel)
		case res == resVolumes:
			// Whether a volume is restored depends on its provisioning
			// and its claim, which only the object tells.
			if !sel.excluded(res) {
				p.add(e, false, sel)
			}
		case sel.policy == kbov1.ClusterResourcesAll && sel.resource(res):
			p.add(e, false, sel)
		}
	}

	if sel.includes(bucketNamespaces) && !sel.excluded(resNamespaces) {
		for ns := range populated {
			if _, ok := archived[ns]; !ok {
				p.bareNamespaces = append(p.bareNamespaces, ns)
			}
		}
		sort.Strings(p.bareNamespaces)
	}
	return p
}

// add plans the object of an index record if its bucket belongs to the
// stage of the run.
func (p *plan) add(e layout.ManifestEntry, required bool, sel selection) {
	b := bucketOf(filter.Resource{Group: e.Group, Resource: e.Resource})
	if !sel.includes(b) {
		return
	}
	p.items[e.Path] = &item{entry: e, bucket: b, required: required}
	p.pending[b]++
}
