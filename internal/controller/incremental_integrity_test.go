package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

func integrityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// chainOfThree returns the Backups a <- b <- c of one claim, each with its
// data in s.
func chainOfThree(t *testing.T, s store.Store) (a, b, c kbov1.Backup) {
	t.Helper()
	a, b, c = copied("a", 1, "Full", 0), copied("b", 2, "Incremental", 1), copied("c", 3, "Incremental", 2)
	b.Status.Volumes.Items[0].Parent, c.Status.Volumes.Items[0].Parent = "a", "b"
	for _, x := range []*kbov1.Backup{&a, &b, &c} {
		x.Status.Path = layout.BackupPrefix(x.Name)
		if _, err := s.Put(context.Background(), layout.IndexKey(x.Name), strings.NewReader("{}")); err != nil {
			t.Fatal(err)
		}
	}
	return a, b, c
}

// A Backup in the middle of a chain must not go while a Backup based on it
// exists, even when its own data is kept: once its object is gone nothing
// holds back the deletion of its parents, which the later Backup needs.
func TestMiddleOfAChainWaitsForItsDependentsAlsoWhenItsDataIsKept(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(b *kbov1.Backup, storage *kbov1.BackupStorage)
	}{
		{"skip-data-deletion annotation", func(b *kbov1.Backup, _ *kbov1.BackupStorage) {
			b.Annotations = map[string]string{kbov1.AnnotationSkipDataDeletion: "true"}
		}},
		{"read-only storage", func(_ *kbov1.Backup, storage *kbov1.BackupStorage) { storage.Spec.ReadOnly = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeStore(t)
			ctx := context.Background()
			a, b, c := chainOfThree(t, s)
			storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
			tc.prepare(&b, storage)
			cl := fake.NewClientBuilder().WithScheme(integrityScheme(t)).WithObjects(storage, &a, &b, &c).WithStatusSubresource(storage).Build()
			r := &BackupReconciler{
				Client: cl, Reader: cl, Recorder: events.NewFakeRecorder(8),
				Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
				Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
			}
			wait, err := r.deleteData(ctx, &b)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(wait, "Backup c") {
				t.Fatalf("deleteData(b) = %q: b would go while c, which needs a through b, exists", wait)
			}
		})
	}
}

// The list of dependents must come from the API server: a Backup whose
// plan names this one as a parent may not be in the cache yet.
func TestDataDeletionSeesDependentsTheCacheHasNotSeen(t *testing.T) {
	s := newFakeStore(t)
	ctx := context.Background()
	a, b, _ := chainOfThree(t, s)
	storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
	scheme := integrityScheme(t)
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(storage, &a).WithStatusSubresource(storage).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(storage, &a, &b).WithStatusSubresource(storage).Build()
	r := &BackupReconciler{
		Client: cache, Reader: live, Recorder: events.NewFakeRecorder(8),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
	}
	wait, err := r.deleteData(ctx, &a)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wait, "Backup b") {
		t.Fatalf("deleteData(a) = %q: the data of a went while b, not yet in the cache, is based on it", wait)
	}
	if _, err := s.Stat(ctx, layout.IndexKey("a")); err != nil {
		t.Fatalf("the data of a is gone: %v", err)
	}
}

// An incremental copy is planned from the cache. When its Job starts, a
// parent that is gone or being deleted (whose data may be on its way out)
// makes the copy a full one.
func TestIncrementalCopyOfAParentThatGoesIsFull(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent func() []client.Object
	}{
		{"parent gone", func() []client.Object { return nil }},
		{"parent being deleted", func() []client.Object {
			a := copied("a", 1, "Full", 0)
			a.Finalizers = []string{kbov1.Finalizer}
			a.DeletionTimestamp = &metav1.Time{Time: testNow}
			return []client.Object{&a}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-local"},
				Spec: corev1.PersistentVolumeSpec{
					Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/x"}},
				},
			}
			claim := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "local"},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-local", AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
				Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			e := newSnapshotEnv(t, kbov1.VolumeSnapshotNever, false, append(tc.parent(), local, claim)...)
			e.backup.Spec.Volumes.Incremental.Mode = kbov1.IncrementalAuto
			item := &e.backup.Status.Volumes.Items[0]
			item.Name, item.Type, item.Parent, item.Depth = "local", kbov1.VolumeCopyIncremental, "a", 1
			item = e.step(false)
			if item.Phase != kbov1.ComponentInProgress {
				t.Fatalf("phase %s, message %q", item.Phase, item.Message)
			}
			job, err := getJob(context.Background(), e.c, types.NamespacedName{Namespace: "app", Name: jobName(RoleVolumeBackup, "uid-1", "app", "local")})
			if err != nil || job == nil {
				t.Fatalf("no Job: %v", err)
			}
			if got := jobEnv(job, EnvParentBackup); got != "" {
				t.Errorf("the Job reads the parent %q, whose data may be deleted meanwhile", got)
			}
			if item.Type != kbov1.VolumeCopyFull || item.Parent != "" || item.Depth != 0 {
				t.Errorf("item: type %s, parent %q, depth %d; want a full copy", item.Type, item.Parent, item.Depth)
			}
		})
	}
}

// The agent that reads a snapshot learns when it was taken: files changed
// just before it must be compared by content in the next copy, although
// they are read much later.
func TestSnapshotJobKnowsWhenTheSnapshotWasTaken(t *testing.T) {
	e := newSnapshotEnv(t, "", true, snapshotClass("default", testDriver, true))
	e.step(false)
	vs := e.snapshot()
	taken := testNow.Add(-90 * time.Minute)
	vs.SetCreationTimestamp(metav1.NewTime(taken))
	if err := e.c.Update(context.Background(), vs); err != nil {
		t.Fatal(err)
	}
	e.setSnapshotStatus(map[string]any{"readyToUse": true})
	e.step(false)
	job := e.job()
	if job == nil {
		t.Fatal("no Job reads the snapshot")
	}
	got, err := time.Parse(time.RFC3339, jobEnv(job, EnvSnapshotTime))
	if err != nil || !got.Equal(taken) {
		t.Fatalf("%s = %q, want %s", EnvSnapshotTime, jobEnv(job, EnvSnapshotTime), taken.Format(time.RFC3339))
	}
}

// A Job created before a restart whose status was not stored reads the
// parent it was given: the status keeps naming it, so that its data stays.
func TestExistingJobKeepsItsParentInTheStatus(t *testing.T) {
	a := copied("a", 1, "Full", 0)
	a.Finalizers = []string{kbov1.Finalizer}
	a.DeletionTimestamp = &metav1.Time{Time: testNow}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: jobName(RoleVolumeBackup, "uid-1", "app", "data")},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: agentContainer, Env: []corev1.EnvVar{{Name: EnvParentBackup, Value: "a"}},
		}}}}},
	}
	e := newSnapshotEnv(t, kbov1.VolumeSnapshotNever, false, &a, job)
	item := &e.backup.Status.Volumes.Items[0]
	item.Type, item.Parent, item.Depth = kbov1.VolumeCopyIncremental, "a", 1
	if err := e.r.confirmParent(context.Background(), e.backup, item); err != nil {
		t.Fatal(err)
	}
	if item.Type != kbov1.VolumeCopyIncremental || item.Parent != "a" {
		t.Fatalf("item: type %s, parent %q; want the parent the running Job reads", item.Type, item.Parent)
	}
}

// The plan of a run with incremental copies is stored before any Job
// reads a parent: until then a deletion of the parent cannot see that it
// is needed.
func TestPlanOfIncrementalCopiesIsStoredBeforeJobsStart(t *testing.T) {
	scheme := integrityScheme(t)
	s := newFakeStore(t)
	parent := copied("a", 1, "Full", 0)
	parent.Status.Volumes.Items[0].VolumeName = "pv-data"
	parent.Status.Volumes.Items[0].ClaimUID = "claim-1"
	off := false
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "next", UID: "uid-next", Labels: map[string]string{kbov1.LabelSchedule: "nightly"}},
		Spec: kbov1.BackupSpec{
			StorageRef: kbov1.StorageReference{Name: "s1"},
			Etcd:       kbov1.EtcdBackupSpec{Enabled: &off},
			Manifests:  kbov1.ManifestsBackupSpec{Enabled: &off},
			Volumes: kbov1.VolumesBackupSpec{
				Snapshot:    kbov1.VolumeSnapshotNever,
				Incremental: kbov1.VolumeIncrementalSpec{Mode: kbov1.IncrementalAuto},
			},
		},
	}
	objects := []client.Object{
		&kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s1"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: "cluster"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: gatewayName("s1")},
			Data:       map[string][]byte{SecretKeyTokenKey: make([]byte, gateway.KeySize), SecretKeyTLSCert: []byte("ca")},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-data"},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/x"}},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data", UID: "claim-1"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-data", AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
		&parent, backup,
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&kbov1.Backup{}, &kbov1.BackupStorage{}).Build()
	r := &BackupReconciler{
		Client: c, Reader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16),
		Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
	}
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "next"}}); err != nil {
		t.Fatal(err)
	}
	var stored kbov1.Backup
	if err := c.Get(ctx, types.NamespacedName{Name: "next"}, &stored); err != nil {
		t.Fatal(err)
	}
	if v := stored.Status.Volumes; v == nil || len(v.Items) != 1 || v.Items[0].Parent != "a" {
		t.Fatalf("stored plan: %+v; want the copy of app/data based on a", stored.Status.Volumes)
	}
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("%d Jobs started in the reconcile that planned the run; the plan was not stored yet", len(jobs.Items))
	}

	// The next pass starts the Job on the parent the stored plan names.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "next"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.List(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 1 || jobEnv(&jobs.Items[0], EnvParentBackup) != "a" {
		t.Fatalf("after the second pass: %d Jobs; want one based on a", len(jobs.Items))
	}
}
