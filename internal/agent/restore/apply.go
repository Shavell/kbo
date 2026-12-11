package restore

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/layout"
)

// pass reads the archive once and applies the planned objects of bucket b
// as they stream by. It reads to the end of the stream even when nothing
// of the bucket is left, so that the checksums of the artifact are
// verified on every pass.
func (r *runner) pass(ctx context.Context, b bucket) error {
	r.log.Info("applying", "group", b.String(), "objects", r.plan.pending[b])
	_, rc, err := artifact.Open(ctx, r.src, r.srcPrefix)
	if err != nil {
		return fmt.Errorf("open the manifests of the backup: %w", err)
	}
	defer rc.Close()

	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the manifests of the backup: %w", err)
		}
		it := r.plan.items[entryName(hdr)]
		if it == nil || it.bucket != b || it.done || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		it.done = true
		r.plan.pending[b]--
		if hdr.Size > maxObjectSize {
			r.fail(it.entry, fmt.Sprintf("the file has %d bytes, more than the %d an object may have", hdr.Size, maxObjectSize))
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return fmt.Errorf("read %s of the manifests of the backup: %w", hdr.Name, err)
		}
		if err := r.restore(ctx, it, data); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("read the manifests of the backup: %w", err)
	}
	return nil
}

// restore applies the object in the file of a planned item. A file that
// cannot be used is a failed object; the error is reserved for what ends
// the run.
func (r *runner) restore(ctx context.Context, it *item, data []byte) error {
	obj, err := decodeObject(data)
	if err == nil {
		err = checkRecord(it.entry, obj)
	}
	if err != nil {
		r.fail(it.entry, err.Error())
		return nil
	}
	if ok, reason := r.wanted(it, obj); !ok {
		// A named object that is not restored is reported; any other
		// object the filters leave out is simply not part of the run.
		if r.sel.objects != nil && r.sel.names(it.entry) {
			r.record(it.entry, actionSkipped, reason)
		}
		return nil
	}
	obj, err = r.prepare(it.entry, obj)
	if err != nil {
		r.fail(it.entry, err.Error())
		return nil
	}
	return r.apply(ctx, it.entry, obj)
}

// apply sends a prepared object to the cluster and records the outcome. It
// returns an error only when the run was cancelled.
func (r *runner) apply(ctx context.Context, e layout.ManifestEntry, obj map[string]any) error {
	gvr, note, err := r.resolve(e, obj)
	if err != nil {
		r.fail(e, err.Error())
		return nil
	}
	u := &unstructured.Unstructured{Object: obj}
	var client dynamic.ResourceInterface = r.dyn.Resource(gvr)
	if namespace := u.GetNamespace(); namespace != "" {
		client = r.dyn.Resource(gvr).Namespace(namespace)
	}

	action := actionCreated
	_, err = client.Create(ctx, u, metav1.CreateOptions{FieldManager: kbov1.ManagedByValue})
	if apierrors.IsAlreadyExists(err) {
		if r.opts.Spec.Manifests.ExistingResourcePolicyOrDefault() != kbov1.ExistingResourceUpdate {
			r.record(e, actionSkipped, "already exists")
			return nil
		}
		action = actionUpdated
		_, err = client.Apply(ctx, u.GetName(), u, metav1.ApplyOptions{FieldManager: kbov1.ManagedByValue, Force: true})
	}
	if err != nil {
		// A cancelled run refuses every remaining object in the same
		// way; that is the end of the run, not a failure of each of them.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		r.fail(e, err.Error())
		return nil
	}
	r.record(e, action, note)
	if e.Namespace == "" && (filter.Resource{Group: e.Group, Resource: e.Resource}) == resDefinitions {
		r.definitions = append(r.definitions, newDefinition(gvr, obj))
	}
	return nil
}

// resolve finds the resource of the cluster an object goes to. When the
// cluster serves the resource only in other versions than the backup's,
// the object is sent as the preferred one of them: its apiVersion is
// rewritten and the server decides whether the object is still valid. The
// returned note says so for the report.
func (r *runner) resolve(e layout.ManifestEntry, obj map[string]any) (gvr schema.GroupVersionResource, note string, err error) {
	gvr, err = r.resolver.resolve(e.Group, e.Version, e.Resource)
	if err != nil || gvr.Version == e.Version {
		return gvr, "", err
	}
	obj["apiVersion"] = gvr.GroupVersion().String()
	res := filter.Resource{Group: e.Group, Resource: e.Resource}.String()
	if _, known := r.rewritten[res]; !known {
		r.rewritten[res] = struct{}{}
		r.warn("the cluster does not serve the version of the backup; its objects are applied in another version",
			"resource", res, "backupVersion", e.Version, "version", gvr.Version)
	}
	return gvr, fmt.Sprintf("applied as %s, the cluster does not serve %s", gvr.Version, e.Version), nil
}

// createBareNamespaces creates the selected namespaces the archive has
// objects for but no Namespace object (a backup that left namespaces out,
// for example), so that their objects have a place to go.
func (r *runner) createBareNamespaces(ctx context.Context) error {
	for _, namespace := range r.plan.bareNamespaces {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := layout.ManifestEntry{Version: "v1", Kind: "Namespace", Resource: resNamespaces.Resource, Name: namespace}
		obj := map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name":   r.mapping.target(namespace),
				"labels": map[string]any{kbov1.LabelRestore: r.opts.Restore},
			},
		}
		if err := r.apply(ctx, e, obj); err != nil {
			return err
		}
	}
	return nil
}

// failMissing fails the planned objects no pass came by: the index lists
// them, the archive does not hold them.
func (r *runner) failMissing() {
	var missing []*item
	for _, it := range r.plan.items {
		if !it.done {
			missing = append(missing, it)
		}
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].entry.Path < missing[j].entry.Path })
	for _, it := range missing {
		r.fail(it.entry, fmt.Sprintf("the archive does not hold %s", it.entry.Path))
	}
}
