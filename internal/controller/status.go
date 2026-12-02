package controller

import (
	"fmt"
	"unicode/utf8"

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

// humanSize formats a byte count with binary units, for the Size column.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// clip cuts a message to what a status holds, on a character boundary.
func clip(message string) string {
	if len(message) <= maxStatusMessage {
		return message
	}
	cut := maxStatusMessage - len("…")
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + "…"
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
