package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/retention"
)

// Reasons of the Ready condition of a BackupSchedule.
const (
	ReasonScheduled       = "Scheduled"
	ReasonSuspended       = "Suspended"
	ReasonInvalidSchedule = "InvalidSchedule"
)

// scheduleTimestamp is the suffix of the names of a schedule's Backups:
// the scheduled time in UTC.
const scheduleTimestamp = "20060102150405"

// ScheduleReconciler reconciles BackupSchedule objects: it creates a Backup
// at every scheduled time and deletes the Backups the retention no longer
// keeps (docs/design.md §6.3).
type ScheduleReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Config   *Config
}

// Reconcile brings one BackupSchedule up to date.
func (r *ScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var schedule kbov1.BackupSchedule
	if err := r.Get(ctx, req.NamespacedName, &schedule); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !schedule.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := schedule.Status.DeepCopy()
	result, runErr := r.run(ctx, &schedule)
	if !equality.Semantic.DeepEqual(before, &schedule.Status) {
		if err := r.Status().Update(ctx, &schedule); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, fmt.Errorf("update status: %w", err)
		}
	}
	return result, runErr
}

func (r *ScheduleReconciler) run(ctx context.Context, schedule *kbov1.BackupSchedule) (ctrl.Result, error) {
	status := &schedule.Status
	now := r.Config.now()
	status.ObservedGeneration = schedule.Generation
	ready := metav1.Condition{Type: kbov1.ConditionReady, ObservedGeneration: schedule.Generation, LastTransitionTime: metav1.NewTime(now)}

	plan, location, err := parseSchedule(schedule.Spec.Schedule, schedule.Spec.TimeZone)
	if err != nil {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, ReasonInvalidSchedule, err.Error()
		meta.SetStatusCondition(&status.Conditions, ready)
		status.NextScheduleTime = nil
		return ctrl.Result{}, nil //nolint:nilerr // reported in the Ready condition; retrying cannot fix the spec
	}

	backups, err := r.backupsOf(ctx, schedule.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.prune(ctx, schedule, backups, location); err != nil {
		return ctrl.Result{}, err
	}
	r.observe(status, backups)

	if schedule.Spec.Suspend {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, ReasonSuspended, "The schedule is suspended"
		meta.SetStatusCondition(&status.Conditions, ready)
		status.NextScheduleTime = nil
		return ctrl.Result{}, nil
	}

	earliest := schedule.CreationTimestamp.Time
	if status.LastScheduleTime != nil {
		earliest = status.LastScheduleTime.Time
	}
	if due, ok := mostRecentRun(plan, earliest.In(location), now.In(location)); ok {
		if err := r.runAt(ctx, schedule, due, now); err != nil {
			return ctrl.Result{}, err
		}
		dueTime := metav1.NewTime(due)
		status.LastScheduleTime = &dueTime
	}
	next := metav1.NewTime(plan.Next(now.In(location)))
	status.NextScheduleTime = &next
	ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, ReasonScheduled, "The next backup is scheduled"
	meta.SetStatusCondition(&status.Conditions, ready)
	return ctrl.Result{RequeueAfter: next.Sub(now) + time.Second}, nil
}

// runAt starts the run of the scheduled time due, or records why it does not.
func (r *ScheduleReconciler) runAt(ctx context.Context, schedule *kbov1.BackupSchedule, due, now time.Time) error {
	status := &schedule.Status
	name := schedule.Name + "-" + due.UTC().Format(scheduleTimestamp)
	if status.LastBackup == name || slices.Contains(status.Active, name) {
		// Created by an earlier turn whose status update is not visible yet.
		return nil
	}
	if deadline := schedule.Spec.StartingDeadlineSeconds; deadline != nil && now.Sub(due) > time.Duration(*deadline)*time.Second {
		r.Recorder.Eventf(schedule, nil, corev1.EventTypeWarning, "MissedRun", "Schedule",
			"The run of %s was missed by more than %d seconds", due.UTC().Format(time.RFC3339), *deadline)
		return nil
	}
	if schedule.Spec.ConcurrencyOrDefault() == kbov1.ConcurrencyForbid && len(status.Active) > 0 {
		r.Recorder.Eventf(schedule, nil, corev1.EventTypeWarning, "SkippedRun", "Schedule",
			"The run of %s was skipped: backup %s is still in progress", due.UTC().Format(time.RFC3339), status.Active[0])
		return nil
	}
	labels := map[string]string{}
	maps.Copy(labels, schedule.Spec.Template.Labels)
	labels[kbov1.LabelSchedule] = schedule.Name
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: schedule.Spec.Template.Annotations,
		},
		Spec: schedule.Spec.Template.Spec,
	}
	// The chains of incremental copies are the schedule's to bound.
	backup.Spec.Volumes.Incremental.FullEvery = new(int32(schedule.Spec.FullEveryOrDefault()))
	if err := r.Create(ctx, backup); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil // created by an earlier turn whose status update was lost
		}
		return fmt.Errorf("create backup %s: %w", backup.Name, err)
	}
	status.LastBackup, status.LastBackupPhase = backup.Name, ""
	status.Active = append(status.Active, backup.Name)
	status.Backups++
	r.Recorder.Eventf(schedule, backup, corev1.EventTypeNormal, "Created", "Schedule", "Created backup %s", backup.Name)
	return nil
}

// backupsOf lists the Backups of a schedule, newest first.
func (r *ScheduleReconciler) backupsOf(ctx context.Context, schedule string) ([]kbov1.Backup, error) {
	var list kbov1.BackupList
	if err := r.List(ctx, &list, client.MatchingLabels{kbov1.LabelSchedule: schedule}); err != nil {
		return nil, err
	}
	slices.SortFunc(list.Items, func(a, b kbov1.Backup) int {
		if c := backupTime(&b).Compare(backupTime(&a)); c != 0 {
			return c
		}
		return strings.Compare(b.Name, a.Name)
	})
	return list.Items, nil
}

// observe fills the status from the schedule's Backups (newest first).
func (r *ScheduleReconciler) observe(status *kbov1.BackupScheduleStatus, backups []kbov1.Backup) {
	status.Backups = int32(len(backups))
	status.Active = nil
	status.LastBackup, status.LastBackupPhase = "", ""
	for i := range backups {
		b := &backups[i]
		if i == 0 {
			status.LastBackup, status.LastBackupPhase = b.Name, b.Status.Phase
		}
		if !b.Status.Phase.Finished() && b.DeletionTimestamp.IsZero() {
			status.Active = append(status.Active, b.Name)
		}
		if b.Status.Phase == kbov1.BackupCompleted && b.Status.CompletionTime != nil &&
			(status.LastSuccessfulTime == nil || b.Status.CompletionTime.After(status.LastSuccessfulTime.Time)) {
			status.LastSuccessfulTime = b.Status.CompletionTime
		}
	}
	slices.Sort(status.Active)
}

// prune deletes the Backups the schedule's retention does not keep.
func (r *ScheduleReconciler) prune(ctx context.Context, schedule *kbov1.BackupSchedule, backups []kbov1.Backup, location *time.Location) error {
	policy := schedule.Spec.Retention
	entries := make([]retention.Backup, 0, len(backups))
	for i := range backups {
		b := &backups[i]
		state := retention.Active
		switch {
		case !b.DeletionTimestamp.IsZero():
		case b.Status.Phase == kbov1.BackupCompleted:
			state = retention.Succeeded
		case b.Status.Phase.Finished():
			state = retention.Unsuccessful
		}
		entries = append(entries, retention.Backup{Name: b.Name, Time: backupTime(b), State: state, Parents: parentsOf(b)})
	}
	deref := func(p *int32) int {
		if p == nil {
			return 0
		}
		return int(*p)
	}
	doomed := retention.Prune(entries, retention.Policy{
		KeepLast: deref(policy.KeepLast), KeepDaily: deref(policy.KeepDaily),
		KeepWeekly: deref(policy.KeepWeekly), KeepMonthly: deref(policy.KeepMonthly),
		KeepFailed: policy.KeepFailedOrDefault(),
	}, location)
	for _, name := range doomed {
		backup := &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := r.Delete(ctx, backup); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete backup %s: %w", name, err)
		}
		r.Recorder.Eventf(schedule, nil, corev1.EventTypeNormal, "Pruned", "Retention", "Deleted backup %s: no retention rule keeps it, and no kept backup depends on it", name)
	}
	return nil
}

// backupTime is the time that orders the Backups of a schedule.
func backupTime(b *kbov1.Backup) time.Time {
	if b.Status.StartTime != nil {
		return b.Status.StartTime.Time
	}
	return b.CreationTimestamp.Time
}

// parseSchedule parses a cron expression (five fields or a descriptor) and
// a time zone name; an empty name means UTC.
func parseSchedule(expression, timeZone string) (cron.Schedule, *time.Location, error) {
	location := time.UTC
	if timeZone != "" {
		loc, err := time.LoadLocation(timeZone)
		if err != nil {
			return nil, nil, fmt.Errorf("time zone %q: %w", timeZone, err)
		}
		location = loc
	}
	plan, err := cron.ParseStandard(expression)
	if err != nil {
		return nil, nil, fmt.Errorf("schedule %q: %w", expression, err)
	}
	return plan, location, nil
}

// mostRecentRun returns the latest scheduled time after earliest that is
// not after now. Times before it that were missed are not run.
func mostRecentRun(plan cron.Schedule, earliest, now time.Time) (time.Time, bool) {
	first := plan.Next(earliest)
	if first.IsZero() || first.After(now) {
		return time.Time{}, false
	}
	// After a long pause there can be very many missed times; start close
	// to now instead of walking through all of them.
	if second := plan.Next(first); !second.IsZero() && !second.After(now) {
		if period := second.Sub(first); now.Sub(first) > 100*period {
			if jumped := plan.Next(now.Add(-100 * period)); !jumped.IsZero() && !jumped.After(now) {
				first = jumped
			}
		}
	}
	latest := first
	for range 100000 {
		next := plan.Next(latest)
		if next.IsZero() || next.After(now) {
			break
		}
		latest = next
	}
	return latest, true
}

// SetupWithManager registers the reconciler.
func (r *ScheduleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("backupschedule").
		For(&kbov1.BackupSchedule{}).
		Watches(&kbov1.Backup{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			name := obj.GetLabels()[kbov1.LabelSchedule]
			if name == "" {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
		})).
		Complete(r)
}
