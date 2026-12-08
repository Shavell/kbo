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
