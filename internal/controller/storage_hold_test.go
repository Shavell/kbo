package controller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// runningBackup returns a Backup of a storage in a phase.
func runningBackup(name, storage string, phase kbov1.BackupPhase) *kbov1.Backup {
	return &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: storage}},
		Status:     kbov1.BackupStatus{Phase: phase},
	}
}

// runningRestore returns a Restore of a Backup in a phase.
func runningRestore(name, backup string, phase kbov1.RestorePhase) *kbov1.Restore {
	return &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       kbov1.RestoreSpec{BackupRef: kbov1.BackupReference{Name: backup}},
		Status:     kbov1.RestoreStatus{Phase: phase},
	}
}

// agentJobOf returns an agent Job of a storage in namespace app, finished
// or not.
func agentJobOf(name, storage string, finished bool) *batchv1.Job {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: name, Labels: map[string]string{
		kbov1.LabelManagedBy: kbov1.ManagedByValue, kbov1.LabelComponent: RoleVolumeBackup, kbov1.LabelStorage: storage,
	}}}
	if finished {
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	}
	return job
}

func (f *storageFixture) deployment() *appsv1.Deployment {
	f.t.Helper()
	var d appsv1.Deployment
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: "kbo-gateway-s3"}, &d); err != nil {
		f.t.Fatal(err)
	}
	return &d
}

func (f *storageFixture) create(objects ...client.Object) {
	f.t.Helper()
	for _, o := range objects {
		if err := f.c.Create(context.Background(), o); err != nil {
			f.t.Fatal(err)
		}
	}
}

// setBandwidth changes spec.gateway.bandwidth of the storage, which
// changes its gateway's pod template.
func (f *storageFixture) setBandwidth(bandwidth string) {
	f.t.Helper()
	s := f.storage()
	s.Spec.Gateway.Bandwidth = quantity(bandwidth)
	s.Generation++
	if err := f.c.Update(context.Background(), s); err != nil {
		f.t.Fatal(err)
	}
}

// gatewayBandwidth returns the bandwidth the gateway's pod template sets.
func gatewayBandwidth(d *appsv1.Deployment) string {
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		if e.Name == EnvBandwidth {
			return e.Value
		}
	}
	return ""
}

func (f *storageFixture) upToDate() *metav1.Condition {
	f.t.Helper()
	c := meta.FindStatusCondition(f.storage().Status.Conditions, kbov1.ConditionGatewayUpToDate)
	if c == nil {
		f.t.Fatal("no GatewayUpToDate condition")
	}
	return c
}

// checkHeld checks that the gateway still runs the template without a
// bandwidth, and that the storage, still ready, says why.
func (f *storageFixture) checkHeld(when, runs string) {
	f.t.Helper()
	if got := gatewayBandwidth(f.deployment()); got != "" {
		f.t.Fatalf("%s: the gateway's template has the bandwidth %q, want the old template", when, got)
	}
	s := f.storage()
	want := "A gateway update waits for " + runs + ". It rolls out when no run uses the storage any more, at the latest at "
	if s.Status.Phase != kbov1.BackupStorageReady || !strings.HasPrefix(s.Status.Message, want) {
		f.t.Fatalf("%s: status = %s %q, want Ready with %q", when, s.Status.Phase, s.Status.Message, want)
	}
	if c := f.upToDate(); c.Status != metav1.ConditionFalse || c.Reason != ReasonWaitingForRuns || c.Message != s.Status.Message {
		f.t.Fatalf("%s: GatewayUpToDate = %+v, want False, WaitingForRuns, the status message", when, c)
	}
}

// checkRolledOut checks that the gateway's template has the bandwidth and
// the storage no hold.
func (f *storageFixture) checkRolledOut(when string) {
	f.t.Helper()
	if got := gatewayBandwidth(f.deployment()); got != "1048576" {
		f.t.Fatalf("%s: the gateway's bandwidth is %q, want the new template's", when, got)
	}
	if s := f.storage(); s.Status.Phase != kbov1.BackupStorageReady || s.Status.Message != "" {
		f.t.Fatalf("%s: status = %s %q, want Ready without a message", when, s.Status.Phase, s.Status.Message)
	}
	if c := f.upToDate(); c.Status != metav1.ConditionTrue || c.Reason != ReasonUpToDate {
		f.t.Fatalf("%s: GatewayUpToDate = %+v, want True", when, c)
	}
}

// The first gateway of a storage is created at once, whatever runs.
func TestGatewayCreationIsNeverHeld(t *testing.T) {
	f := newStorageFixture(t, runningBackup("running", "s3", kbov1.BackupInProgress), agentJobOf("agent", "s3", false))
	f.reconcile()
	d := f.deployment()
	if d.Annotations[AnnotationTemplateHash] != templateHash(&d.Spec.Template) || d.Spec.Template.Annotations[AnnotationConfigHash] == "" {
		t.Fatalf("annotations %v, template %v: want the hash of the template that was written", d.Annotations, d.Spec.Template.Annotations)
	}
	if c := f.upToDate(); c.Status != metav1.ConditionTrue {
		t.Fatalf("GatewayUpToDate = %+v, want True", c)
	}
	for _, e := range f.events() {
		if strings.Contains(e, ReasonWaitingForRuns) {
			t.Fatalf("event %q for a gateway that is created", e)
		}
	}
}

// While a run of the storage has not finished, its gateway keeps the pod
// template that runs; the update rolls out once no run uses the storage.
func TestGatewayUpdateWaitsForTheRunsOfItsStorage(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs []client.Object
		// what the message names
		describe string
		finish   func(f *storageFixture)
	}{
		{
			name: "a Backup in progress", describe: "1 run: Backup nightly",
			runs: []client.Object{runningBackup("nightly", "s3", kbov1.BackupInProgress)},
			finish: func(f *storageFixture) {
				b := &kbov1.Backup{}
				if err := f.c.Get(context.Background(), types.NamespacedName{Name: "nightly"}, b); err != nil {
					f.t.Fatal(err)
				}
				b.Status.Phase = kbov1.BackupCompleted
				if err := f.c.Status().Update(context.Background(), b); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			name: "a Backup about to start", describe: "1 run: Backup nightly",
			runs: []client.Object{runningBackup("nightly", "s3", kbov1.BackupPending)},
			finish: func(f *storageFixture) {
				if err := f.c.Delete(context.Background(), runningBackup("nightly", "s3", "")); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			name: "a Restore in progress", describe: "1 run: Restore back",
			runs: []client.Object{runningBackup("source", "s3", kbov1.BackupCompleted), runningRestore("back", "source", kbov1.RestoreInProgress)},
			finish: func(f *storageFixture) {
				rs := &kbov1.Restore{}
				if err := f.c.Get(context.Background(), types.NamespacedName{Name: "back"}, rs); err != nil {
					f.t.Fatal(err)
				}
				rs.Status.Phase = kbov1.RestorePartiallyFailed
				if err := f.c.Update(context.Background(), rs); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			// An agent whose run has finished, or of an earlier version.
			name: "an agent Job", describe: "1 run: Job app/kbo-volume-backup-1",
			runs: []client.Object{agentJobOf("kbo-volume-backup-1", "s3", false)},
			finish: func(f *storageFixture) {
				job := &batchv1.Job{}
				if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "app", Name: "kbo-volume-backup-1"}, job); err != nil {
					f.t.Fatal(err)
				}
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				if err := f.c.Status().Update(context.Background(), job); err != nil {
					f.t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFixture(t)
			f.ready()
			f.events()
			before := f.deployment()
			f.create(tc.runs...)
			f.setBandwidth("1Mi")
			f.now = f.now.Add(time.Minute)
			if result := f.reconcile(); result.RequeueAfter != holdRequeue {
				t.Fatalf("requeue after %v, want %v while the update waits", result.RequeueAfter, holdRequeue)
			}
			f.checkHeld("while the run uses the storage", tc.describe)
			if got := f.deployment().Annotations[AnnotationTemplateHash]; got != before.Annotations[AnnotationTemplateHash] {
				t.Fatalf("template hash %s, want the one of the template that runs, %s", got, before.Annotations[AnnotationTemplateHash])
			}
			want := "Normal WaitingForRuns " + f.storage().Status.Message
			if got := f.events(); !slices.Equal(got, []string{want}) {
				t.Fatalf("events = %q, want %q", got, want)
			}
			if !strings.HasSuffix(f.storage().Status.Message, f.now.Add(kbov1.DefaultBackupTimeout).UTC().Format(time.RFC3339)) {
				t.Fatalf("message %q, want the end of the wait 6h from now", f.storage().Status.Message)
			}
			// The changed spec is scanned with the new gateway, not the old.
			if last := f.storage().Status.LastSyncTime; last != nil {
				t.Fatalf("scanned at %v through the gateway whose update waits", last)
			}

			// Still waiting: no new Event.
			f.now = f.now.Add(time.Minute)
			f.reconcile()
			f.checkHeld("a minute later", tc.describe)
			if got := f.events(); len(got) != 0 {
				t.Fatalf("events = %q, want none while the update keeps waiting", got)
			}

			tc.finish(f)
			f.now = f.now.Add(time.Minute)
			f.reconcile()
			f.checkRolledOut("after the run")
			if last := f.storage().Status.LastSyncTime; last == nil || !last.Time.Equal(f.now) {
				t.Fatalf("last scan %v, want one with the updated gateway", last)
			}
			got := f.events()
			if len(got) != 1 || !strings.HasPrefix(got[0], "Normal GatewayUpdated The gateway update that waited for runs since ") {
				t.Fatalf("events = %q, want one GatewayUpdated", got)
			}
		})
	}
}

// Runs of other storages, runs that finished, a Backup whose data is being
// deleted and Jobs that ended hold nothing.
func TestGatewayIsNotHeldByRunsThatDoNotUseIt(t *testing.T) {
	f := newStorageFixture(t,
		runningBackup("elsewhere", "other", kbov1.BackupInProgress),
		runningBackup("done", "s3", kbov1.BackupCompleted),
		runningBackup("failed", "s3", kbov1.BackupFailed),
		runningBackup("pruned", "s3", kbov1.BackupDeleting),
		runningRestore("from-elsewhere", "elsewhere", kbov1.RestoreInProgress),
		runningRestore("restored", "done", kbov1.RestoreCompleted),
		agentJobOf("finished", "s3", true),
		agentJobOf("other-agent", "other", false),
	)
	f.ready()
	f.events()
	f.setBandwidth("1Mi")
	f.reconcile()
	f.checkRolledOut("with no run of the storage")
	for _, e := range f.events() {
		if strings.Contains(e, "GatewayUpdate") || strings.Contains(e, ReasonWaitingForRuns) {
			t.Fatalf("event %q, want none about the update", e)
		}
	}
}

// A gateway that does not serve (its pod is gone or not ready) has nothing
// to protect: its update rolls out at once.
func TestGatewayThatDoesNotServeIsNotHeld(t *testing.T) {
	f := newStorageFixture(t, runningBackup("nightly", "s3", kbov1.BackupInProgress))
	f.ready()
	d := f.deployment()
	d.Status.AvailableReplicas, d.Status.UnavailableReplicas = 0, 1
	if err := f.c.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.setBandwidth("1Mi")
	f.reconcile()
	if got := gatewayBandwidth(f.deployment()); got != "1048576" {
		t.Fatalf("bandwidth %q, want the new template at once", got)
	}
	if c := f.upToDate(); c.Status != metav1.ConditionTrue {
		t.Fatalf("GatewayUpToDate = %+v, want True", c)
	}
}

// The wait is bounded by the longest timeout of the runs, at least the
// default: then the update rolls out anyway, with a Warning.
func TestGatewayUpdateRollsOutAfterTheLongestTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout *metav1.Duration
		bound   time.Duration
	}{
		{"the default timeout", nil, kbov1.DefaultBackupTimeout},
		{"a shorter timeout", &metav1.Duration{Duration: time.Hour}, kbov1.DefaultBackupTimeout},
		{"a longer timeout", &metav1.Duration{Duration: 12 * time.Hour}, 12 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stuck := runningBackup("stuck", "s3", kbov1.BackupInProgress)
			stuck.Spec.Timeout = tc.timeout
			f := newStorageFixture(t, stuck)
			f.ready()
			f.events()
			f.setBandwidth("1Mi")
			start := f.now
			f.reconcile()
			f.checkHeld("at first", "1 run: Backup stuck")
			f.events()

			f.now = start.Add(tc.bound - time.Second)
			f.reconcile()
			f.checkHeld("just before the bound", "1 run: Backup stuck")

			f.now = start.Add(tc.bound)
			f.reconcile()
			f.checkRolledOut("at the bound")
			want := "Warning GatewayUpdateForced The gateway update rolls out although 1 run: Backup stuck uses the storage: it waited since " +
				start.UTC().Format(time.RFC3339) + " for " + tc.bound.String() + ", the longest timeout of the runs"
			if got := f.events(); len(got) != 1 || !strings.HasPrefix(got[0], want) {
				t.Fatalf("events = %q, want %q…", got, want)
			}
			// The stuck run goes on: the new template stays.
			f.now = f.now.Add(time.Minute)
			f.reconcile()
			f.checkRolledOut("after the bound")
			if got := f.events(); len(got) != 0 {
				t.Fatalf("events = %q, want none after the rollout", got)
			}
		})
	}
}

// A gateway Deployment of an earlier version has no template hash: while a
// run of that version uses the storage, it keeps the old image.
func TestGatewayOfAnEarlierVersionKeepsServingItsRuns(t *testing.T) {
	f := newStorageFixture(t)
	f.ready()
	f.events()
	// What an earlier version wrote: another image, no template hash.
	d := f.deployment()
	delete(d.Annotations, AnnotationTemplateHash)
	delete(d.Annotations, AnnotationAppliedHash)
	d.Spec.Template.Spec.Containers[0].Image = "kbo:0.4.0"
	if err := f.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.create(runningBackup("inflight", "s3", kbov1.BackupInProgress))

	f.reconcile()
	d = f.deployment()
	if image := d.Spec.Template.Spec.Containers[0].Image; image != "kbo:0.4.0" {
		t.Fatalf("image %s, want the old one while its run goes on", image)
	}
	if _, ok := d.Annotations[AnnotationTemplateHash]; ok || d.Annotations[AnnotationAppliedHash] == "" {
		t.Fatalf("annotations %v: want the Deployment applied without a template hash", d.Annotations)
	}
	if c := f.upToDate(); c.Status != metav1.ConditionFalse {
		t.Fatalf("GatewayUpToDate = %+v, want False", c)
	}

	if err := f.c.Delete(context.Background(), runningBackup("inflight", "s3", "")); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if d = f.deployment(); d.Spec.Template.Spec.Containers[0].Image != "kbo:test" || d.Annotations[AnnotationTemplateHash] != templateHash(&d.Spec.Template) {
		t.Fatalf("image %s, annotations %v: want the current template", d.Spec.Template.Spec.Containers[0].Image, d.Annotations)
	}
}

// certificateOf returns the end of the certificate in the gateway Secret.
func (f *storageFixture) certificate() (pemData string, notAfter time.Time) {
	f.t.Helper()
	var secret corev1.Secret
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: "kbo-gateway-s3"}, &secret); err != nil {
		f.t.Fatal(err)
	}
	block, _ := pem.Decode(secret.Data[SecretKeyTLSCert])
	if block == nil {
		f.t.Fatal("no certificate in the gateway Secret")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(secret.Data[SecretKeyTLSCert]), cert.NotAfter
}

// The gateway that serves runs serves the certificate of its Secret, and
// clients trust only that one: its renewal waits with the update, unless
// the certificate ends sooner than the runs.
func TestCertificateRenewalWaitsForRuns(t *testing.T) {
	t.Run("due", func(t *testing.T) {
		f := newStorageFixture(t, runningBackup("nightly", "s3", kbov1.BackupInProgress))
		f.ready()
		f.events()
		cert, notAfter := f.certificate()
		f.now = notAfter.Add(-certificateRenewBefore + time.Hour)
		f.reconcile()
		if got, _ := f.certificate(); got != cert {
			t.Fatal("the certificate was renewed while a run uses the storage")
		}
		if c := f.upToDate(); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "1 run: Backup nightly") {
			t.Fatalf("GatewayUpToDate = %+v, want the renewal waiting for the run", c)
		}
		config := f.deployment().Spec.Template.Annotations[AnnotationConfigHash]

		if err := f.c.Delete(context.Background(), runningBackup("nightly", "s3", "")); err != nil {
			t.Fatal(err)
		}
		f.reconcile()
		if got, _ := f.certificate(); got == cert {
			t.Fatal("the certificate was not renewed after the run")
		}
		if f.deployment().Spec.Template.Annotations[AnnotationConfigHash] == config {
			t.Fatal("the gateway was not restarted with the new certificate")
		}
		if c := f.upToDate(); c.Status != metav1.ConditionTrue {
			t.Fatalf("GatewayUpToDate = %+v, want True", c)
		}
	})
	t.Run("about to end", func(t *testing.T) {
		f := newStorageFixture(t, runningBackup("nightly", "s3", kbov1.BackupInProgress))
		f.ready()
		f.events()
		cert, notAfter := f.certificate()
		f.now = notAfter.Add(-certificateKeepFor / 2)
		f.reconcile()
		if got, _ := f.certificate(); got == cert {
			t.Fatal("a certificate about to end was kept")
		}
		want := "Warning GatewayUpdateForced The gateway update rolls out although 1 run: Backup nightly uses the storage: the gateway's certificate had to be replaced"
		if got := f.events(); !slices.Contains(got, want) {
			t.Fatalf("events = %q, want %q", got, want)
		}
	})
}

func TestGatewayUpdateNamesAFewRuns(t *testing.T) {
	u := &gatewayUpdate{Runs: []string{"Backup a", "Backup b", "Backup c", "Backup d", "Backup e", "Job app/f", "Restore g"}}
	if got, want := u.runs(), "7 runs: Backup a, Backup b, Backup c, Backup d, Backup e and 2 more"; got != want {
		t.Fatalf("runs() = %q, want %q", got, want)
	}
	u.Runs = u.Runs[:2]
	if got, want := u.runs(), "2 runs: Backup a, Backup b"; got != want {
		t.Fatalf("runs() = %q, want %q", got, want)
	}
}
