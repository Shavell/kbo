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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	// readiness is what the gateway pod answers, at its own address and,
	// while serviceUp, through its Service.
	readiness gateway.Readiness
	// serviceUp says that the Service leads to the gateway: its pod is
	// ready, and the Service's endpoints know it.
	serviceUp bool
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
		Open: func(context.Context, string) (gatewayClient, error) {
			return throughService{fakeGateway{f.store}, f}, nil
		},
		StatusAt: func(_ context.Context, storage, address string) (gateway.Readiness, error) {
			f.asked = append(f.asked, address)
			return f.readiness, nil
		},
	}
	return f
}

// throughService is the gateway reached through its Service, which has
// no endpoint unless the fixture's serviceUp.
type throughService struct {
	fakeGateway
	f *storageFixture
}

func (g throughService) Status(context.Context) (gateway.Readiness, error) {
	if !g.f.serviceUp {
		return gateway.Readiness{}, errors.New("dial tcp 10.43.0.10:8443: connect: connection refused")
	}
	return g.f.readiness, nil
}

// probed returns what a gateway answers after a probe.
func probed(message string) gateway.Readiness {
	return gateway.Readiness{Ready: message == "", Message: message, Checked: testNow}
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
	f.readiness = probed("write: storage access denied: The access key ID you provided does not exist (InvalidAccessKeyId)")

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

// The storage is ready when its gateway answers through the Service, as
// agents reach it; its pod is asked only when the Service cannot be.
func TestStorageIsReadyWhenTheGatewayIs(t *testing.T) {
	f := newStorageFixture(t)
	f.ready()
	if s := f.storage(); s.Status.Phase != kbov1.BackupStorageReady || s.Status.Message != "" || s.Status.LastSyncTime == nil {
		t.Fatalf("status = %s %q, want Ready and scanned", s.Status.Phase, s.Status.Message)
	}
	if got := f.events(); len(got) != 1 || !strings.HasPrefix(got[0], "Normal Ready ") {
		t.Fatalf("events = %q, want one Ready Event", got)
	}
	if len(f.asked) != 0 {
		t.Fatalf("the pod was asked at %v, want the Service only", f.asked)
	}
}

// A gateway whose probe passes but whose Service does not lead to it yet,
// and one whose first probe still runs, are starting: no Warning, and no
// scan through a Service that would refuse it.
func TestStorageWaitsForTheServiceAndTheFirstProbe(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readiness gateway.Readiness
	}{
		{"the Service lags behind the ready pod", probed("")},
		{"the first probe runs", gateway.Readiness{Message: "the storage was not probed yet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFixture(t)
			f.ready()
			f.events()
			f.serviceUp, f.readiness = false, tc.readiness
			f.now = f.now.Add(kbov1.DefaultSyncPeriod)
			f.reconcile()
			s := f.storage()
			if s.Status.Message != "The storage gateway is starting" || !s.Status.LastSyncTime.Time.Equal(testNow) {
				t.Fatalf("status = %s %q, last scan %v; want starting, not scanned again", s.Status.Phase, s.Status.Message, s.Status.LastSyncTime)
			}
			for _, e := range f.events() {
				if !strings.HasPrefix(e, "Warning GatewayNotReady ") {
					t.Fatalf("event %q, want none but the one of a ready storage that stopped being ready", e)
				}
			}
		})
	}
}

// ready makes the gateway answer its probe and its Deployment available,
// and reconciles: the storage is ready and scanned.
func (f *storageFixture) ready() {
	f.t.Helper()
	f.readiness, f.serviceUp = probed(""), true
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

	// The gateway restarts: the storage is not ready for a while, and the
	// scan when it is again finds the same.
	ready := f.r.StatusAt
	f.serviceUp = false
	f.r.StatusAt = func(context.Context, string, string) (gateway.Readiness, error) {
		return gateway.Readiness{}, errors.New("connection refused")
	}
	f.now = f.now.Add(time.Minute)
	f.reconcile()
	if s := f.storage(); s.Status.Message != "The storage gateway is starting" {
		t.Fatalf("while the gateway restarts: %q", s.Status.Message)
	}
	f.r.StatusAt, f.serviceUp = ready, true
	f.now = f.now.Add(time.Minute)
	f.reconcile()
	check("after the gateway restarted")
	f.events()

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
	id, err := age.GenerateHybridIdentity()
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

// backupObject returns a Completed Backup of a storage; imported ones carry
// the label and deletionPolicy Retain, as the import makes them.
func backupObject(name, storage string, imported bool) *kbov1.Backup {
	b := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{kbov1.Finalizer}},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: storage}},
		Status:     kbov1.BackupStatus{Phase: kbov1.BackupCompleted},
	}
	if imported {
		b.Labels = map[string]string{kbov1.LabelImported: "true"}
		b.Spec.DeletionPolicy = kbov1.DeletionPolicyRetain
	}
	return b
}

// gone reports whether a Backup object is deleted or being deleted.
func (f *storageFixture) gone(name string) bool {
	f.t.Helper()
	var b kbov1.Backup
	err := f.c.Get(context.Background(), types.NamespacedName{Name: name}, &b)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return !b.DeletionTimestamp.IsZero()
}

// The source cluster's retention deletes backups another cluster imported.
// The scan removes the imported objects whose index is gone, and nothing
// else: no data, and no Backup this cluster made itself.
func TestImportedBackupsWhoseIndexIsGoneAreRemoved(t *testing.T) {
	f := newStorageFixture(t,
		backupObject("pruned", "s3", true),           // imported; its directory is gone
		backupObject("own", "s3", false),             // made here; no directory either
		backupObject("elsewhere", "other", true),     // imported from another storage
		backupObject("half-deleted", "s3", true),     // its index is gone, a chunk is left
		backupObject("still-there-own", "s3", false), // made here, in the storage
	)
	f.putIndex("still-there-own", false)
	f.putIndex("kept", false)
	if _, err := f.store.Put(context.Background(), "backups/half-deleted/etcd/snapshot.db.zst.00000", strings.NewReader("chunk")); err != nil {
		t.Fatal(err)
	}
	f.ready()

	for name, want := range map[string]bool{
		"pruned": true, "half-deleted": true,
		"own": false, "elsewhere": false, "still-there-own": false, "kept": false,
	} {
		if got := f.gone(name); got != want {
			t.Errorf("Backup %s removed = %v, want %v", name, got, want)
		}
	}
	if s := f.storage(); s.Status.Backups != 2 {
		t.Errorf("%d backups found, want kept and still-there-own", s.Status.Backups)
	}
	got := f.events()
	for _, name := range []string{"pruned", "half-deleted"} {
		want := "Normal ImportRemoved Backup " + name + " was imported from this storage, which no longer holds its index: the object is deleted, no data"
		if !slices.Contains(got, want) {
			t.Errorf("events = %q, want %q", got, want)
		}
	}
	// Nothing of the storage was deleted.
	if _, err := f.store.Stat(context.Background(), "backups/half-deleted/etcd/snapshot.db.zst.00000"); err != nil {
		t.Errorf("the chunk of half-deleted: %v", err)
	}

	// The source deletes "kept" too: the next scan removes it.
	if _, err := f.store.DeletePrefix(context.Background(), layout.BackupPrefix("kept")); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(kbov1.DefaultSyncPeriod)
	f.reconcile()
	if !f.gone("kept") || f.gone("still-there-own") {
		t.Fatalf("kept removed = %v, still-there-own removed = %v; want true and false", f.gone("kept"), f.gone("still-there-own"))
	}
}
