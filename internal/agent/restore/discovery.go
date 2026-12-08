package restore

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"

	"github.com/Shavell/kbo/internal/filter"
)

// resolver knows which resources the cluster serves and in which versions.
// A backup may come from a cluster that served a resource in a version
// this cluster no longer has.
type resolver struct {
	disco  discovery.DiscoveryInterface
	served map[schema.GroupResource]servedVersions
}

// servedVersions are the versions a cluster serves one resource in.
type servedVersions struct {
	versions map[string]struct{}
	// preferred is the version the server prefers among them.
	preferred string
}

// refresh reads the resources of the cluster again. Group versions whose
// resources cannot be listed (an aggregated API that is down, for example)
// are returned, sorted, and do not fail the refresh: only their objects
// cannot be restored.
func (r *resolver) refresh(ctx context.Context) (unavailable []string, err error) {
	if cached, ok := r.disco.(discovery.CachedDiscoveryInterface); ok {
		cached.Invalidate()
	}
	groups, lists, err := discovery.ToDiscoveryInterfaceWithContext(r.disco).ServerGroupsAndResourcesWithContext(ctx)
	failed, partial := discovery.GroupDiscoveryFailedErrorGroups(err)
	if err != nil && !partial {
		return nil, err
	}
	for gv := range failed {
		unavailable = append(unavailable, gv.String())
	}
	sort.Strings(unavailable)

	// The versions of each group in the order the server prefers them.
	preference := map[string][]string{}
	for _, g := range groups {
		order := []string{g.PreferredVersion.Version}
		for _, v := range g.Versions {
			if v.Version != g.PreferredVersion.Version {
				order = append(order, v.Version)
			}
		}
		preference[g.Name] = order
	}

	served := map[schema.GroupResource]servedVersions{}
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for _, res := range list.APIResources {
			if strings.Contains(res.Name, "/") {
				continue // a subresource
			}
			gr := schema.GroupResource{Group: gv.Group, Resource: res.Name}
			sv, ok := served[gr]
			if !ok {
				sv = servedVersions{versions: map[string]struct{}{}}
			}
			sv.versions[gv.Version] = struct{}{}
			served[gr] = sv
		}
	}
	for gr, sv := range served {
		sv.preferred = preferredVersion(sv.versions, preference[gr.Group])
		served[gr] = sv
	}
	r.served = served
	return unavailable, nil
}

// preferredVersion returns the first version of order that is among
// versions. A resource list of a group the server did not announce has no
// order; the choice is then the first by name, so that it is stable.
func preferredVersion(versions map[string]struct{}, order []string) string {
	for _, v := range order {
		if _, ok := versions[v]; ok {
			return v
		}
	}
	names := make([]string, 0, len(versions))
	for v := range versions {
		names = append(names, v)
	}
	sort.Strings(names)
	return names[0]
}

// serves reports whether the cluster serves the resource in any version.
func (r *resolver) serves(group, resource string) bool {
	_, ok := r.served[schema.GroupResource{Group: group, Resource: resource}]
	return ok
}

// resolve returns the resource to send an object of the backup to: in the
// version of the backup when the cluster serves it, otherwise in the
// version the cluster prefers.
func (r *resolver) resolve(group, version, resource string) (schema.GroupVersionResource, error) {
	gr := schema.GroupResource{Group: group, Resource: resource}
	sv, ok := r.served[gr]
	if !ok {
		return schema.GroupVersionResource{}, fmt.Errorf("the cluster does not serve %s", filter.Resource{Group: group, Resource: resource})
	}
	if _, ok := sv.versions[version]; !ok {
		version = sv.preferred
	}
	return gr.WithVersion(version), nil
}
