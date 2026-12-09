package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Retention deletes a whole chain at once; its older Backups then wait,
// as they should, for the newer ones. That is routine and no warning;
// waiting for a Backup that stays is.
func TestDeletionWaitIsAWarningOnlyWhenADependentStays(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dependentGoes bool
		want          string
	}{
		{"the dependent is being deleted too", true, "Normal DeletionWaits"},
		{"the dependent stays", false, "Warning DeletionWaits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeStore(t)
			a, b, _ := chainOfThree(t, s)
			now := metav1.NewTime(testNow)
			a.Finalizers, a.DeletionTimestamp, a.UID = []string{kbov1.Finalizer}, &now, "uid-a"
			if tc.dependentGoes {
				b.Finalizers, b.DeletionTimestamp = []string{kbov1.Finalizer}, &now
			}
			storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
			cl := fake.NewClientBuilder().WithScheme(integrityScheme(t)).WithObjects(storage, &a, &b).
				WithStatusSubresource(storage, &kbov1.Backup{}).Build()
			recorder := events.NewFakeRecorder(8)
			r := &BackupReconciler{
				Client: cl, Reader: cl, Recorder: recorder,
				Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
				Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
			}
			if _, err := r.finalize(context.Background(), &a); err != nil {
				t.Fatal(err)
			}
			select {
			case event := <-recorder.Events:
				if !strings.HasPrefix(event, tc.want) {
					t.Errorf("event %q, want %s", event, tc.want)
				}
			default:
				t.Fatalf("no event, want %s", tc.want)
			}
		})
	}
}
