package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

const testDriver = "hostpath.csi.k8s.io"

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// snapshotEnv is a fake cluster for the snapshot tests.
type snapshotEnv struct {
	t       *testing.T
	r       *BackupReconciler
	c       client.Client
	backup  *kbov1.Backup
	access  *storageAccess
	events  *events.FakeRecorder
	expires time.Time
}

// newSnapshotEnv returns a cluster with the claim app/data on a volume of
// the CSI driver testDriver, and the given objects. served says whether the
// snapshot API exists.
func newSnapshotEnv(t *testing.T, mode kbov1.VolumeSnapshotMode, served bool, objects ...client.Object) *snapshotEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mappers := meta.MultiRESTMapper{testrestmapper.TestOnlyStaticRESTMapper(scheme)}
	if served {
		snapshots := meta.NewDefaultRESTMapper(nil)
		snapshots.Add(volumeSnapshotGVK, meta.RESTScopeNamespace)
		snapshots.Add(volumeSnapshotClassGVK, meta.RESTScopeRoot)
		mappers = append(mappers, snapshots)
	}
	base := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-data"},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				StorageClassName:       "csi",
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: testDriver, VolumeHandle: "h1"}},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data"},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:       "pv-data",
				StorageClassName: new("csi"),
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
		// The workload uses the claim on node-1: a live copy of this
		// ReadWriteOncePod claim is impossible, a snapshot is not.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "web"},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Volumes: []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
				}}},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mappers).
		WithObjects(append(base, objects...)...).Build()
	recorder := events.NewFakeRecorder(16)
	env := &snapshotEnv{
		t: t, c: c, events: recorder,
		r: &BackupReconciler{
			Client: c, Reader: c, Scheme: scheme, Recorder: recorder,
			Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return testNow }},
		},
		backup: &kbov1.Backup{
			TypeMeta:   metav1.TypeMeta{APIVersion: kbov1.GroupVersion.String(), Kind: "Backup"},
			ObjectMeta: metav1.ObjectMeta{Name: "nightly", UID: "uid-1"},
			Spec: kbov1.BackupSpec{
				StorageRef: kbov1.StorageReference{Name: "s3"},
				Volumes:    kbov1.VolumesBackupSpec{Snapshot: mode},
			},
			Status: kbov1.BackupStatus{Volumes: &kbov1.VolumesBackupStatus{Items: []kbov1.VolumeBackupStatus{
				{Namespace: "app", Name: "data", Phase: kbov1.ComponentPending},
			}}},
		},
		access:  &storageAccess{url: "https://gw", ca: []byte("ca"), key: make([]byte, gateway.KeySize)},
		expires: testNow.Add(2 * time.Hour),
	}
	return env
}

func snapshotClass(name, driver string, isDefault bool) *unstructured.Unstructured {
	c := &unstructured.Unstructured{Object: map[string]any{"driver": driver, "deletionPolicy": "Delete"}}
	c.SetGroupVersionKind(volumeSnapshotClassGVK)
	c.SetName(name)
	if isDefault {
		c.SetAnnotations(map[string]string{annotationDefaultSnapshotClass: "true"})
	}
	return c
}

// step runs one pass over the volumes, like a reconcile does.
func (e *snapshotEnv) step(timedOut bool) *kbov1.VolumeBackupStatus {
	e.t.Helper()
	if err := e.r.stepVolumes(context.Background(), e.backup, e.access, e.expires, timedOut, false); err != nil {
		e.t.Fatal(err)
	}
	return &e.backup.Status.Volumes.Items[0]
}

func (e *snapshotEnv) name() string { return snapshotName("uid-1", "app", "data") }

func (e *snapshotEnv) snapshot() *unstructured.Unstructured {
	e.t.Helper()
	vs, err := getSnapshot(context.Background(), e.c, "app", e.name())
	if err != nil {
		e.t.Fatal(err)
	}
	return vs
}

func (e *snapshotEnv) setSnapshotStatus(status map[string]any) {
	e.t.Helper()
	vs := e.snapshot()
	vs.Object["status"] = status
	if err := e.c.Update(context.Background(), vs); err != nil {
		e.t.Fatal(err)
	}
}

func (e *snapshotEnv) job() *batchv1.Job {
	e.t.Helper()
	job, err := getJob(context.Background(), e.c, types.NamespacedName{Namespace: "app", Name: jobName(RoleVolumeBackup, "uid-1", "app", "data")})
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

func (e *snapshotEnv) claimExists(name string) bool {
	e.t.Helper()
	err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "app", Name: name}, &corev1.PersistentVolumeClaim{})
	if err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
	return err == nil
}

// finishJob makes the volume Job succeed with the given result.
func (e *snapshotEnv) finishJob(result string) {
	e.t.Helper()
	ctx := context.Background()
	job := e.job()
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := e.c.Status().Update(ctx, job); err != nil {
		e.t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: job.Name + "-x", Labels: map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Spec: corev1.PodSpec{NodeName: "node-2"},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: agentContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: result}},
		}}},
	}
	if err := e.c.Create(ctx, pod); err != nil {
		e.t.Fatal(err)
	}
}

func jobEnv(job *batchv1.Job, name string) string {
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func TestSnapshotBackupReadsATemporaryClaim(t *testing.T) {
	e := newSnapshotEnv(t, "", true,
		snapshotClass("a-other", testDriver, false),
		snapshotClass("z-default", testDriver, true),
		snapshotClass("b-foreign", "other.csi.example", true),
	)

	item := e.step(false)
	if item.Phase != kbov1.ComponentInProgress || item.Method != kbov1.VolumeMethodSnapshot {
		t.Fatalf("after the first pass: phase %s, method %s, message %q", item.Phase, item.Method, item.Message)
	}
	vs := e.snapshot()
	if vs == nil {
		t.Fatal("no VolumeSnapshot was created")
	}
	if class, _, _ := unstructured.NestedString(vs.Object, "spec", "volumeSnapshotClassName"); class != "z-default" {
		t.Errorf("snapshot class = %s, want the driver's default z-default", class)
	}
	if source, _, _ := unstructured.NestedString(vs.Object, "spec", "source", "persistentVolumeClaimName"); source != "data" {
		t.Errorf("snapshot source = %s, want data", source)
	}
	if !ownedBy(vs, "uid-1") || vs.GetLabels()[kbov1.LabelBackup] != "nightly" {
		t.Errorf("snapshot owner %v, labels %v: want the Backup as controller and its label", vs.GetOwnerReferences(), vs.GetLabels())
	}
	if e.job() != nil {
		t.Fatal("a Job was created before the snapshot is ready")
	}

	item = e.step(false)
	if item.Phase != kbov1.ComponentInProgress || !strings.Contains(item.Message, "ready to use") {
		t.Fatalf("while the snapshot is not ready: phase %s, message %q", item.Phase, item.Message)
	}

	e.setSnapshotStatus(map[string]any{"readyToUse": true, "restoreSize": "2Gi"})
	item = e.step(false)
	if item.Phase != kbov1.ComponentInProgress || item.Message != "" {
		t.Fatalf("after the snapshot is ready: phase %s, message %q", item.Phase, item.Message)
	}
	var claim corev1.PersistentVolumeClaim
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "app", Name: e.name()}, &claim); err != nil {
		t.Fatalf("temporary claim: %v", err)
	}
	if ds := claim.Spec.DataSource; ds == nil || ds.Kind != "VolumeSnapshot" || ds.Name != e.name() || ptr.Deref(ds.APIGroup, "") != snapshotGroup {
		t.Errorf("temporary claim data source = %+v", ds)
	}
	if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("2Gi")) != 0 {
		t.Errorf("temporary claim size = %s, want the restore size 2Gi", got.String())
	}
	if ptr.Deref(claim.Spec.StorageClassName, "") != "csi" || claim.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("temporary claim class %v, modes %v: want csi, ReadWriteOnce", claim.Spec.StorageClassName, claim.Spec.AccessModes)
	}
	if claim.Annotations[kbov1.AnnotationExclude] != "true" || !ownedBy(&claim, "uid-1") {
		t.Errorf("temporary claim annotations %v, owners %v", claim.Annotations, claim.OwnerReferences)
	}

	job := e.job()
	if job == nil {
		t.Fatal("no Job reads the temporary claim")
	}
	pod := job.Spec.Template.Spec
	if got := pod.Volumes[1].PersistentVolumeClaim; got.ClaimName != e.name() || !got.ReadOnly {
		t.Errorf("the Job mounts %+v, want the temporary claim read-only", got)
	}
	if pod.Affinity != nil || pod.Tolerations != nil {
		t.Error("a Job that reads a snapshot is pinned to the workload's node")
	}
	if jobEnv(job, EnvClaim) != "data" || jobEnv(job, EnvVolumeMethod) != "Snapshot" {
		t.Errorf("Job environment: claim %q, method %q", jobEnv(job, EnvClaim), jobEnv(job, EnvVolumeMethod))
	}

	e.finishJob(`{"ok":true,"files":3,"bytes":100,"storedBytes":40}`)
	item = e.step(false)
	if item.Phase != kbov1.ComponentCompleted || item.Method != kbov1.VolumeMethodSnapshot || item.Files != 3 || item.Node != "node-2" {
		t.Fatalf("after the Job: %+v", item)
	}
	if e.snapshot() != nil || e.claimExists(e.name()) {
		t.Fatal("the snapshot or the temporary claim is left after the copy")
	}
	if e.backup.Status.Volumes.Phase != kbov1.ComponentCompleted {
		t.Fatalf("volumes phase = %s", e.backup.Status.Volumes.Phase)
	}
}

func TestSnapshotFallsBackToLive(t *testing.T) {
	cases := []struct {
		name    string
		served  bool
		objects []client.Object
	}{
		{"snapshot API not served", false, nil},
		{"no class for the driver", true, []client.Object{snapshotClass("foreign", "other.csi.example", true)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSnapshotEnv(t, kbov1.VolumeSnapshotIfAvailable, tc.served, tc.objects...)
			item := e.step(false)
			// The claim is ReadWriteOncePod and in use: the live copy is
			// refused, which shows the live path was taken.
			if item.Method != kbov1.VolumeMethodLive || item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, "ReadWriteOncePod") {
				t.Fatalf("IfAvailable: method %s, phase %s, message %q; want a live attempt", item.Method, item.Phase, item.Message)
			}

			e = newSnapshotEnv(t, kbov1.VolumeSnapshotAlways, tc.served, tc.objects...)
			item = e.step(false)
			if item.Phase != kbov1.ComponentFailed || !strings.HasPrefix(item.Message, "cannot snapshot the claim") {
				t.Fatalf("Always: phase %s, message %q; want a failure", item.Phase, item.Message)
			}
		})
	}
}

func TestSnapshotNeverAndNonCSIClaimsAreReadLive(t *testing.T) {
	e := newSnapshotEnv(t, kbov1.VolumeSnapshotNever, true, snapshotClass("default", testDriver, true))
	if item := e.step(false); item.Method != kbov1.VolumeMethodLive {
		t.Fatalf("Never: method %s", item.Method)
	}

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
	e = newSnapshotEnv(t, kbov1.VolumeSnapshotIfAvailable, true, local, claim, snapshotClass("default", testDriver, true))
	e.backup.Status.Volumes.Items[0].Name = "local"
	item := e.step(false)
	if item.Method != kbov1.VolumeMethodLive || item.Phase != kbov1.ComponentInProgress {
		t.Fatalf("a non-CSI claim: method %s, phase %s, message %q", item.Method, item.Phase, item.Message)
	}
	job, err := getJob(context.Background(), e.c, types.NamespacedName{Namespace: "app", Name: jobName(RoleVolumeBackup, "uid-1", "app", "local")})
	if err != nil || job == nil {
		t.Fatalf("no live Job: %v", err)
	}
	if got := job.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ClaimName; got != "local" || jobEnv(job, EnvVolumeMethod) != "Live" {
		t.Fatalf("the live Job mounts %s with method %s", got, jobEnv(job, EnvVolumeMethod))
	}
}

func TestFailedSnapshot(t *testing.T) {
	for _, mode := range []kbov1.VolumeSnapshotMode{kbov1.VolumeSnapshotIfAvailable, kbov1.VolumeSnapshotAlways} {
		t.Run(string(mode), func(t *testing.T) {
			e := newSnapshotEnv(t, mode, true, snapshotClass("default", testDriver, true))
			e.step(false)
			e.setSnapshotStatus(map[string]any{"readyToUse": false, "error": map[string]any{"message": "driver says no"}})
			item := e.step(false)
			if e.snapshot() != nil {
				t.Fatal("the failed snapshot was kept")
			}
			if mode == kbov1.VolumeSnapshotAlways {
				if item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, "driver says no") {
					t.Fatalf("Always: phase %s, message %q", item.Phase, item.Message)
				}
				return
			}
			// IfAvailable tries the live copy in the same pass (refused here:
			// the claim is ReadWriteOncePod and in use) and says why.
			if item.Method != kbov1.VolumeMethodLive || !strings.Contains(item.Message, "ReadWriteOncePod") {
				t.Fatalf("IfAvailable: method %s, phase %s, message %q", item.Method, item.Phase, item.Message)
			}
			select {
			case ev := <-e.events.Events:
				if !strings.Contains(ev, "SnapshotUnavailable") || !strings.Contains(ev, "driver says no") {
					t.Fatalf("event = %q", ev)
				}
			default:
				t.Fatal("no event explains the fallback")
			}
		})
	}
}

func TestSnapshotTimeoutAndDeletionLeaveNothing(t *testing.T) {
	e := newSnapshotEnv(t, kbov1.VolumeSnapshotAlways, true, snapshotClass("default", testDriver, true))
	e.step(false)
	item := e.step(true)
	if item.Phase != kbov1.ComponentFailed || item.Message != timedOutMessage {
		t.Fatalf("after the timeout: phase %s, message %q", item.Phase, item.Message)
	}
	if e.snapshot() != nil {
		t.Fatal("the snapshot outlived the timeout")
	}

	// Leftovers of the run, and objects of another run that must stay.
	e = newSnapshotEnv(t, kbov1.VolumeSnapshotAlways, true, snapshotClass("default", testDriver, true))
	e.step(false)
	e.setSnapshotStatus(map[string]any{"readyToUse": true})
	e.step(false)
	other := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: "app", Name: "kbo-snapshot-other", Labels: snapshotLabels(e.backup),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: kbov1.GroupVersion.String(), Kind: "Backup", Name: "nightly", UID: "uid-0", Controller: new(true)}},
	}}
	if err := e.c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if !e.claimExists(e.name()) || e.snapshot() == nil {
		t.Fatal("the run has no temporary claim and snapshot to clean up")
	}
	if err := e.r.removeSnapshots(context.Background(), e.backup); err != nil {
		t.Fatal(err)
	}
	if e.claimExists(e.name()) || e.snapshot() != nil {
		t.Fatal("removeSnapshots left the run's objects")
	}
	if !e.claimExists("kbo-snapshot-other") {
		t.Fatal("removeSnapshots deleted a claim of another run")
	}

	// Without the snapshot API the clean-up has nothing to do and succeeds.
	e = newSnapshotEnv(t, kbov1.VolumeSnapshotAlways, false)
	if err := e.r.removeSnapshots(context.Background(), e.backup); err != nil {
		t.Fatalf("removeSnapshots without the API: %v", err)
	}
}

// A temporary claim that is refused, or a snapshot that disappears before
// it is read, falls back to a live copy with IfAvailable and fails the
// volume with Always; nothing of the snapshot is left either way.
func TestRefusedClaimAndLostSnapshot(t *testing.T) {
	for _, mode := range []kbov1.VolumeSnapshotMode{kbov1.VolumeSnapshotIfAvailable, kbov1.VolumeSnapshotAlways} {
		t.Run("refused claim/"+string(mode), func(t *testing.T) {
			e := newSnapshotEnv(t, mode, true, snapshotClass("default", testDriver, true))
			e.step(false)
			e.setSnapshotStatus(map[string]any{"readyToUse": true})
			e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("exceeded quota"))
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			item := e.step(false)
			if e.snapshot() != nil || e.claimExists(e.name()) {
				t.Fatal("the snapshot or the temporary claim is left after the refusal")
			}
			checkFallback(t, e, mode, item, "exceeded quota")
		})
		t.Run("lost snapshot/"+string(mode), func(t *testing.T) {
			e := newSnapshotEnv(t, mode, true, snapshotClass("default", testDriver, true))
			e.step(false)
			if err := e.c.Delete(context.Background(), e.snapshot()); err != nil {
				t.Fatal(err)
			}
			checkFallback(t, e, mode, e.step(false), "disappeared")
		})
	}
}

// A ClusterRole without the snapshot rules (an upgrade that kept the old
// one) is a reason for a live copy, and does not hold up the clean-up.
func TestSnapshotsForbidden(t *testing.T) {
	forbid := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Group == snapshotGroup {
				return apierrors.NewForbidden(schema.GroupResource{Group: snapshotGroup, Resource: "volumesnapshots"}, "", errors.New("no rule"))
			}
			return c.List(ctx, list, opts...)
		},
	}
	for _, mode := range []kbov1.VolumeSnapshotMode{kbov1.VolumeSnapshotIfAvailable, kbov1.VolumeSnapshotAlways} {
		e := newSnapshotEnv(t, mode, true, snapshotClass("default", testDriver, true))
		e.r.Reader = interceptor.NewClient(e.c.(client.WithWatch), forbid)
		item := e.step(false)
		switch {
		case mode == kbov1.VolumeSnapshotAlways && (item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, "may not list")):
			t.Fatalf("Always: phase %s, message %q", item.Phase, item.Message)
		case mode == kbov1.VolumeSnapshotIfAvailable && item.Method != kbov1.VolumeMethodLive:
			t.Fatalf("IfAvailable: method %s, message %q", item.Method, item.Message)
		}
		if err := e.r.removeSnapshots(context.Background(), e.backup); err != nil {
			t.Fatalf("%s: removeSnapshots: %v", mode, err)
		}
	}
}

// checkFallback checks a volume whose snapshot could not be used: failed
// with Always, read live (and refused: the claim is ReadWriteOncePod and in
// use) with IfAvailable, with an Event that says why.
func checkFallback(t *testing.T, e *snapshotEnv, mode kbov1.VolumeSnapshotMode, item *kbov1.VolumeBackupStatus, reason string) {
	t.Helper()
	if mode == kbov1.VolumeSnapshotAlways {
		if item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, reason) {
			t.Fatalf("Always: phase %s, message %q", item.Phase, item.Message)
		}
		return
	}
	if item.Method != kbov1.VolumeMethodLive || !strings.Contains(item.Message, "ReadWriteOncePod") {
		t.Fatalf("IfAvailable: method %s, phase %s, message %q", item.Method, item.Phase, item.Message)
	}
	select {
	case ev := <-e.events.Events:
		if !strings.Contains(ev, "SnapshotUnavailable") || !strings.Contains(ev, reason) {
			t.Fatalf("event = %q", ev)
		}
	default:
		t.Fatal("no event explains the fallback")
	}
}

// A snapshot requested by a reconcile whose status update was lost, and
// given up for a live copy at the next one, is still removed when the run
// finishes: no item says Snapshot then.
func TestSnapshotOfALostStatusIsRemovedAtTheEnd(t *testing.T) {
	ctx := context.Background()
	e := newSnapshotEnv(t, kbov1.VolumeSnapshotIfAvailable, true, snapshotClass("default", testDriver, true))
	lost := e.backup.Status.DeepCopy()
	e.step(false)
	if e.snapshot() == nil {
		t.Fatal("no snapshot was requested")
	}
	// The status update is lost, and the class goes before the next pass.
	e.backup.Status = *lost
	if err := e.c.Delete(ctx, snapshotClass("default", testDriver, true)); err != nil {
		t.Fatal(err)
	}
	if item := e.step(false); item.Method != kbov1.VolumeMethodLive {
		t.Fatalf("method %s, want Live", item.Method)
	}
	if !mayHaveSnapshots(e.backup) {
		t.Fatal("the run's clean-up would be skipped")
	}
	if err := e.r.removeSnapshots(ctx, e.backup); err != nil {
		t.Fatal(err)
	}
	if e.snapshot() != nil {
		t.Fatal("the snapshot of the lost status was left behind")
	}

	e.backup.Spec.Volumes.Snapshot = kbov1.VolumeSnapshotNever
	if mayHaveSnapshots(e.backup) {
		t.Fatal("a run that never snapshots looks for snapshots")
	}
}

func TestPickSnapshotClass(t *testing.T) {
	classes := []unstructured.Unstructured{
		*snapshotClass("b", testDriver, false),
		*snapshotClass("a", testDriver, false),
		*snapshotClass("c", "other", true),
	}
	cases := []struct {
		name, named, want, reason string
		classes                   []unstructured.Unstructured
	}{
		{"first by name without a default", "", "a", "", classes},
		{"the default wins", "", "d", "", append(classes, *snapshotClass("d", testDriver, true))},
		{"named", "b", "b", "", classes},
		{"named for another driver", "c", "", "is for driver other", classes},
		{"named and missing", "x", "", "does not exist", classes},
		{"none for the driver", "", "", "no VolumeSnapshotClass", classes[2:]},
	}
	for _, tc := range cases {
		got, reason := pickSnapshotClass(tc.classes, testDriver, tc.named)
		if got != tc.want || (tc.reason != "" && !strings.Contains(reason, tc.reason)) {
			t.Errorf("%s: got %q (%q), want %q (%q)", tc.name, got, reason, tc.want, tc.reason)
		}
	}
}
