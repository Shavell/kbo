package controller

import (
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// maxStatusMessage bounds a message stored in a status.
const maxStatusMessage = 1024

// Reasons of the Complete and Failed conditions of a Backup or Restore.
const (
	ReasonCompleted       = "Completed"
	ReasonPartiallyFailed = "PartiallyFailed"
	ReasonFailed          = "Failed"
	ReasonInProgress      = "InProgress"
	ReasonPending         = "Pending"
)

// statusBudget is the size the status of a Backup may have when it is
// stored. etcd stores objects of at most 1.5 MiB (by default); the rest is
// for metadata, spec and managed fields.
const statusBudget = 1280 << 10

// shortStatusMessage bounds the messages of volumes and hooks of a status
// that would exceed statusBudget with their full messages.
const shortStatusMessage = 128

// clip cuts a message to what a status holds, on a character boundary.
func clip(message string) string { return clipTo(message, maxStatusMessage) }

// statusSize is the size of a Backup status as JSON.
func statusSize(status *kbov1.BackupStatus) int {
	data, err := json.Marshal(status)
	if err != nil {
		return 0
	}
	return len(data)
}

// fitStatus shortens the messages of the volumes and hooks of a status
// that exceeds statusBudget, so that the API server still stores it. Every
// item stays: a restore reads its volumes from the status. A run whose
// items alone exceed the budget is refused when it is planned
// (planFits).
func fitStatus(status *kbov1.BackupStatus) {
	v := status.Volumes
	if v == nil || statusSize(status) <= statusBudget {
		return
	}
	for i := range v.Items {
		v.Items[i].Message = clipTo(v.Items[i].Message, shortStatusMessage)
	}
	for i := range v.Hooks {
		for _, h := range []*kbov1.HookStatus{v.Hooks[i].PreBackup, v.Hooks[i].PostBackup} {
			if h != nil {
				h.Message = clipTo(h.Message, shortStatusMessage)
			}
		}
	}
}

// planFits reports whether the planned status of a run leaves room for
// what its volumes and hooks may still get: a short message and the
// counters per volume that is still to be copied (one skipped or failed
// when the run was planned keeps its size), two short messages and times
// per pod with hooks.
func planFits(status *kbov1.BackupStatus) bool {
	v := status.Volumes
	if v == nil {
		return true
	}
	room := len(v.Hooks) * 2 * (shortStatusMessage + 128)
	for i := range v.Items {
		if !v.Items[i].Phase.Finished() {
			room += 2 * shortStatusMessage
		}
	}
	return statusSize(status)+room <= statusBudget
}

// runConditions returns the Complete and Failed conditions of a run (a
// Backup or a Restore) for its outcome: completed, partiallyFailed, failed
// or, when none of them, still in progress.
func runConditions(generation int64, now metav1.Time, completed, partiallyFailed, failed bool, message string) []metav1.Condition {
	complete := metav1.Condition{Type: kbov1.ConditionComplete, Status: metav1.ConditionFalse, Reason: ReasonInProgress,
		ObservedGeneration: generation, LastTransitionTime: now}
	failure := metav1.Condition{Type: kbov1.ConditionFailed, Status: metav1.ConditionFalse, Reason: ReasonInProgress,
		ObservedGeneration: generation, LastTransitionTime: now}
	switch {
	case completed:
		complete.Status, complete.Reason, complete.Message = metav1.ConditionTrue, ReasonCompleted, "Every part succeeded"
		failure.Reason = ReasonCompleted
	case partiallyFailed:
		complete.Reason = ReasonPartiallyFailed
		failure.Status, failure.Reason, failure.Message = metav1.ConditionTrue, ReasonPartiallyFailed, message
	case failed:
		complete.Reason = ReasonFailed
		failure.Status, failure.Reason, failure.Message = metav1.ConditionTrue, ReasonFailed, message
	}
	return []metav1.Condition{complete, failure}
}

// summarize joins the phases of the parts of a run into the run's outcome.
// A part that completed (or completed partly) left something usable; a part
// that failed (or failed partly) is a failure of the run. Skipped parts
// count for neither.
func summarize(parts ...kbov1.ComponentPhase) (completed, partiallyFailed, failed bool) {
	usable, broken := false, false
	for _, p := range parts {
		switch p {
		case kbov1.ComponentCompleted:
			usable = true
		case kbov1.ComponentPartiallyFailed:
			usable, broken = true, true
		case kbov1.ComponentFailed:
			broken = true
		}
	}
	switch {
	case !broken:
		return true, false, false
	case usable:
		return false, true, false
	}
	return false, false, true
}

// firstNonEmpty returns the first argument that is not empty.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
