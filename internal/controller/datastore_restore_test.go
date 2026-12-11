package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

// A datastore snapshot holds the run that took it, in progress, and its
// agent Job, running. After the cluster was restored from it (found with
// the kubeadm procedure on kind), the run takes its status from its index
// in the storage, and the Job goes: the kubelet finds its pod again, and
// the Job would run the agent once more. A failed Job of the run stays
// for inspection, and the Jobs of other runs are not touched.
func TestRunBroughtBackByADatastoreRestoreStopsItsAgents(t *testing.T) {
	ctx := context.Background()
	start := metav1.NewTime(testNow.Add(-time.Hour))
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b", Finalizers: []string{kbov1.Finalizer}},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}},
		Status: kbov1.BackupStatus{
			Phase: kbov1.BackupInProgress, StartTime: &start, Path: layout.BackupPrefix("b"),
			Etcd: &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentInProgress, Node: "cp-0"},
		},
	}
	finished := backup.DeepCopy()
	finished.Status.Phase = kbov1.BackupCompleted
	finished.Status.Etcd = &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentCompleted, Datastore: kbov1.DatastoreEtcd, Node: "cp-0", StoredBytes: 1234}

	job := func(name, backup string, conditions ...batchv1.JobCondition) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: name, Labels: map[string]string{
				kbov1.LabelManagedBy: kbov1.ManagedByValue, kbov1.LabelBackup: backup,
			}},
			Status: batchv1.JobStatus{Conditions: conditions},
		}
	}
	running := job("kbo-etcd-b", "b")
	failed := job("kbo-manifests-b", "b", batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue})
	other := job("kbo-etcd-other", "other")
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(backup, running, failed, other).
		WithStatusSubresource(&kbov1.Backup{}).Build()
	s := newFakeStore(t)
	index, err := json.Marshal(layout.Index{FormatVersion: layout.BaseFormatVersion, Backup: *finished})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, layout.IndexKey("b"), bytes.NewReader(index)); err != nil {
		t.Fatal(err)
	}
	r := &BackupReconciler{Client: c, Reader: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(16),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil }}

	for range 2 { // the run takes the status of its index, then ends
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "b"}}); err != nil {
			t.Fatal(err)
		}
	}

	var got kbov1.Backup
	if err := c.Get(ctx, client.ObjectKeyFromObject(backup), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != kbov1.BackupCompleted || got.Status.Etcd.StoredBytes != 1234 {
		t.Fatalf("the run is %s with %+v, want the status of its index", got.Status.Phase, got.Status.Etcd)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(running), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Job the restored datastore brought back still exists: %v", err)
	}
	for _, kept := range []*batchv1.Job{failed, other} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(kept), &batchv1.Job{}); err != nil {
			t.Fatalf("the Job %s is gone: %v", kept.Name, err)
		}
	}
}
