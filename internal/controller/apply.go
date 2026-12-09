package controller

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// AnnotationAppliedHash records which desired state an object the operator
// maintains was written from. Comparing it tells whether the object needs
// an update without comparing fields the API server fills in.
const AnnotationAppliedHash = kbov1.GroupName + "/applied-hash"

// applyOptions adapt apply to a kind.
type applyOptions struct {
	// CreateOnly never updates an existing object: its spec is immutable.
	CreateOnly bool
	// Preserve copies into desired what must survive an update, from the
	// stored object (a Service's allocated address, for example).
	Preserve func(existing, desired client.Object)
}

// apply makes the stored object match desired: it creates it, or replaces
// it when it was written from another desired state. The owner becomes its
// controller, so the object goes when the owner does. reader finds the
// stored object; it is the API reader for kinds the operator does not cache.
func apply(ctx context.Context, c client.Client, reader client.Reader, scheme *runtime.Scheme,
	owner, desired client.Object, opts applyOptions) error {
	if err := controllerutil.SetControllerReference(owner, desired, scheme); err != nil {
		return err
	}
	data, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	hash := shortHash(32, string(data))
	annotations := desired.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationAppliedHash] = hash
	desired.SetAnnotations(annotations)

	existing, ok := desired.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not an object", desired)
	}
	err = reader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := c.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %T %s: %w", desired, desired.GetName(), err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get %T %s: %w", desired, desired.GetName(), err)
	}
	if opts.CreateOnly || existing.GetAnnotations()[AnnotationAppliedHash] == hash {
		return nil
	}
	if opts.Preserve != nil {
		opts.Preserve(existing, desired)
	}
	desired.SetResourceVersion(existing.GetResourceVersion())
	if err := c.Update(ctx, desired); err != nil {
		return fmt.Errorf("update %T %s: %w", desired, desired.GetName(), err)
	}
	return nil
}

// patchFinalizer adds (add) or removes kbo's finalizer with a merge patch
// of the finalizers alone. An update would send the whole spec as the
// client encodes it, which differs from what was stored when a user wrote
// a value in another form (a ttl of "720h" comes back as "720h0m0s"), and
// the rule that keeps a Backup's spec unchanged would refuse it.
func patchFinalizer(ctx context.Context, c client.Client, obj client.Object, add bool) error {
	before, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T cannot be copied", obj)
	}
	var changed bool
	if add {
		changed = controllerutil.AddFinalizer(obj, kbov1.Finalizer)
	} else {
		changed = controllerutil.RemoveFinalizer(obj, kbov1.Finalizer)
	}
	if !changed {
		return nil
	}
	return c.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
