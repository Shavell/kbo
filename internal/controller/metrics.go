package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// collectTimeout bounds the reads of one scrape.
const collectTimeout = 5 * time.Second

var (
	descStorageReady = prometheus.NewDesc("kbo_storage_ready",
		"1 when the BackupStorage answered its last probe, 0 otherwise.", []string{"storage", "type"}, nil)
	descStorageBackups = prometheus.NewDesc("kbo_storage_backups",
		"Number of restorable backups found in the BackupStorage at its last scan.", []string{"storage"}, nil)
	descBackups = prometheus.NewDesc("kbo_backups",
		"Number of Backup objects by storage and phase.", []string{"storage", "phase"}, nil)
	descLastSuccess = prometheus.NewDesc("kbo_backup_last_success_timestamp_seconds",
		"Completion time of the newest Completed backup, per storage and schedule (\"\" for backups made by hand).",
		[]string{"storage", "schedule"}, nil)
	descLastSize = prometheus.NewDesc("kbo_backup_last_success_size_bytes",
		"Stored size of the newest Completed backup, per storage and schedule.", []string{"storage", "schedule"}, nil)
	descLastDuration = prometheus.NewDesc("kbo_backup_last_success_duration_seconds",
		"Run time of the newest Completed backup, per storage and schedule.", []string{"storage", "schedule"}, nil)
	descScheduleFailed = prometheus.NewDesc("kbo_schedule_last_backup_failed",
		"1 when the newest finished backup of the schedule Failed or PartiallyFailed, 0 otherwise.", []string{"schedule"}, nil)
	descScheduleSuspended = prometheus.NewDesc("kbo_schedule_suspended",
		"1 when the BackupSchedule is suspended.", []string{"schedule"}, nil)
	descScheduleNext = prometheus.NewDesc("kbo_schedule_next_run_timestamp_seconds",
		"Time of the next run of the BackupSchedule.", []string{"schedule"}, nil)
	descRestores = prometheus.NewDesc("kbo_restores",
		"Number of Restore objects by phase.", []string{"phase"}, nil)
)

// MetricsCollector computes kbo's metrics from the objects at every
// scrape, so they are right after a restart of the operator too.
type MetricsCollector struct {
	Reader client.Reader
}

var _ prometheus.Collector = (*MetricsCollector)(nil)

// Describe sends the descriptions of every metric.
func (m *MetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descStorageReady, descStorageBackups, descBackups, descLastSuccess, descLastSize,
		descLastDuration, descScheduleFailed, descScheduleSuspended, descScheduleNext, descRestores} {
		ch <- d
	}
}

// Collect reads the objects and sends the metrics. A list that fails
// leaves its metrics out of this scrape.
func (m *MetricsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}

	var storages kbov1.BackupStorageList
	if m.Reader.List(ctx, &storages) == nil {
		for _, s := range storages.Items {
			gauge(descStorageReady, boolValue(s.Status.Phase == kbov1.BackupStorageReady), s.Name, string(s.Spec.Type()))
			gauge(descStorageBackups, float64(s.Status.Backups), s.Name)
		}
	}

	var backups kbov1.BackupList
	if m.Reader.List(ctx, &backups) == nil {
		type key struct{ storage, phase string }
		counts := map[key]int{}
		type series struct{ storage, schedule string }
		newest := map[series]*kbov1.Backup{}
		lastFinished := map[string]*kbov1.Backup{}
		for i := range backups.Items {
			b := &backups.Items[i]
			counts[key{b.Spec.StorageRef.Name, string(b.Status.Phase)}]++
			schedule := b.Labels[kbov1.LabelSchedule]
			if b.Status.Phase == kbov1.BackupCompleted && b.Status.CompletionTime != nil {
				k := series{b.Spec.StorageRef.Name, schedule}
				if cur := newest[k]; cur == nil || b.Status.CompletionTime.After(cur.Status.CompletionTime.Time) {
					newest[k] = b
				}
			}
			if schedule != "" && b.Status.Phase.Finished() && b.Status.CompletionTime != nil {
				if cur := lastFinished[schedule]; cur == nil || b.Status.CompletionTime.After(cur.Status.CompletionTime.Time) {
					lastFinished[schedule] = b
				}
			}
		}
		for k, n := range counts {
			gauge(descBackups, float64(n), k.storage, k.phase)
		}
		for k, b := range newest {
			gauge(descLastSuccess, float64(b.Status.CompletionTime.Unix()), k.storage, k.schedule)
			gauge(descLastSize, float64(b.Status.StoredBytes), k.storage, k.schedule)
			if b.Status.StartTime != nil {
				gauge(descLastDuration, b.Status.CompletionTime.Sub(b.Status.StartTime.Time).Seconds(), k.storage, k.schedule)
			}
		}
		for schedule, b := range lastFinished {
			gauge(descScheduleFailed, boolValue(b.Status.Phase != kbov1.BackupCompleted), schedule)
		}
	}

	var schedules kbov1.BackupScheduleList
	if m.Reader.List(ctx, &schedules) == nil {
		for _, s := range schedules.Items {
			gauge(descScheduleSuspended, boolValue(s.Spec.Suspend), s.Name)
			if s.Status.NextScheduleTime != nil {
				gauge(descScheduleNext, float64(s.Status.NextScheduleTime.Unix()), s.Name)
			}
		}
	}

	var restores kbov1.RestoreList
	if m.Reader.List(ctx, &restores) == nil {
		counts := map[string]int{}
		for _, r := range restores.Items {
			counts[string(r.Status.Phase)]++
		}
		for phase, n := range counts {
			gauge(descRestores, float64(n), phase)
		}
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
