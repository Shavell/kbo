package manifests

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/application"
)

// resolve computes the closures of the applications and limits the export
// to them: it returns the resource types of resources that hold objects of
// a closure. Every readable type is looked at for the closures, also the
// ones the filters leave out: the filters decide what of a closure is
// stored, not what the closure is.
func (e *exporter) resolve(ctx context.Context, opts Options, resources, readable []resource, log *slog.Logger) ([]resource, error) {
	types := make([]application.Resource, 0, len(readable))
	for _, r := range readable {
		types = append(types, application.Resource{
			Group: r.Group, Version: r.version, Resource: r.Resource.Resource, Kind: r.kind, Namespaced: r.namespaced,
		})
	}
	res, err := application.Resolve(ctx, application.DynamicSource(e.dyn, types), opts.Applications,
		application.Options{ClusterResources: opts.Spec.IncludesClusterResources()})
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("export interrupted: %w", ctx.Err())
		}
		return nil, fmt.Errorf("resolve the applications: %w", err)
	}
	if missing := res.Missing(); len(missing) > 0 {
		return nil, errors.New(strings.Join(missing, "; "))
	}
	for _, w := range res.Warnings {
		e.report.warn(w)
	}
	e.closure = res.Union()
	e.kinds = make([]map[string]int, len(opts.Applications))
	for i := range e.kinds {
		e.kinds[i] = map[string]int{}
	}
	e.closureNamespaces = map[string]bool{}
	used := map[application.Ref]bool{}
	for ref := range e.closure {
		if ref.Namespace != "" {
			e.closureNamespaces[ref.Namespace] = true
		}
		used[application.Ref{Group: ref.Group, Resource: ref.Resource}] = true
	}
	log.Info("applications resolved", "applications", len(opts.Applications), "objects", len(e.closure),
		"namespaces", len(e.closureNamespaces))
	return slices.DeleteFunc(resources, func(r resource) bool {
		return !used[application.Ref{Group: r.Group, Resource: r.Resource.Resource}]
	}), nil
}

// maxApplicationCounts bounds the counts of one application in the result
// of the agent, which has to fit in a termination message.
const maxApplicationCounts = 150

// applicationCounts returns, for each application, the stored objects of
// its closure per kind ("ConfigMap=1, Deployment=1"). An export of
// applications that stores none of their objects fails: the filters left
// nothing of them, and an empty backup must not pass for one of them.
func (e *exporter) applicationCounts(apps []kbov1.Application) ([]string, error) {
	if e.closure == nil {
		return nil, nil
	}
	out := make([]string, len(e.kinds))
	total := 0
	for i, kinds := range e.kinds {
		var parts []string
		for _, kind := range slices.Sorted(maps.Keys(kinds)) {
			parts = append(parts, fmt.Sprintf("%s=%d", kind, kinds[kind]))
			total += kinds[kind]
		}
		if len(parts) == 0 {
			e.report.warn(fmt.Sprintf("%s: the filters select none of its objects", apps[i]))
		}
		out[i] = agent.Truncate(strings.Join(parts, ", "), maxApplicationCounts)
	}
	if total == 0 {
		return nil, fmt.Errorf("the closures of the applications hold %d objects, and the filters of spec.manifests select none of them", len(e.closure))
	}
	return out, nil
}
