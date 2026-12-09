package controller

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// The tests in this file reproduce faults found by injecting them into a
// running cluster (test/e2e/chaos.sh): a storage that goes away during a
// run, an index that cannot be written, a failed run whose data could not
// be removed when it failed.

// gatewaySecret is the gateway Secret of storage s3 that loadAccess reads.
func gatewaySecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: gatewayName("s3")},
		Data: map[string][]byte{
			SecretKeyTokenKey: make([]byte, gateway.KeySize),
			SecretKeyTLSCert:  []byte("cert"),
		},
	}
}

// unreachable opens no gateway: the storage cannot be reached.
func unreachable(context.Context, string) (gatewayClient, error) {
	return nil, store.ErrUnavailable
}

// brokenStore fails every write, like a full file system.
type brokenStore struct{ store.Store }

func (brokenStore) Put(context.Context, string, io.Reader) (store.Object, error) {
	return store.Object{}, errors.New("no space left on device")
}

// A storage that goes away while a copy runs must neither hold back the
// post-backup hook the copy owes (the workload would stay quiesced for as
// long as the storage is down) nor turn the run into an error that is
// retried with an ever longer backoff: the run is looked at again soon
// and fails at its timeout.
func TestUnreachableStorageMidRun(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"), gatewaySecret(),
		workloadPod("shop", "web", hooksAnnotations("touch /data/lock", "rm -f /data/lock"), "data"))
	f.r.Recorder = events.NewFakeRecorder(16)
	f.plan()
	f.step(false)
	f.step(false)
	if f.item("data").Phase != kbov1.ComponentInProgress {
		t.Fatalf("the copy did not start: %+v", f.item("data"))
	}
	ctx := context.Background()

	// The storage goes away and the copy fails.
	f.r.Open = unreachable
	f.finishJob("data")
	result, err := f.r.run(ctx, f.backup)
	if err != nil {
		t.Fatalf("run with an unreachable storage returned %v: the reconcile backs off further every time", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > runRequeue {
		t.Fatalf("run asks to be requeued after %v, want at most %v", result.RequeueAfter, runRequeue)
	}
	f.r.hookRunnerFor().wait()
	if _, err := f.r.run(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	f.r.hookRunnerFor().wait()
	if f.item("data").Phase != kbov1.ComponentFailed {
		t.Fatalf("the failed copy is %s, want Failed", f.item("data").Phase)
	}
	if post := f.hooks("web").PostBackup; post.Phase != kbov1.HookSucceeded && post.Phase != kbov1.HookRunning {
		t.Fatalf("the post-backup hook is %s while the storage is down, want it run", post.Phase)
	}
	if f.backup.Status.Phase != kbov1.BackupInProgress {
		t.Fatalf("phase = %s before the timeout, want InProgress", f.backup.Status.Phase)
	}

	// The run's timeout passes while the storage is still down.
	later := f.now.Add(kbov1.DefaultBackupTimeout + time.Minute)
	f.r.Config.Now = func() time.Time { return later }
	if _, err := f.r.run(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	if f.backup.Status.Phase != kbov1.BackupFailed || !strings.Contains(f.backup.Status.Message, "could not be reached") {
		t.Fatalf("after the timeout: %s %q, want Failed because the storage could not be reached", f.backup.Status.Phase, f.backup.Status.Message)
	}
}

// A storage that refuses the index (full, or gone between the last copy
// and the index) must not keep the run in progress forever.
func TestIndexThatCannotBeWritten(t *testing.T) {
	f := newHookFixture(t, 2, gatewaySecret())
	f.r.Recorder = events.NewFakeRecorder(16)
	s := newFakeStore(t)
	f.r.Open = func(context.Context, string) (gatewayClient, error) { return fakeGateway{brokenStore{s}}, nil }
	f.backup.Status.Path = layout.BackupPrefix(f.backup.Name)
	f.backup.Status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentCompleted}
	ctx := context.Background()

	result, err := f.r.run(ctx, f.backup)
	if err != nil {
		t.Fatalf("run returned %v: the reconcile backs off further every time", err)
	}
	if f.backup.Status.Phase != kbov1.BackupInProgress || result.RequeueAfter <= 0 || result.RequeueAfter > runRequeue {
		t.Fatalf("before the timeout: %s, requeue after %v; want InProgress, tried again soon", f.backup.Status.Phase, result.RequeueAfter)
	}
	later := f.now.Add(kbov1.DefaultBackupTimeout + time.Minute)
	f.r.Config.Now = func() time.Time { return later }
	if _, err := f.r.run(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	if f.backup.Status.Phase != kbov1.BackupFailed || !strings.Contains(f.backup.Status.Message, "index could not be written") {
		t.Fatalf("after the timeout: %s %q, want Failed", f.backup.Status.Phase, f.backup.Status.Message)
	}
}

// A run that failed while its storage could not be reached could not
// remove what it had stored; it does so once the storage is back, and its
// object then owns no directory.
func TestFailedRunRemovesItsDataLater(t *testing.T) {
	storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
	f := newHookFixture(t, 2, gatewaySecret(), storage)
	f.r.Recorder = events.NewFakeRecorder(16)
	s := newFakeStore(t)
	f.r.Open = func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil }
	ctx := context.Background()
	chunk := layout.VolumePrefix("b", "shop", "data") + "/data.tar.zst.00000"
	if _, err := s.Put(ctx, chunk, strings.NewReader("half a volume")); err != nil {
		t.Fatal(err)
	}
	f.backup.Status.Path = layout.BackupPrefix("b")
	f.r.fail(f.backup, "the storage could not be reached before the run's timeout")
	if err := f.r.Status().Update(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	if got := f.r.waitingBackups(ctx, storage); len(got) != 1 {
		t.Fatalf("a storage that becomes ready wakes %d Backups, want the failed one with data", len(got))
	}

	if _, err := f.r.afterFinish(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, chunk); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the data of the failed run is still stored: %v", err)
	}
	if f.backup.Status.Path != "" {
		t.Fatalf("path = %q after the data was removed, want empty", f.backup.Status.Path)
	}
}

// A copy that failed half way (its storage went down, the retry could not
// clear it) leaves chunks and pending uploads in its directory; the index
// does not list them, and the finished run removes them. The copies that
// completed stay.
func TestFinishRemovesWhatFailedPartsStored(t *testing.T) {
	f := newHookFixture(t, 2, gatewaySecret())
	f.r.Recorder = events.NewFakeRecorder(16)
	s := newFakeStore(t)
	f.r.Open = func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil }
	ctx := context.Background()
	failed := layout.VolumePrefix("b", "shop", "logs") + "/data.tar.zst.00000"
	kept := layout.VolumePrefix("b", "shop", "data") + "/data.tar.zst.00000"
	for _, key := range []string{failed, kept} {
		if _, err := s.Put(ctx, key, strings.NewReader("chunk")); err != nil {
			t.Fatal(err)
		}
	}
	f.backup.Status.Path = layout.BackupPrefix("b")
	f.backup.Status.Volumes = &kbov1.VolumesBackupStatus{Items: []kbov1.VolumeBackupStatus{
		{Namespace: "shop", Name: "data", Phase: kbov1.ComponentCompleted},
		{Namespace: "shop", Name: "logs", Phase: kbov1.ComponentFailed, Message: "storage unavailable"},
	}}
	countVolumes(f.backup.Status.Volumes)
	if err := f.r.finish(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	if f.backup.Status.Phase != kbov1.BackupPartiallyFailed {
		t.Fatalf("phase = %s, want PartiallyFailed", f.backup.Status.Phase)
	}
	if _, err := s.Stat(ctx, failed); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the chunk of the failed copy is still stored: %v", err)
	}
	if _, err := s.Stat(ctx, kept); err != nil {
		t.Fatalf("the completed copy lost its chunk: %v", err)
	}
}

// A Backup deleted while a volume agent copies: the agent would go on
// writing into the deleted directory and leave its chunks behind. Its Job
// is deleted first, and the data only once its pod ended.
func TestDeletedRunStopsItsAgentsBeforeItsDataGoes(t *testing.T) {
	storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}}
	deleted := metav1.NewTime(testNow)
	start := metav1.NewTime(testNow.Add(-time.Minute))
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b", Finalizers: []string{kbov1.Finalizer}, DeletionTimestamp: &deleted},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}},
		Status:     kbov1.BackupStatus{Phase: kbov1.BackupInProgress, StartTime: &start, Path: layout.BackupPrefix("b")},
	}
	labels := map[string]string{kbov1.LabelManagedBy: kbov1.ManagedByValue, kbov1.LabelBackup: "b"}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "kbo-volume-backup-1", Labels: labels}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "kbo-volume-backup-1-x", Labels: labels},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(storage, backup, job, pod).
		WithStatusSubresource(&kbov1.Backup{}).Build()
	s := newFakeStore(t)
	r := &BackupReconciler{Client: c, Reader: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(16),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow.Add(5 * time.Second) }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil }}
	ctx := context.Background()
	chunk := layout.VolumePrefix("b", "shop", "data") + "/data.tar.zst.00000"
	if _, err := s.Put(ctx, chunk, strings.NewReader("half a volume")); err != nil {
		t.Fatal(err)
	}

	result, err := r.finalize(ctx, backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Job of the deleted run still exists: %v", err)
	}
	if _, err := s.Stat(ctx, chunk); err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("the data went while the agent's pod runs (stat: %v, requeue after %v)", err, result.RequeueAfter)
	}

	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.finalize(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, chunk); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the data of the deleted backup stays once its agent ended: %v", err)
	}
}

// The first attempt of a volume restore fails half way (a damaged chunk);
// its retry finds the claim not empty and skips it. The Restore reported
// the volume Skipped and itself Completed while the claim held part of
// the backup.
func TestRestoreRetryOnAHalfFilledClaimFails(t *testing.T) {
	restore := &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "uid-r"},
		Status: kbov1.RestoreStatus{Volumes: &kbov1.VolumesRestoreStatus{Items: []kbov1.VolumeRestoreStatus{
			{Namespace: "shop", Name: "data", Phase: kbov1.ComponentInProgress},
		}}},
	}
	name := jobName(RoleVolumeRestore, "uid-r", "shop", "data")
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, UID: "uid-job"},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
	attempt := func(pod string, created time.Time, phase corev1.PodPhase, message string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: pod, CreationTimestamp: metav1.NewTime(created),
				Labels:          map[string]string{batchv1.JobNameLabel: name},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
			Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
				Name: agentContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
			}}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(job,
		attempt("first", testNow, corev1.PodFailed, `{"ok":false,"message":"stored data is corrupt: CRC check failed"}`),
		attempt("retry", testNow.Add(time.Minute), corev1.PodSucceeded, `{"ok":true,"skipped":true,"message":"the volume is not empty (it holds \"a\") and overwrite is not set"}`),
	).Build()
	r := &RestoreReconciler{Client: c, Reader: c, Scheme: c.Scheme(),
		Config: &Config{Namespace: "kbo-system", Now: func() time.Time { return testNow.Add(2 * time.Minute) }}}
	if err := r.stepVolumes(context.Background(), restore, &kbov1.Backup{}, nil, testNow.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	item := restore.Status.Volumes.Items[0]
	if item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, "CRC check failed") {
		t.Fatalf("volume = %s %q, want Failed with the first attempt's reason", item.Phase, item.Message)
	}
}

// hangingStore never answers, like a gateway whose NFS server went away
// from a hard mount.
type hangingStore struct{ store.Store }

func (hangingStore) Get(ctx context.Context, _ string) (io.ReadCloser, store.Object, error) {
	<-ctx.Done()
	return nil, store.Object{}, ctx.Err()
}

func (hangingStore) Stat(ctx context.Context, _ string) (store.Object, error) {
	<-ctx.Done()
	return store.Object{}, ctx.Err()
}

// A storage that hangs held the reconcile of a run for the gateway
// client's timeout of 15 minutes, far past the run's own timeout, with
// the post-backup hooks it owed; with four workers, four such runs held
// every other Backup too. Every call to a gateway now has a deadline.
func TestHangingStorageDoesNotHoldTheRun(t *testing.T) {
	defer func(d time.Duration) { gatewayCallTimeout = d }(gatewayCallTimeout)
	gatewayCallTimeout = 100 * time.Millisecond
	f := newHookFixture(t, 2, gatewaySecret())
	f.r.Recorder = events.NewFakeRecorder(16)
	s := newFakeStore(t)
	f.r.Open = func(context.Context, string) (gatewayClient, error) { return fakeGateway{hangingStore{s}}, nil }
	f.backup.Status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentCompleted}

	done := make(chan error, 1)
	go func() {
		_, err := f.r.run(context.Background(), f.backup)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run waits for a storage that does not answer")
	}
	if f.backup.Status.Phase != kbov1.BackupInProgress {
		t.Fatalf("phase = %s, want InProgress until the timeout", f.backup.Status.Phase)
	}
}
