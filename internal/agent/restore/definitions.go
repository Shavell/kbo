package restore

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Shavell/kbo/internal/filter"
)

// definition is a CustomResourceDefinition the run created or updated.
type definition struct {
	// gvr and name address the definition itself.
	gvr  schema.GroupVersionResource
	name string
	// group and plural name the resource it defines.
	group, plural string
}

func newDefinition(gvr schema.GroupVersionResource, obj map[string]any) definition {
	d := definition{gvr: gvr}
	d.name, _, _ = unstructured.NestedString(obj, "metadata", "name")
	d.group, _, _ = unstructured.NestedString(obj, "spec", "group")
	d.plural, _, _ = unstructured.NestedString(obj, "spec", "names", "plural")
	return d
}

// awaitDefinitions waits until the cluster serves the resources of the
// definitions that were applied, so that the custom resources that follow
// are accepted. A definition that does not get there in time is a warning:
// its custom resources then fail one by one, with the reason.
func (r *runner) awaitDefinitions(ctx context.Context) error {
	var established []definition
	for _, d := range r.definitions {
		ok, err := r.awaitEstablished(ctx, d)
		if err != nil {
			return err
		}
		if !ok {
			r.warn("a CustomResourceDefinition was not established in time; its objects will be refused",
				"name", d.name, "timeout", r.establishTimeout.String())
			continue
		}
		established = append(established, d)
	}
	r.definitions = nil
	return r.awaitServed(ctx, established)
}

// awaitEstablished polls the definition until its condition Established is
// true. It returns false when that did not happen in time, and an error
// only when the run was cancelled.
func (r *runner) awaitEstablished(ctx context.Context, d definition) (bool, error) {
	err := wait.PollUntilContextTimeout(ctx, r.establishInterval, r.establishTimeout, true, func(ctx context.Context) (bool, error) {
		obj, err := r.dyn.Resource(d.gvr).Get(ctx, d.name, metav1.GetOptions{})
		if err != nil {
			// Not readable yet or a passing failure; the timeout bounds it.
			return false, nil //nolint:nilerr // a failed poll is retried until the timeout
		}
		return isEstablished(obj.Object), nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	return err == nil, nil
}

// isEstablished reports whether a CustomResourceDefinition has the
// condition Established with status True.
func isEstablished(obj map[string]any) bool {
	conditions, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conditions {
		condition, _ := c.(map[string]any)
		if condition["type"] == "Established" && condition["status"] == "True" {
			return true
		}
	}
	return false
}

// awaitServed reads discovery again until it lists the resources of the
// established definitions: discovery follows a new definition with a short
// delay, and the resolver must know the resource before its objects come.
func (r *runner) awaitServed(ctx context.Context, established []definition) error {
	if len(established) == 0 {
		return nil
	}
	var lastErr error
	// How the wait ended does not matter: what counts is what discovery
	// lists afterwards, which is checked below for each definition.
	_ = wait.PollUntilContextTimeout(ctx, r.discoveryInterval, r.discoveryTimeout, true, func(ctx context.Context) (bool, error) {
		unavailable, err := r.resolver.refresh(ctx)
		if err != nil {
			lastErr = err
			return false, nil //nolint:nilerr // kept in lastErr and retried until the timeout
		}
		lastErr = nil
		r.warnUnavailable(unavailable)
		for _, d := range established {
			if !r.resolver.serves(d.group, d.plural) {
				return false, nil
			}
		}
		return true, nil
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if lastErr != nil {
		r.warn("the resources of the cluster could not be discovered again", "error", lastErr)
	}
	for _, d := range established {
		if !r.resolver.serves(d.group, d.plural) {
			r.warn("the cluster does not serve the resource of an established CustomResourceDefinition yet; its objects will be refused",
				"resource", filter.Resource{Group: d.group, Resource: d.plural}.String())
		}
	}
	return nil
}
