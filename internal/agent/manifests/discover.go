package manifests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// neverExported are resource types that describe the running cluster, not
// what was put into it: they are rebuilt by the cluster they belong to and
// wrong in any other. kbo's own Backups and Restores are among them: a
// backup is described by its index, not by an object in another backup.
// They are exported only when includedResources names them.
var neverExported = map[filter.Resource]bool{
	{Resource: "events"}:                                                   true,
	{Group: "events.k8s.io", Resource: "events"}:                           true,
	{Resource: "nodes"}:                                                    true,
	{Resource: "componentstatuses"}:                                        true,
	{Resource: "endpoints"}:                                                true,
	{Group: "coordination.k8s.io", Resource: "leases"}:                     true,
	{Group: "discovery.k8s.io", Resource: "endpointslices"}:                true,
	{Group: "storage.k8s.io", Resource: "csinodes"}:                        true,
	{Group: "storage.k8s.io", Resource: "csistoragecapacities"}:            true,
	{Group: "storage.k8s.io", Resource: "volumeattachments"}:               true,
	{Group: "certificates.k8s.io", Resource: "certificatesigningrequests"}: true,
	{Group: "networking.k8s.io", Resource: "ipaddresses"}:                  true,
	{Group: "networking.k8s.io", Resource: "servicecidrs"}:                 true,
	{Group: "resource.k8s.io", Resource: "resourceslices"}:                 true,
	{Group: kbov1.GroupName, Resource: "backups"}:                          true,
	{Group: kbov1.GroupName, Resource: "restores"}:                         true,
}

// neverExportedGroups hold measurements only.
var neverExportedGroups = map[string]bool{
	"metrics.k8s.io":          true,
	"custom.metrics.k8s.io":   true,
	"external.metrics.k8s.io": true,
}

// resource is one resource type the export reads, in the version the
// server prefers.
type resource struct {
	filter.Resource
	version    string
	kind       string
	namespaced bool
}

func (r resource) gvr() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: r.Group, Version: r.version, Resource: r.Resource.Resource}
}

// dir returns the directory of the resource's files below "cluster" or
// below a namespace, with a trailing slash: sorting resources by it sorts
// their files by path.
func (r resource) dir() string {
	group := r.Group
	if group == "" {
		group = layout.CoreGroupDir
	}
	return group + "/" + r.Resource.Resource + "/"
}

// discover returns the resource types to export, sorted by the directory
// of their files. A group whose discovery fails is reported and costs only
// its own resources; any other discovery error is returned.
//
// readable are every type that can be listed and read, whatever the
// filters say, except the ones that are never exported: the types the
// closures of applications are looked for in.
func discover(ctx context.Context, disco discovery.DiscoveryInterfaceWithContext, spec kbov1.ManifestsBackupSpec, rep *report) (resources, readable []resource, err error) {
	// The function, not the method of the interface: it is what the
	// method of a real client calls, and it works on every implementation.
	lists, err := discovery.ServerPreferredResourcesWithContext(ctx, disco)
	var failedGroups *discovery.ErrGroupDiscoveryFailed
	switch {
	case errors.As(err, &failedGroups):
		reportFailedGroups(failedGroups, spec.ResourceFilter, rep)
	case err != nil:
		return nil, nil, fmt.Errorf("discover the resources of the cluster: %w", err)
	}

	isSelected := filter.Resources(spec.ResourceFilter)
	clusterResources := spec.IncludeClusterResources == nil || *spec.IncludeClusterResources
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil || gv.Version == "" {
			rep.warn(fmt.Sprintf("the resources of %q are left out: it is not a group and version", list.GroupVersion))
			continue
		}
		for _, api := range list.APIResources {
			r := resource{
				Resource:   filter.Resource{Group: gv.Group, Resource: api.Name},
				version:    gv.Version,
				kind:       api.Kind,
				namespaced: api.Namespaced,
			}
			if !strings.Contains(api.Name, "/") && slices.Contains(api.Verbs, "list") && slices.Contains(api.Verbs, "get") &&
				!isNeverExported(r.Resource) && safeSegment(api.Name) && (gv.Group == "" || safeSegment(gv.Group)) {
				readable = append(readable, r)
			}
			switch {
			case strings.Contains(api.Name, "/"):
				// A subresource is a view of its parent, not an object.
			case !slices.Contains(api.Verbs, "list") || !slices.Contains(api.Verbs, "get"):
			case !r.namespaced && !clusterResources:
			case !isSelected(r.Resource):
			case isNeverExported(r.Resource) && !filter.NamesResource(spec.ResourceFilter, r.Resource):
			case !safeSegment(api.Name) || (gv.Group != "" && !safeSegment(gv.Group)):
				rep.fail(r.String(), "the name cannot be part of a path in the archive")
			default:
				resources = append(resources, r)
			}
		}
	}
	slices.SortFunc(resources, func(a, b resource) int { return strings.Compare(a.dir(), b.dir()) })
	return resources, readable, nil
}

func isNeverExported(r filter.Resource) bool {
	return neverExported[r] || neverExportedGroups[r.Group]
}

// reportFailedGroups records the groups whose discovery failed, in a
// stable order. A group the export would not read anyway is passed over:
// an unavailable metrics API is common and costs a backup nothing.
func reportFailedGroups(failed *discovery.ErrGroupDiscoveryFailed, f kbov1.ResourceFilter, rep *report) {
	// A group can fail in several versions; it is one entry.
	messages := map[string][]string{}
	for gv, err := range failed.Groups {
		messages[gv.Group] = append(messages[gv.Group], fmt.Sprintf("discovery of %s failed: %v", gv, err))
	}
	for _, group := range slices.Sorted(maps.Keys(messages)) {
		if !mayExportFrom(f, group) {
			continue
		}
		slices.Sort(messages[group])
		name := group
		if name == "" {
			name = layout.CoreGroupDir
		}
		rep.fail("*."+name, strings.Join(messages[group], "; "))
	}
}

// mayExportFrom reports whether the filter can select a resource of the
// group. The resources of a group whose discovery failed are not known, so
// an inclusion without a group counts as one that may name them.
func mayExportFrom(f kbov1.ResourceFilter, group string) bool {
	for _, entry := range f.ExcludedResources {
		if entry = strings.ToLower(entry); entry == "*" || entry == "*."+group {
			return false
		}
	}
	byDefault := !neverExportedGroups[group]
	if len(f.IncludedResources) == 0 {
		return byDefault
	}
	for _, entry := range f.IncludedResources {
		entry = strings.ToLower(entry)
		_, entryGroup, hasGroup := strings.Cut(entry, ".")
		switch {
		case entry == "*" || entry == "*."+group:
			if byDefault {
				return true
			}
		case !hasGroup || entryGroup == group:
			return true
		}
	}
	return false
}
