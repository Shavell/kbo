package controller

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// storageFixture is a StorageReconciler on a fake cluster with an S3
// storage "s3" whose gateway pod runs at podIP.
type storageFixture struct {
	t        *testing.T
	r        *StorageReconciler
	c        client.Client
	store    store.Store
	recorder *events.FakeRecorder
	// readiness is what the gateway pod answers at its own address.
	readiness gateway.Readiness
	// asked are the addresses the operator asked for the gateway's status.
	asked []string
	// now is the clock of the reconciler.
	now time.Time
}

const gatewayPodIP = "10.42.0.7"

func newStorageFixture(t *testing.T, objects ...client.Object) *storageFixture {
	t.Helper()
	storage := &kbov1.BackupStorage{
		ObjectMeta: metav1.ObjectMeta{Name: "s3", Generation: 1},
		Spec: kbov1.BackupStorageSpec{S3: &kbov1.S3StorageSpec{
			Endpoint: "https://s3.example.com", Bucket: "backups",
			CredentialsSecretRef: kbov1.SecretReference{Name: "s3-credentials"},
		}},
	}
	credentials := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: "s3-credentials"},
		Data:       map[string][]byte{SecretKeyAccessKeyID: []byte("id"), SecretKeySecretAccessKey: []byte("secret")},
	}
	// The gateway runs, but its probe fails: it is not ready.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: "kbo-gateway-s3-5d8f9", Labels: gatewaySelector("s3"), UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: gatewayPodIP, Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		}},
	}
	objects = append(objects, storage, credentials, pod)
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(objects...).
		WithStatusSubresource(&kbov1.BackupStorage{}, &kbov1.Backup{}, &appsv1.Deployment{}).Build()
	f := &storageFixture{t: t, c: c, store: newFakeStore(t), recorder: events.NewFakeRecorder(32), now: testNow}
	f.r = &StorageReconciler{
		Client: c, Reader: c, Scheme: c.Scheme(), Recorder: f.recorder,
		Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return f.now }},
		// Through its Service a gateway that is not ready cannot be reached.
		Open: func(context.Context, string) (gatewayClient, error) {
			return serviceWithoutEndpoint{fakeGateway{f.store}}, nil
		},
		StatusAt: func(_ context.Context, storage, address string) (gateway.Readiness, error) {
			f.asked = append(f.asked, address)
			return f.readiness, nil
		},
	}
	return f
}

// serviceWithoutEndpoint is a gateway reached through a Service that has
// no ready endpoint: its status cannot be asked.
type serviceWithoutEndpoint struct{ fakeGateway }

func (serviceWithoutEndpoint) Status(context.Context) (gateway.Readiness, error) {
	return gateway.Readiness{}, errors.New("dial tcp 10.43.0.10:8443: connect: connection refused")
}

func (f *storageFixture) reconcile() ctrl.Result {
	f.t.Helper()
	result, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "s3"}})
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

func (f *storageFixture) storage() *kbov1.BackupStorage {
	f.t.Helper()
	var s kbov1.BackupStorage
	if err := f.c.Get(context.Background(), types.NamespacedName{Name: "s3"}, &s); err != nil {
		f.t.Fatal(err)
	}
	return &s
}

// events returns the Events recorded since the last call.
func (f *storageFixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// A gateway whose probe fails from its start is never ready, and its
// Service never leads to it. The operator asks its pod directly, so the
// storage says why it cannot be used.
func TestStorageShowsTheProbeErrorOfAGatewayThatWasNeverReady(t *testing.T) {
	f := newStorageFixture(t)
	f.readiness = gateway.Readiness{Message: "write: storage access denied: The access key ID you provided does not exist (InvalidAccessKeyId)"}

	f.reconcile()

	s := f.storage()
	want := "The storage cannot be used: write: storage access denied: The access key ID you provided does not exist (InvalidAccessKeyId)"
	ready := meta.FindStatusCondition(s.Status.Conditions, kbov1.ConditionReady)
	if s.Status.Phase != kbov1.BackupStorageUnavailable || s.Status.Message != want ||
		ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != ReasonStorageFailed || ready.Message != want {
		t.Fatalf("status = %s %q, condition %+v; want Unavailable with the probe's error", s.Status.Phase, s.Status.Message, ready)
	}
	if got := strings.Join(f.asked, ","); got != gatewayPodIP+":8443" {
		t.Fatalf("asked %q for the status, want the pod's address", got)
	}
	if got := f.events(); len(got) != 1 || got[0] != "Warning StorageUnavailable "+want {
		t.Fatalf("events = %q, want one Warning with the probe's error", got)
	}

	// The same error again is no new Event.
	f.reconcile()
	if got := f.events(); len(got) != 0 {
		t.Fatalf("events = %q, want none for the same problem", got)
	}
}

// A storage whose gateway is merely starting records no Warning; a
// Secret that is missing from the start does.
func TestStorageWarnsOnceForAProblemOfItsOwn(t *testing.T) {
	f := newStorageFixture(t)
	f.r.StatusAt = func(context.Context, string, string) (gateway.Readiness, error) {
		return gateway.Readiness{}, errors.New("connection refused") // the container does not listen yet
	}
	f.reconcile()
	if s := f.storage(); s.Status.Message != "The storage gateway is starting" {
		t.Fatalf("message = %q, want the gateway starting", s.Status.Message)
	}
	if got := f.events(); len(got) != 0 {
		t.Fatalf("events = %q, want none while the gateway starts", got)
	}

	var credentials corev1.Secret
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: "s3-credentials"}, &credentials); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(context.Background(), &credentials); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if got := f.events(); len(got) != 1 || !strings.HasPrefix(got[0], "Warning SecretNotFound Secret kbo-system/s3-credentials") {
		t.Fatalf("events = %q, want one SecretNotFound Warning", got)
	}
}

// When the gateway is ready, the operator still asks the pod: the result
// is the same as through the Service.
func TestStorageIsReadyWhenTheGatewayIs(t *testing.T) {
	f := newStorageFixture(t)
	f.ready()
	if s := f.storage(); s.Status.Phase != kbov1.BackupStorageReady || s.Status.Message != "" {
		t.Fatalf("status = %s %q, want Ready", s.Status.Phase, s.Status.Message)
	}
	if got := f.events(); len(got) != 1 || !strings.HasPrefix(got[0], "Normal Ready ") {
		t.Fatalf("events = %q, want one Ready Event", got)
	}
}

// ready makes the gateway answer its probe and its Deployment available,
// and reconciles: the storage is ready and scanned.
func (f *storageFixture) ready() {
	f.t.Helper()
	f.readiness = gateway.Readiness{Ready: true}
	f.reconcile() // creates the Deployment
	var deployment appsv1.Deployment
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: "kbo-gateway-s3"}, &deployment); err != nil {
		f.t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, UpdatedReplicas: 1, Replicas: 1, AvailableReplicas: 1}
	if err := f.c.Status().Update(context.Background(), &deployment); err != nil {
		f.t.Fatal(err)
	}
	f.reconcile()
}

// putIndex stores the index of a Completed backup; with age it is stored
// as the gateway of an encrypted storage stores it, which is what a
// gateway without the key returns.
func (f *storageFixture) putIndex(name string, age bool) {
	f.t.Helper()
	data := []byte(`{"formatVersion":1,"backup":{"metadata":{"name":"` + name + `"},"spec":{"storageRef":{"name":"elsewhere"}},"status":{"phase":"Completed"}}}`)
	if age {
		data = []byte("age-encryption.org/v1\n-> X25519 c3RhbnphCg\nYm9keQo\n--- aGVhZGVyCg\n\x8f\x01\x02ciphertext")
	}
	if _, err := f.store.Put(context.Background(), layout.IndexKey(name), bytes.NewReader(data)); err != nil {
		f.t.Fatal(err)
	}
}

// A storage read without the key of its encrypted backups would import
// none of them and look fine. It is not ready, and says why.
func TestStorageWithEncryptedBackupsAndNoKey(t *testing.T) {
	f := newStorageFixture(t)
	f.putIndex("nightly-1", true)
	f.putIndex("nightly-2", true)
	f.putIndex("plain", false)
	f.ready()

	want := "The storage holds encrypted backups (2 found), but this BackupStorage has no key: " +
		"set spec.encryption with the key that encrypted them"
	check := func(when string) {
		t.Helper()
		s := f.storage()
		ready := meta.FindStatusCondition(s.Status.Conditions, kbov1.ConditionReady)
		if s.Status.Phase != kbov1.BackupStorageUnavailable || s.Status.Message != want ||
			ready.Status != metav1.ConditionFalse || ready.Reason != ReasonEncryptionKeyMissing || ready.Message != want {
			t.Fatalf("%s: status = %s %q, condition %+v; want Unavailable because of the key", when, s.Status.Phase, s.Status.Message, ready)
		}
		if s.Status.Backups != 1 {
			t.Fatalf("%s: %d backups found, want the unencrypted one", when, s.Status.Backups)
		}
	}
	check("after the scan")
	if err := f.c.Get(context.Background(), types.NamespacedName{Name: "plain"}, &kbov1.Backup{}); err != nil {
		t.Fatalf("the unencrypted backup was not imported: %v", err)
	}
	got := f.events()
	if !slices.Contains(got, "Warning EncryptionKeyMissing "+want) {
		t.Fatalf("events = %q, want a Warning EncryptionKeyMissing", got)
	}
	for _, e := range got {
		if strings.Contains(e, "invalid backup index") || strings.Contains(e, "ImportFailed") {
			t.Fatalf("event %q: the encrypted backups are reported one by one", e)
		}
	}

	// Until the next scan the storage keeps what the last one found.
	f.now = f.now.Add(time.Minute)
	f.reconcile()
	check("between scans")
	if got := f.events(); len(got) != 0 {
		t.Fatalf("events = %q, want none between scans", got)
	}

	// The encrypted backups are gone: the next scan finds the storage fine.
	for _, name := range []string{"nightly-1", "nightly-2"} {
		if _, err := f.store.DeletePrefix(context.Background(), layout.BackupPrefix(name)); err != nil {
			t.Fatal(err)
		}
	}
	f.now = f.now.Add(kbov1.DefaultSyncPeriod)
	f.reconcile()
	if s := f.storage(); s.Status.Phase != kbov1.BackupStorageReady {
		t.Fatalf("status = %s %q, want Ready once no encrypted backup is left", s.Status.Phase, s.Status.Message)
	}
}

// A changed spec (here: the key added) is scanned again as soon as the
// storage is ready, not a sync period later, and the key is not missing
// any more from that moment on.
func TestStorageScansAgainAfterItsSpecChanged(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	keys := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: "age"},
		Data: map[string][]byte{SecretKeyAgeIdentity: []byte(id.String())}}
	f := newStorageFixture(t, keys)
	f.putIndex("nightly-1", true)
	f.ready()
	if s := f.storage(); s.Status.Phase != kbov1.BackupStorageUnavailable || s.Status.LastSyncTime == nil {
		t.Fatalf("status = %s %q, want Unavailable after a scan", s.Status.Phase, s.Status.Message)
	}

	s := f.storage()
	s.Spec.Encryption = &kbov1.EncryptionSpec{SecretRef: kbov1.SecretReference{Name: "age"}}
	s.Generation++
	if err := f.c.Update(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	// The gateway now decrypts: what it returns is the plain index.
	f.putIndex("nightly-1", false)
	f.now = f.now.Add(time.Minute)
	f.reconcile()
	s = f.storage()
	if s.Status.Phase != kbov1.BackupStorageReady || !s.Status.LastSyncTime.Time.Equal(f.now) || s.Status.Backups != 1 {
		t.Fatalf("status = %s %q, last scan %v, %d backups; want Ready, scanned now, one backup",
			s.Status.Phase, s.Status.Message, s.Status.LastSyncTime, s.Status.Backups)
	}
}
