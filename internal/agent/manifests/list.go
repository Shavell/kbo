package manifests

import (
	"context"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Shavell/kbo/internal/filter"
)

// pageSize is the number of objects a list call asks for. It bounds what
// one response holds, whatever the size of the cluster.
const pageSize = 500

// namespaces is the resource the export walks the namespaces by. It is
// part of the core API of every cluster.
var namespaces = resource{
	Resource: filter.Resource{Resource: "namespaces"},
	version:  "v1",
	kind:     "Namespace",
}

func (e *exporter) client(r resource, namespace string) dynamic.ResourceInterface {
	if namespace == "" {
		return e.dyn.Resource(r.gvr())
	}
	return e.dyn.Resource(r.gvr()).Namespace(namespace)
}

// list calls visit for every object of the resource that the selector
// matches, page by page: in one namespace, or everywhere when namespace is
// empty. A page is released before the next one is read.
func (e *exporter) list(ctx context.Context, r resource, namespace, selector string, visit func(*unstructured.Unstructured)) error {
	opts := metav1.ListOptions{Limit: pageSize, LabelSelector: selector}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := e.client(r, namespace).List(ctx, opts)
		if err != nil {
			return err
		}
		for i := range page.Items {
			visit(&page.Items[i])
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			return nil
		}
	}
}

// selectedNamespaces returns the namespaces that pass the namespace filter,
// in the order of their directories in the archive. Without the list of
// namespaces no namespaced object can be exported, so a failure is an
// error.
func (e *exporter) selectedNamespaces(ctx context.Context) ([]string, error) {
	var names []string
	err := e.list(ctx, namespaces, "", "", func(obj *unstructured.Unstructured) {
		name := obj.GetName()
		switch {
		case !e.inNamespace(name):
		case !safeSegment(name):
			e.report.warn(fmt.Sprintf("the namespace %q is left out: its name cannot be part of a path in the archive", name))
		default:
			names = append(names, name)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("list the namespaces: %w", err)
	}
	// The directory, not the name, decides the order: "a-b/" sorts before
	// "a/", though "a" sorts before "a-b".
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(a+"/", b+"/") })
	return names, nil
}

// occupancyThreshold is the number of selected namespaces above which an
// export reads each namespaced resource once in the whole cluster to learn
// the namespaces that hold its objects. Listing every resource in every
// namespace costs namespaces × resources calls, most of them empty; for a
// few namespaces that is cheaper than reading the whole cluster twice.
const occupancyThreshold = 8

// occupancy returns the resources that have at least one object the
// selector matches, and for each of them the namespaces that hold one. It
// reads every object once, page by page, and keeps only the names of the
// namespaces. A resource that cannot be listed is reported once, as in
// withObjects.
func (e *exporter) occupancy(ctx context.Context, resources []resource) ([]resource, map[resource]map[string]struct{}, error) {
	var kept []resource
	occupied := map[resource]map[string]struct{}{}
	for _, r := range resources {
		in := map[string]struct{}{}
		err := e.list(ctx, r, "", e.selector, func(obj *unstructured.Unstructured) {
			in[obj.GetNamespace()] = struct{}{}
		})
		switch {
		case ctx.Err() != nil:
			return nil, nil, fmt.Errorf("export interrupted: %w", ctx.Err())
		case err != nil:
			e.report.listFailed(r, "", err)
		case len(in) > 0:
			kept = append(kept, r)
			occupied[r] = in
		}
	}
	return kept, occupied, nil
}

// withObjects returns the resources that have at least one object the
// selector matches, in any namespace, found with a list of one object. A
// resource that cannot be listed is reported here, once, instead of in
// every namespace.
func (e *exporter) withObjects(ctx context.Context, resources []resource) ([]resource, error) {
	var kept []resource
	for _, r := range resources {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("export interrupted: %w", err)
		}
		page, err := e.client(r, "").List(ctx, metav1.ListOptions{Limit: 1, LabelSelector: e.selector})
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, fmt.Errorf("export interrupted: %w", ctx.Err())
		case err != nil:
			e.report.listFailed(r, "", err)
		case len(page.Items) > 0 || page.GetContinue() != "":
			kept = append(kept, r)
		}
	}
	return kept, nil
}
