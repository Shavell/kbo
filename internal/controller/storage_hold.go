package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// A gateway restarts whenever its pod template changes: with a new version
// of kbo, a changed spec of its storage or a changed Secret it reads. The
// restart breaks every transfer in flight, and no agent resumes one. So
// while runs use a storage, a new template waits: the Deployment keeps the
// template that runs until they finish, at the latest until a bound, the
// longest timeout of the runs (docs/design.md §6.1).

// AnnotationTemplateHash on a gateway's Deployment is a hash of the pod
// template the operator wrote into it, which is the one that runs. A
// Deployment of an earlier version has none: its template counts as changed.
const AnnotationTemplateHash = kbov1.GroupName + "/template-hash"

// holdRequeue is how often a storage whose gateway update waits looks at
// its runs again.
const holdRequeue = 10 * time.Second

// maxNamedRuns is how many runs the message of a waiting update names.
const maxNamedRuns = 5

// Reasons of the GatewayUpToDate condition of a BackupStorage, and of the
// Events of a gateway update that waits.
const (
	// ReasonUpToDate: the gateway runs the current pod template.
	ReasonUpToDate = "UpToDate"
	// ReasonWaitingForRuns: a new pod template waits for the runs that use
	// the storage. Also the reason of the Event when an update begins to wait.
	ReasonWaitingForRuns = "WaitingForRuns"
	// ReasonGatewayUpdated: the Event of an update that waited and rolls out.
	ReasonGatewayUpdated = "GatewayUpdated"
	// ReasonGatewayUpdateForced: the Warning Event of an update that rolls
	// out although runs use the storage.
	ReasonGatewayUpdateForced = "GatewayUpdateForced"
)

// gatewayUpdate is what ensure did with the pod template of a storage's
// gateway.
type gatewayUpdate struct {
	// Runs that use the storage while its gateway serves, as "Backup
	// <name>", "Restore <name>" or "Job <namespace>/<name>", sorted.
	Runs []string
	// Since is when a new template began to wait for the runs; Until is
	// when it rolls out at the latest.
	Since, Until time.Time
	// Held: a new template waits, the Deployment keeps the one that runs.
	Held bool
	// Forced: the new template rolls out although runs use the storage,
	// for the reason Why.
	Forced bool
	Why    string
}

// mayWait reports whether a new template may wait: runs use the storage
// and the wait has not reached its bound.
func (u *gatewayUpdate) mayWait(now time.Time) bool {
	return len(u.Runs) > 0 && now.Before(u.Until)
}

// runs names the runs: "1 run: Backup nightly", "7 runs: Backup a, …,
// Restore e and 2 more".
func (u *gatewayUpdate) runs() string {
	count := "1 run"
	if len(u.Runs) != 1 {
		count = fmt.Sprintf("%d runs", len(u.Runs))
	}
	names := strings.Join(u.Runs[:min(len(u.Runs), maxNamedRuns)], ", ")
	if more := len(u.Runs) - maxNamedRuns; more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	return count + ": " + names
}

// message says that an update waits, for what and until when at the latest.
func (u *gatewayUpdate) message() string {
	return fmt.Sprintf("A gateway update waits for %s. It rolls out when no run uses the storage any more, at the latest at %s",
		u.runs(), u.Until.UTC().Format(time.RFC3339))
}

// forcedMessage says that an update rolls out although runs use the storage.
func (u *gatewayUpdate) forcedMessage() string {
	return fmt.Sprintf("The gateway update rolls out although %s uses the storage: %s", u.runs(), u.Why)
}

// gatewayUse returns the runs that use a storage whose gateway serves, and
// when a new template that waits for them began to wait and rolls out at
// the latest. The first gateway, and one that does not serve (its pod is
// gone or not ready, its storage fails the probe), has nothing to protect:
// no runs then.
func (r *StorageReconciler) gatewayUse(ctx context.Context, storage *kbov1.BackupStorage, current *appsv1.Deployment) (*gatewayUpdate, error) {
	update := &gatewayUpdate{}
	if current == nil || !current.DeletionTimestamp.IsZero() || current.Status.AvailableReplicas < 1 {
		return update, nil
	}
	runs, longest, err := r.runsUsing(ctx, storage.Name)
	if err != nil || len(runs) == 0 {
		return update, err
	}
	update.Runs = runs
	update.Since = waitingSince(&storage.Status, r.Config.now())
	// Every run that used the storage when the wait began ends within its
	// timeout. A run that has not ended by then is stuck; the default
	// timeout is the least bound, for a Job whose run is gone.
	update.Until = update.Since.Add(max(kbov1.DefaultBackupTimeout, kbov1.DefaultRestoreTimeout, longest))
	return update, nil
}

// waitingSince returns when the update that waits began to wait: the last
// transition of GatewayUpToDate to False, which survives a restart of the
// operator; now for an update that begins to wait.
func waitingSince(status *kbov1.BackupStorageStatus, now time.Time) time.Time {
	c := meta.FindStatusCondition(status.Conditions, kbov1.ConditionGatewayUpToDate)
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == ReasonWaitingForRuns {
		return c.LastTransitionTime.Time
	}
	return now
}

// runsUsing returns the runs that use a storage, sorted, and the longest
// timeout among them: its Backups and Restores that have not finished (a
// Backup being deleted is not a run), and its agent Jobs that are active,
// also those of a run that has finished or is gone.
func (r *StorageReconciler) runsUsing(ctx context.Context, storage string) ([]string, time.Duration, error) {
	var backups kbov1.BackupList
	if err := r.List(ctx, &backups); err != nil {
		return nil, 0, err
	}
	runs := map[string]bool{}
	var longest time.Duration
	storageOf := make(map[string]string, len(backups.Items))
	for i := range backups.Items {
		b := &backups.Items[i]
		storageOf[b.Name] = b.Spec.StorageRef.Name
		if b.Spec.StorageRef.Name == storage && b.DeletionTimestamp.IsZero() &&
			!b.Status.Phase.Finished() && b.Status.Phase != kbov1.BackupDeleting {
			runs["Backup "+b.Name] = true
			longest = max(longest, b.Spec.TimeoutOrDefault())
		}
	}
	var restores kbov1.RestoreList
	if err := r.List(ctx, &restores); err != nil {
		return nil, 0, err
	}
	for i := range restores.Items {
		rs := &restores.Items[i]
		if storageOf[rs.Spec.BackupRef.Name] == storage && rs.DeletionTimestamp.IsZero() && !rs.Status.Phase.Finished() {
			runs["Restore "+rs.Name] = true
			longest = max(longest, rs.Spec.TimeoutOrDefault())
		}
	}
	// Jobs of every version carry the storage label (since v0.1).
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.MatchingLabels{kbov1.LabelManagedBy: kbov1.ManagedByValue, kbov1.LabelStorage: storage}); err != nil {
		return nil, 0, err
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if finished, _ := jobFinished(job); finished || !job.DeletionTimestamp.IsZero() {
			continue
		}
		if b := job.Labels[kbov1.LabelBackup]; b != "" && runs["Backup "+b] {
			continue
		}
		if rs := job.Labels[kbov1.LabelRestore]; rs != "" && runs["Restore "+rs] {
			continue
		}
		runs["Job "+job.Namespace+"/"+job.Name] = true
	}
	names := make([]string, 0, len(runs))
	for name := range runs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, longest, nil
}

// templateHash returns the hash of a Deployment's pod template.
func templateHash(template *corev1.PodTemplateSpec) string {
	data, _ := json.Marshal(template)
	return shortHash(32, string(data))
}

// holdTemplate decides whether desired, the gateway's Deployment as the
// current spec and version make it, replaces the pod template of current,
// the Deployment that runs. While runs use the storage and the wait has not
// reached its bound, desired keeps current's template; everything else of
// desired is applied, which restarts no pod. A certificate that had to be
// replaced rolls out at once: clients trust only the one in the Secret.
func holdTemplate(update *gatewayUpdate, current, desired *appsv1.Deployment, renewal certificateRenewal, now time.Time) {
	changed := current != nil &&
		(current.Annotations[AnnotationTemplateHash] != desired.Annotations[AnnotationTemplateHash] || renewal == certificateDeferred)
	switch {
	case !changed || len(update.Runs) == 0:
		update.Runs = nil
	case update.mayWait(now) && renewal != certificateReplaced:
		update.Held = true
		desired.Spec.Template = *current.Spec.Template.DeepCopy()
		if hash, ok := current.Annotations[AnnotationTemplateHash]; ok {
			desired.Annotations[AnnotationTemplateHash] = hash
		} else {
			delete(desired.Annotations, AnnotationTemplateHash)
		}
	case renewal == certificateReplaced:
		update.Forced, update.Why = true, "the gateway's certificate had to be replaced"
	default:
		update.Forced = true
		update.Why = fmt.Sprintf("it waited since %s for %s, the longest timeout of the runs (at least the default %s)",
			update.Since.UTC().Format(time.RFC3339), update.Until.Sub(update.Since), kbov1.DefaultBackupTimeout)
	}
}

// recordGatewayUpdate sets the GatewayUpToDate condition and records an
// Event when an update begins to wait, when one that waited rolls out, and
// a Warning when one rolls out although runs use the storage.
func (r *StorageReconciler) recordGatewayUpdate(storage *kbov1.BackupStorage, before *kbov1.BackupStorageStatus, update *gatewayUpdate, now metav1.Time) {
	previous := meta.FindStatusCondition(before.Conditions, kbov1.ConditionGatewayUpToDate)
	waited := previous != nil && previous.Status == metav1.ConditionFalse
	condition := metav1.Condition{
		Type: kbov1.ConditionGatewayUpToDate, ObservedGeneration: storage.Generation, LastTransitionTime: now,
		Status: metav1.ConditionTrue, Reason: ReasonUpToDate,
		Message: "The gateway runs with the current settings of the storage and the operator's version",
	}
	switch {
	case update.Held:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, ReasonWaitingForRuns, update.message()
		if !waited {
			r.Recorder.Eventf(storage, nil, corev1.EventTypeNormal, ReasonWaitingForRuns, "UpdateGateway", "%s", condition.Message)
		}
	case update.Forced:
		r.Recorder.Eventf(storage, nil, corev1.EventTypeWarning, ReasonGatewayUpdateForced, "UpdateGateway", "%s", update.forcedMessage())
	case waited:
		r.Recorder.Eventf(storage, nil, corev1.EventTypeNormal, ReasonGatewayUpdated, "UpdateGateway",
			"The gateway update that waited for runs since %s rolls out", previous.LastTransitionTime.UTC().Format(time.RFC3339))
	}
	meta.SetStatusCondition(&storage.Status.Conditions, condition)
}
