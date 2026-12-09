package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

// etcdObjectLimit is the size of the largest object etcd stores by
// default (--max-request-bytes); the API server refuses a larger update
// with "etcdserver: request is too large".
const etcdObjectLimit = 1536 * 1024

// sizeLimited refuses, like etcd, a status update of an object whose
// serialized form exceeds etcdObjectLimit.
var sizeLimited = interceptor.Funcs{
	SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		data, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		if len(data) > etcdObjectLimit {
			return errors.New("etcdserver: request is too large")
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	},
}

// longItem is a volume item with long names and a message of the given size.
func longItem(i, message int) kbov1.VolumeBackupStatus {
	return kbov1.VolumeBackupStatus{
		Namespace: fmt.Sprintf("namespace-of-some-application-%03d", i%50), Name: fmt.Sprintf("data-statefulset-replica-%05d", i),
		Phase: kbov1.ComponentFailed, Message: strings.Repeat("m", message), Method: kbov1.VolumeMethodLive,
		Node: "worker-node-0123.example.internal", Files: 123456, Bytes: 12345678901, StoredBytes: 1234567890,
		ClaimUID: "0beb9586-ab4d-46e9-a686-71ce594ae5bf", VolumeName: "pvc-0beb9586-ab4d-46e9-a686-71ce594ae5bf",
		Type: kbov1.VolumeCopyIncremental, Parent: "nightly-20261209010000", Depth: 3, BytesSaved: 98765432100,
	}
}

// A run with many volumes that fail with long messages, and pods whose
// hooks fail with long output, would outgrow the largest object etcd
// stores: the status keeps every item, with shorter messages.
func TestFitStatusShortensMessagesOfALargeStatus(t *testing.T) {
	var status kbov1.BackupStatus
	status.Volumes = &kbov1.VolumesBackupStatus{}
	for i := range 1500 {
		status.Volumes.Items = append(status.Volumes.Items, longItem(i, maxStatusMessage))
	}
	hook := &kbov1.HookStatus{Phase: kbov1.HookFailed, Message: strings.Repeat("h", maxHookMessage)}
	for i := range 300 {
		status.Volumes.Hooks = append(status.Volumes.Hooks, kbov1.PodHooksStatus{
			Namespace: "shop", Pod: fmt.Sprintf("app-%05d", i), PreBackup: hook.DeepCopy(), PostBackup: hook.DeepCopy(),
		})
	}
	if size := statusSize(&status); size <= statusBudget {
		t.Fatalf("the test status has %d bytes, want more than the budget of %d", size, statusBudget)
	}

	fitStatus(&status)

	if size := statusSize(&status); size > statusBudget {
		t.Errorf("the fitted status has %d bytes, more than the budget of %d", size, statusBudget)
	}
	if n := len(status.Volumes.Items); n != 1500 {
		t.Fatalf("the fitted status has %d volume items, want all 1500", n)
	}
	item, pre := status.Volumes.Items[7], status.Volumes.Hooks[7].PreBackup
	if len(item.Message) > shortStatusMessage || !strings.HasPrefix(item.Message, "mmm") ||
		len(pre.Message) > shortStatusMessage || !strings.HasPrefix(pre.Message, "hhh") {
		t.Errorf("messages are %d and %d bytes, want the start of each, at most %d bytes",
			len(item.Message), len(pre.Message), shortStatusMessage)
	}
}

func TestFitStatusLeavesAStatusThatFits(t *testing.T) {
	var status kbov1.BackupStatus
	status.Volumes = &kbov1.VolumesBackupStatus{Items: []kbov1.VolumeBackupStatus{longItem(1, maxStatusMessage)}}
	want := status.DeepCopy()

	fitStatus(&status)

	if status.Volumes.Items[0].Message != want.Volumes.Items[0].Message {
		t.Errorf("a status that fits lost its message")
	}
}

// The bound for a plan leaves room for what its volumes get later, and
// still takes a couple of thousand volumes with long names.
func TestPlanFitsSomeThousandVolumes(t *testing.T) {
	plan := func(n int) *kbov1.BackupStatus {
		status := &kbov1.BackupStatus{Volumes: &kbov1.VolumesBackupStatus{}}
		for i := range n {
			item := longItem(i, 0)
			item.Phase, item.Method, item.Node, item.Files, item.Bytes, item.StoredBytes, item.BytesSaved = kbov1.ComponentPending, "", "", 0, 0, 0, 0
			status.Volumes.Items = append(status.Volumes.Items, item)
		}
		return status
	}
	if !planFits(plan(2000)) {
		t.Errorf("a plan of 2000 volumes does not fit")
	}
	if planFits(plan(4000)) {
		t.Errorf("a plan of 4000 volumes fits")
	}
	// Every volume of the plan copied, with a short message: the status
	// still fits in what etcd stores.
	full := plan(2000)
	for i := range full.Volumes.Items {
		full.Volumes.Items[i] = longItem(i, shortStatusMessage)
	}
	if size := statusSize(full); size > etcdObjectLimit-64<<10 {
		t.Errorf("2000 copied volumes need %d bytes, too close to the %d etcd stores", size, etcdObjectLimit)
	}
}

// Volumes skipped when the run is planned keep their size: the bound
// reserves room only for those still to be copied (thousands of claims
// that are not bound do not refuse a run of a few hundred).
func TestPlanFitsReservesNothingForSkippedVolumes(t *testing.T) {
	status := &kbov1.BackupStatus{Volumes: &kbov1.VolumesBackupStatus{}}
	for i := range 4500 {
		item := kbov1.VolumeBackupStatus{
			Namespace: fmt.Sprintf("namespace-of-some-application-%03d", i%50), Name: fmt.Sprintf("data-statefulset-replica-%05d", i),
			Phase: kbov1.ComponentSkipped, Message: "the claim is not bound to a volume",
		}
		if i < 500 {
			item = longItem(i, 0)
			item.Phase, item.Method, item.Node, item.Files, item.Bytes, item.StoredBytes, item.BytesSaved = kbov1.ComponentPending, "", "", 0, 0, 0, 0
		}
		status.Volumes.Items = append(status.Volumes.Items, item)
	}
	if statusSize(status)+len(status.Volumes.Items)*2*shortStatusMessage <= statusBudget {
		t.Fatalf("the plan fits even with room for every volume: the test proves nothing")
	}
	if !planFits(status) {
		t.Errorf("a plan of 500 volumes to copy and 4000 skipped does not fit (%d bytes)", statusSize(status))
	}
}

// A Backup that selects more volumes than its status can list fails at
// once with a message that says so; it must not retry an update the API
// server refuses for ever.
func TestRunWithMoreVolumesThanTheStatusHoldsFails(t *testing.T) {
	ctx := context.Background()
	objects := []client.Object{
		&kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: "cluster-uid"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&kbov1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "big", UID: "backup-uid"},
			Spec: kbov1.BackupSpec{
				StorageRef: kbov1.StorageReference{Name: "s3"},
				Etcd:       kbov1.EtcdBackupSpec{Enabled: new(false)},
				Manifests:  kbov1.ManifestsBackupSpec{Enabled: new(false)},
			},
		},
	}
	for i := range 6000 {
		claim := claimObj("shop", fmt.Sprintf("data-statefulset-with-a-long-name-replica-%05d", i))
		claim.UID = types.UID(fmt.Sprintf("0beb9586-ab4d-46e9-a686-%012d", i))
		claim.Spec.VolumeName = "pvc-" + string(claim.UID)
		objects = append(objects, claim)
	}
	scheme := hookScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&kbov1.Backup{}, &kbov1.BackupStorage{}).WithInterceptorFuncs(sizeLimited).Build()
	s := newFakeStore(t)
	r := &BackupReconciler{
		Client: c, Reader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(64),
		Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "big"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var backup kbov1.Backup
	if err := c.Get(ctx, types.NamespacedName{Name: "big"}, &backup); err != nil {
		t.Fatal(err)
	}
	if backup.Status.Phase != kbov1.BackupFailed || !strings.Contains(backup.Status.Message, "6000 volumes") {
		t.Errorf("the Backup is %q with %q, want Failed with a message that names its 6000 volumes",
			backup.Status.Phase, backup.Status.Message)
	}
}

// The index of a large backup keeps its messages whole: importing it
// stores the status with them cut, instead of an update the API server
// refuses on every scan.
func TestImportOfALargeBackupFits(t *testing.T) {
	ctx := context.Background()
	scheme := hookScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&kbov1.Backup{}, &kbov1.BackupStorage{}).WithInterceptorFuncs(sizeLimited).Build()
	r := &StorageReconciler{Client: c, Scheme: scheme, Config: &Config{Namespace: "kbo-system"}}
	index := &layout.Index{FormatVersion: 1, Backup: kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "big"},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "old"}},
		Status:     kbov1.BackupStatus{Phase: kbov1.BackupPartiallyFailed, Volumes: &kbov1.VolumesBackupStatus{}},
	}}
	for i := range 1500 {
		index.Backup.Status.Volumes.Items = append(index.Backup.Status.Volumes.Items, longItem(i, 1024))
	}
	storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"}}
	if err := r.createImported(ctx, storage, index); err != nil {
		t.Fatal(err)
	}
	var got kbov1.Backup
	if err := c.Get(ctx, client.ObjectKey{Name: "big"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != kbov1.BackupPartiallyFailed || len(got.Status.Volumes.Items) != 1500 {
		t.Errorf("imported status: phase %q, %d items", got.Status.Phase, len(got.Status.Volumes.Items))
	}
}
