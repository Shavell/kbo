package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func TestMetricsCollector(t *testing.T) {
	at := func(h int) *metav1.Time { v := metav1.NewTime(time.Date(2026, 12, 1, h, 0, 0, 0, time.UTC)); return &v }
	b := func(name, schedule string, phase kbov1.BackupPhase, start, end int, size int64) client.Object {
		labels := map[string]string{}
		if schedule != "" {
			labels[kbov1.LabelSchedule] = schedule
		}
		o := &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec:   kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: "s3"}},
			Status: kbov1.BackupStatus{Phase: phase, StoredBytes: size}}
		if end > 0 {
			o.Status.StartTime, o.Status.CompletionTime = at(start), at(end)
		}
		return o
	}
	objects := []client.Object{
		&kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"},
			Spec:   kbov1.BackupStorageSpec{S3: &kbov1.S3StorageSpec{Bucket: "kbo"}},
			Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady, Backups: 2}},
		&kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "nfs"},
			Spec:   kbov1.BackupStorageSpec{NFS: &kbov1.NFSStorageSpec{Server: "nfs", Path: "/x"}},
			Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageUnavailable}},
		b("n1", "nightly", kbov1.BackupCompleted, 1, 2, 100),
		b("n2", "nightly", kbov1.BackupCompleted, 3, 5, 300),
		b("n3", "nightly", kbov1.BackupFailed, 6, 7, 0),
		b("manual", "", kbov1.BackupCompleted, 8, 9, 50),
		b("running", "", kbov1.BackupInProgress, 0, 0, 0),
		&kbov1.BackupSchedule{ObjectMeta: metav1.ObjectMeta{Name: "nightly"},
			Spec:   kbov1.BackupScheduleSpec{Schedule: "@daily", Suspend: true},
			Status: kbov1.BackupScheduleStatus{NextScheduleTime: at(23)}},
		&kbov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Status: kbov1.RestoreStatus{Phase: kbov1.RestoreCompleted}},
	}
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	want := `
# HELP kbo_backup_last_success_size_bytes Stored size of the newest Completed backup, per storage and schedule.
# TYPE kbo_backup_last_success_size_bytes gauge
kbo_backup_last_success_size_bytes{schedule="",storage="s3"} 50
kbo_backup_last_success_size_bytes{schedule="nightly",storage="s3"} 300
# HELP kbo_backup_last_success_duration_seconds Run time of the newest Completed backup, per storage and schedule.
# TYPE kbo_backup_last_success_duration_seconds gauge
kbo_backup_last_success_duration_seconds{schedule="",storage="s3"} 3600
kbo_backup_last_success_duration_seconds{schedule="nightly",storage="s3"} 7200
# HELP kbo_schedule_last_backup_failed 1 when the newest finished backup of the schedule Failed or PartiallyFailed, 0 otherwise.
# TYPE kbo_schedule_last_backup_failed gauge
kbo_schedule_last_backup_failed{schedule="nightly"} 1
# HELP kbo_storage_ready 1 when the BackupStorage answered its last probe, 0 otherwise.
# TYPE kbo_storage_ready gauge
kbo_storage_ready{storage="nfs",type="NFS"} 0
kbo_storage_ready{storage="s3",type="S3"} 1
# HELP kbo_schedule_suspended 1 when the BackupSchedule is suspended.
# TYPE kbo_schedule_suspended gauge
kbo_schedule_suspended{schedule="nightly"} 1
# HELP kbo_backups Number of Backup objects by storage and phase.
# TYPE kbo_backups gauge
kbo_backups{phase="Completed",storage="s3"} 3
kbo_backups{phase="Failed",storage="s3"} 1
kbo_backups{phase="InProgress",storage="s3"} 1
# HELP kbo_restores Number of Restore objects by phase.
# TYPE kbo_restores gauge
kbo_restores{phase="Completed"} 1
`
	err := testutil.CollectAndCompare(&MetricsCollector{Reader: c}, strings.NewReader(want),
		"kbo_backup_last_success_size_bytes", "kbo_backup_last_success_duration_seconds", "kbo_schedule_last_backup_failed",
		"kbo_storage_ready", "kbo_schedule_suspended", "kbo_backups", "kbo_restores")
	if err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(&MetricsCollector{Reader: c}, "kbo_backup_last_success_timestamp_seconds"); n != 2 {
		t.Fatalf("last success series = %d, want 2", n)
	}
}

// The alerts compare the age of a schedule's newest backup with the
// schedule's own interval, and notice a manager that serves no metrics.
func TestMetricsOfScheduleIntervalsAndTheManager(t *testing.T) {
	schedule := func(name, cron, zone string) client.Object {
		return &kbov1.BackupSchedule{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: kbov1.BackupScheduleSpec{Schedule: cron, TimeZone: zone}}
	}
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		schedule("nightly", "0 2 * * *", "Europe/Istanbul"),
		schedule("weekly", "@weekly", ""),
		schedule("workdays", "*/10 * * * 1-5", ""),
		schedule("often", "@every 5m", ""),
		schedule("broken", "every day", ""),
	).Build()

	want := `
# HELP kbo_schedule_interval_seconds Longest time between two runs of the BackupSchedule, from its schedule; no series while the schedule or its time zone is invalid.
# TYPE kbo_schedule_interval_seconds gauge
kbo_schedule_interval_seconds{schedule="nightly"} 86400
kbo_schedule_interval_seconds{schedule="often"} 300
kbo_schedule_interval_seconds{schedule="weekly"} 604800
kbo_schedule_interval_seconds{schedule="workdays"} 173400
# HELP kbo_build_info 1, with the version of the manager that serves kbo's metrics (the replica that leads).
# TYPE kbo_build_info gauge
kbo_build_info{version="dev"} 1
`
	if err := testutil.CollectAndCompare(&MetricsCollector{Reader: c}, strings.NewReader(want),
		"kbo_schedule_interval_seconds", "kbo_build_info"); err != nil {
		t.Fatal(err)
	}

	// Without any object the manager still says that it is there.
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	if n := testutil.CollectAndCount(&MetricsCollector{Reader: empty}, "kbo_build_info"); n != 1 {
		t.Fatalf("kbo_build_info series = %d, want 1", n)
	}
}

// The storages of the new destinations have series of their own type, so
// that KboStorageUnavailable names them as it names the others.
func TestMetricsOfTheNewDestinations(t *testing.T) {
	ref := kbov1.SecretReference{Name: "credentials"}
	storage := func(name string, spec kbov1.BackupStorageSpec, phase kbov1.BackupStoragePhase) client.Object {
		return &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec, Status: kbov1.BackupStorageStatus{Phase: phase}}
	}
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		storage("azure", kbov1.BackupStorageSpec{Azure: &kbov1.AzureStorageSpec{Account: "kbobackups", Container: "backups", CredentialsSecretRef: ref}},
			kbov1.BackupStorageReady),
		storage("gcs", kbov1.BackupStorageSpec{GCS: &kbov1.GCSStorageSpec{Bucket: "kbo", CredentialsSecretRef: ref}},
			kbov1.BackupStorageUnavailable),
		storage("sftp", kbov1.BackupStorageSpec{SFTP: &kbov1.SFTPStorageSpec{Host: "files", Path: "/upload", Username: "kbo",
			CredentialsSecretRef: ref, KnownHosts: "ssh-ed25519 AAAA"}}, kbov1.BackupStorageReady),
	).Build()

	want := `
# HELP kbo_storage_ready 1 when the BackupStorage answered its last probe, 0 otherwise.
# TYPE kbo_storage_ready gauge
kbo_storage_ready{storage="azure",type="Azure"} 1
kbo_storage_ready{storage="gcs",type="GCS"} 0
kbo_storage_ready{storage="sftp",type="SFTP"} 1
`
	if err := testutil.CollectAndCompare(&MetricsCollector{Reader: c}, strings.NewReader(want), "kbo_storage_ready"); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleInterval(t *testing.T) {
	for _, tc := range []struct {
		cron, zone string
		want       time.Duration
	}{
		{"0 2 * * *", "", 24 * time.Hour},
		{"0 2 * * 0", "", 7 * 24 * time.Hour},
		// Weekdays only: the longest gap is the weekend.
		{"0 2 * * 1-5", "", 3 * 24 * time.Hour},
		{"* * * * 1-5", "", 48*time.Hour + time.Minute},
		{"0 3 1 * *", "", 31 * 24 * time.Hour},
		{"@every 90m", "", 90 * time.Minute},
		// A daily run at 02:30 in a zone with summer time: the run that
		// does not exist on the day the clocks go forward does not count.
		{"30 2 * * *", "Europe/Berlin", 24 * time.Hour},
	} {
		plan, _, err := parseSchedule(tc.cron, tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := scheduleInterval(plan); got != tc.want {
			t.Errorf("%s in %q: interval %v, want %v", tc.cron, tc.zone, got, tc.want)
		}
	}
}
