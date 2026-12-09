package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Shavell/kbo/internal/agent"
)

// podStartGrace is how long a Job may have no pod before the operator
// looks for the reason in the Job's events.
const podStartGrace = 20 * time.Second

// jobOutcome is what became of an agent's Job.
type jobOutcome struct {
	// Done says the Job reached its end, with Result, or with Failure.
	Done    bool
	Result  agent.Result
	Failure string
	// Waiting explains why a Job that is not done makes no progress, when
	// the cluster says why (unschedulable, image pull, a failed mount).
	Waiting string
	// Node the agent's pod ran on.
	Node string
	// EarlierFailure is why an earlier attempt of a Job that succeeded
	// failed, when one did: the retry may have found its work half done.
	EarlierFailure string
}

// readJob looks at a Job and its pods. Pods are read from the API server,
// not from the cache: the operator does not cache pods.
func readJob(ctx context.Context, reader client.Reader, job *batchv1.Job, now time.Time) (jobOutcome, error) {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return jobOutcome{}, fmt.Errorf("list pods of job %s/%s: %w", job.Namespace, job.Name, err)
	}
	// Whoever may create pods in the namespace can give a pod the Job's
	// name label and any termination message: only the pods the Job
	// controls speak for it.
	pods.Items = slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool { return !ownedBy(&p, job.UID) })
	// Newest first: the last attempt speaks for the Job.
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	out := jobOutcome{}
	if len(pods.Items) > 0 {
		out.Node = pods.Items[0].Spec.NodeName
	}

	finished, succeeded := jobFinished(job)
	switch {
	case finished && succeeded:
		out.Done = true
		for i := range pods.Items {
			if pods.Items[i].Status.Phase != corev1.PodSucceeded {
				continue
			}
			result, err := agent.ParseResult(terminationMessage(&pods.Items[i]))
			if err != nil {
				out.Failure = "the agent finished without reporting a result"
				return out, nil //nolint:nilerr // a missing result is the Job's outcome, not an error of the reconcile
			}
			out.Result, out.Node = result, pods.Items[i].Spec.NodeName
			if !result.OK {
				out.Failure = result.Message
			}
			for j := range pods.Items {
				if pods.Items[j].Status.Phase == corev1.PodFailed {
					out.EarlierFailure = failureOf(job, pods.Items[j:j+1])
					break
				}
			}
			return out, nil
		}
		out.Failure = "the agent's pod is gone and its result with it"
	case finished:
		out.Done = true
		out.Failure = failureOf(job, pods.Items)
	case len(pods.Items) == 0:
		if now.Sub(job.CreationTimestamp.Time) > podStartGrace {
			// No pod after a while: admission refused it (Pod Security,
			// a quota). The Job would retry until its deadline; the events
			// say why right away.
			reason, err := podCreationFailure(ctx, reader, job)
			if err != nil {
				return out, err
			}
			if reason != "" {
				out.Done, out.Failure = true, reason
			}
		}
	default:
		if waiting := waitingReason(&pods.Items[0]); waiting != "" {
			out.Waiting = "the agent's pod waits: " + waiting
		}
	}
	return out, nil
}

// terminationMessage returns the termination message of the agent container.
func terminationMessage(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == agentContainer && cs.State.Terminated != nil {
			return cs.State.Terminated.Message
		}
	}
	return ""
}

// failureOf explains a failed Job: with the agent's own message when its
// last pod reported one, else with what the cluster says about the pod.
func failureOf(job *batchv1.Job, pods []corev1.Pod) string {
	for i := range pods {
		pod := &pods[i]
		if result, err := agent.ParseResult(terminationMessage(pod)); err == nil && !result.OK && result.Message != "" {
			return result.Message
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if t := cs.State.Terminated; cs.Name == agentContainer && t != nil && t.ExitCode != 0 {
				reason := t.Reason
				if reason == "" || reason == "Error" {
					reason = fmt.Sprintf("exit status %d", t.ExitCode)
				}
				return "the agent's pod failed: " + reason
			}
		}
		if pod.Status.Reason != "" {
			return strings.TrimSpace("the agent's pod failed: " + pod.Status.Reason + " " + pod.Status.Message)
		}
		if waiting := waitingReason(pod); waiting != "" {
			return "the agent's pod did not start: " + waiting
		}
	}
	if reason := jobFailure(job); reason != "" {
		return reason
	}
	return "the agent's Job failed"
}

// waitingReason says why a pod is not running yet, when its status knows:
// a container that cannot start (image pull, a refused configuration) or a
// pod that cannot be scheduled.
func waitingReason(pod *corev1.Pod) string {
	if pod.Status.Phase != corev1.PodPending {
		return ""
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			return strings.TrimSpace(w.Reason + ": " + w.Message)
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			return "cannot be scheduled: " + c.Message
		}
	}
	return ""
}

// podWarning returns the message of the newest warning event about a pod,
// which is where a failed volume mount shows up, or "" when there is none.
func podWarning(ctx context.Context, reader client.Reader, pod *corev1.Pod) (string, error) {
	var events corev1.EventList
	if err := reader.List(ctx, &events, client.InNamespace(pod.Namespace)); err != nil {
		return "", fmt.Errorf("list events of pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	var newest *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if e.InvolvedObject.UID != pod.UID || e.Type != corev1.EventTypeWarning {
			continue
		}
		if newest == nil || eventTime(e).After(eventTime(newest)) {
			newest = e
		}
	}
	if newest == nil {
		return "", nil
	}
	return strings.TrimSpace(newest.Reason + ": " + newest.Message), nil
}

// podCreationFailure returns the message of the newest warning event about
// a Job that could not create its pod, or "" when there is none.
func podCreationFailure(ctx context.Context, reader client.Reader, job *batchv1.Job) (string, error) {
	var events corev1.EventList
	if err := reader.List(ctx, &events, client.InNamespace(job.Namespace)); err != nil {
		return "", fmt.Errorf("list events of job %s/%s: %w", job.Namespace, job.Name, err)
	}
	var newest *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if e.InvolvedObject.UID != job.UID || e.Type != corev1.EventTypeWarning || e.Reason != "FailedCreate" {
			continue
		}
		if newest == nil || eventTime(e).After(eventTime(newest)) {
			newest = e
		}
	}
	if newest == nil {
		return "", nil
	}
	return "the agent's pod was refused: " + newest.Message, nil
}

func eventTime(e *corev1.Event) time.Time {
	if !e.LastTimestamp.IsZero() {
		return e.LastTimestamp.Time
	}
	if !e.EventTime.IsZero() {
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}
