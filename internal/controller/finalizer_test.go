package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// The finalizer is set and removed without sending the spec: the stored
// spec may spell values differently than the client encodes them, and a
// Backup's spec must not change.
func TestPatchFinalizerSendsOnlyTheFinalizers(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "b1"},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}, TTL: &metav1.Duration{Duration: 168 * time.Hour}},
	}
	var patches []map[string]any
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(backup).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var doc map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				return err
			}
			patches = append(patches, doc)
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	ctx := context.Background()

	var got kbov1.Backup
	if err := c.Get(ctx, types.NamespacedName{Name: "b1"}, &got); err != nil {
		t.Fatal(err)
	}
	if err := patchFinalizer(ctx, c, &got, true); err != nil {
		t.Fatal(err)
	}
	if err := patchFinalizer(ctx, c, &got, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: "b1"}, &got); err != nil || len(got.Finalizers) != 1 {
		t.Fatalf("finalizers = %v (%v)", got.Finalizers, err)
	}
	if err := patchFinalizer(ctx, c, &got, false); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: "b1"}, &got); err != nil || len(got.Finalizers) != 0 {
		t.Fatalf("finalizers after removal = %v (%v)", got.Finalizers, err)
	}
	if len(patches) != 2 {
		t.Fatalf("%d patches sent, want 2 (adding twice changes nothing)", len(patches))
	}
	for _, p := range patches {
		if _, ok := p["spec"]; ok || len(p) != 1 {
			t.Fatalf("patch %v sends more than the metadata", p)
		}
		meta := p["metadata"].(map[string]any)
		if _, ok := meta["resourceVersion"]; !ok {
			t.Errorf("patch %v has no resourceVersion", p)
		}
	}
}
