package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Hooks: commands that workload pods declare in annotations and the
// operator runs in them around the copy of their claims (docs/design.md
// §5.4, §6.2).

const (
	// DefaultHookTimeout bounds a hook command without a hook-timeout annotation.
	DefaultHookTimeout = 5 * time.Minute
	// maxHookTimeout is the longest hook-timeout accepted.
	maxHookTimeout = 24 * time.Hour
	// hookOutputTail is how much of the end of a hook's output is kept.
	hookOutputTail = 4096
	// maxHookMessage bounds the message of one hook in the status.
	maxHookMessage = 2048
)

// The two hooks of a pod.
const (
	stagePre  = "pre-backup"
	stagePost = "post-backup"
)

// hookShell runs a hook's command.
var hookShell = []string{"/bin/sh", "-c"}

// podHooks is what the annotations of a pod declare.
type podHooks struct {
	Pre, Post string
	Container string
	Timeout   time.Duration
	OnError   kbov1.HookOnError
}

// parsePodHooks reads the hook annotations of a pod. declared is false
// when the pod has no hook. An invalid annotation is an error; the
// returned hooks then still name the commands and the on-error policy as
// far as they could be read (Fail when that annotation is the invalid one).
func parsePodHooks(pod *corev1.Pod) (hooks podHooks, declared bool, err error) {
	a := pod.Annotations
	hooks = podHooks{
		Pre:     strings.TrimSpace(a[kbov1.AnnotationPreBackup]),
		Post:    strings.TrimSpace(a[kbov1.AnnotationPostBackup]),
		Timeout: DefaultHookTimeout,
		OnError: kbov1.HookOnErrorFail,
	}
	if hooks.Pre == "" && hooks.Post == "" {
		return hooks, false, nil
	}
	var problems []string
	switch v := strings.TrimSpace(a[kbov1.AnnotationHookOnError]); {
	case v == "", strings.EqualFold(v, string(kbov1.HookOnErrorFail)):
	case strings.EqualFold(v, string(kbov1.HookOnErrorContinue)):
		hooks.OnError = kbov1.HookOnErrorContinue
	default:
		problems = append(problems, fmt.Sprintf("%s must be Fail or Continue, not %q", kbov1.AnnotationHookOnError, clipTo(v, 64)))
	}
	if v := strings.TrimSpace(a[kbov1.AnnotationHookTimeout]); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s is not a duration such as 30s or 5m: %q", kbov1.AnnotationHookTimeout, clipTo(v, 64)))
		case d < time.Second || d > maxHookTimeout:
			problems = append(problems, fmt.Sprintf("%s must be between 1s and %s, not %s", kbov1.AnnotationHookTimeout, maxHookTimeout, d))
		default:
			hooks.Timeout = d
		}
	}
	hooks.Container = strings.TrimSpace(a[kbov1.AnnotationHookContainer])
	switch {
	case hooks.Container == "" && len(pod.Spec.Containers) > 0:
		hooks.Container = pod.Spec.Containers[0].Name
	case hooks.Container == "":
		problems = append(problems, "the pod has no container")
	case !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == hooks.Container }):
		problems = append(problems, fmt.Sprintf("%s names no container of the pod: %q", kbov1.AnnotationHookContainer, clipTo(hooks.Container, 64)))
		hooks.Container = ""
	}
	if len(problems) > 0 {
		return hooks, true, errors.New(strings.Join(problems, "; "))
	}
	return hooks, true, nil
}

// clipTo cuts s to at most n bytes for a message, the "…" that marks the
// cut included, on a character boundary.
func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n = max(n-len("…"), 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// planHooks lists the running pods that use the claims of the pending
// items and declare hooks, with every hook Pending, or Failed when its
// annotations are invalid.
func (r *BackupReconciler) planHooks(ctx context.Context, items []kbov1.VolumeBackupStatus) ([]kbov1.PodHooksStatus, error) {
	claims := map[string]map[string]bool{}
	for _, item := range items {
		if item.Phase != kbov1.ComponentPending {
			continue
		}
		if claims[item.Namespace] == nil {
			claims[item.Namespace] = map[string]bool{}
		}
		claims[item.Namespace][item.Name] = true
	}
	now := metav1.NewTime(r.Config.now())
	var hooks []kbov1.PodHooksStatus
	for namespace, selected := range claims {
		var pods corev1.PodList
		if err := r.Reader.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
			return nil, fmt.Errorf("list pods of %s: %w", namespace, err)
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			// Only a running pod can run a command; kbo's own pods never do.
			if pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() ||
				pod.Labels[kbov1.LabelManagedBy] == kbov1.ManagedByValue {
				continue
			}
			declared, ok, err := parsePodHooks(pod)
			if !ok {
				continue
			}
			var used []string
			for claim := range selected {
				if usesClaim(pod, claim) {
					used = append(used, claim)
				}
			}
			if len(used) == 0 {
				continue
			}
			slices.Sort(used)
			entry := kbov1.PodHooksStatus{
				Namespace: namespace, Pod: pod.Name, UID: string(pod.UID), Container: declared.Container,
				Claims: used, Timeout: &metav1.Duration{Duration: declared.Timeout}, OnError: declared.OnError,
			}
			for _, h := range []struct {
				command string
				status  **kbov1.HookStatus
			}{{declared.Pre, &entry.PreBackup}, {declared.Post, &entry.PostBackup}} {
				if h.command == "" {
					continue
				}
				*h.status = &kbov1.HookStatus{Phase: kbov1.HookPending}
				if err != nil {
					**h.status = kbov1.HookStatus{Phase: kbov1.HookFailed, Message: clipHook(invalidHooks + err.Error()), CompletionTime: &now}
				}
			}
			hooks = append(hooks, entry)
		}
	}
	slices.SortFunc(hooks, func(a, b kbov1.PodHooksStatus) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Pod, b.Pod)
	})
	return hooks, nil
}

// invalidHooks starts the message of the hooks of a pod whose annotations
// are invalid: they fail when the run is planned.
const invalidHooks = "invalid hook annotations: "

// plannedHookEvents emits the Events of the hooks that failed when the run
// was planned, because of invalid annotations. The caller calls it once
// the start of the run is stored.
func (r *BackupReconciler) plannedHookEvents(backup *kbov1.Backup) {
	volumes := backup.Status.Volumes
	if volumes == nil {
		return
	}
	for i := range volumes.Hooks {
		h := &volumes.Hooks[i]
		for _, stage := range []string{stagePre, stagePost} {
			if status := hookStage(h, stage); status != nil && status.Phase == kbov1.HookFailed && strings.HasPrefix(status.Message, invalidHooks) {
				r.hookEvent(backup, h, stage, status.Message)
			}
		}
	}
}

// clipHook cuts a hook message to what the status holds.
func clipHook(message string) string { return clipTo(message, maxHookMessage) }

// hookStage returns the status of one hook of a pod; nil when the pod has none.
func hookStage(h *kbov1.PodHooksStatus, stage string) *kbov1.HookStatus {
	if stage == stagePre {
		return h.PreBackup
	}
	return h.PostBackup
}

// hookKey identifies one hook of one run in the runner.
type hookKey struct {
	Backup    types.UID
	Namespace string
	Pod       string
	Stage     string
}

func keyOf(backup *kbov1.Backup, h *kbov1.PodHooksStatus, stage string) hookKey {
	return hookKey{Backup: backup.UID, Namespace: h.Namespace, Pod: h.Pod, Stage: stage}
}

// hookOutcome is how a hook command ended.
type hookOutcome struct {
	Start, End time.Time
	// Ran: the command ran to its end with ExitCode.
	Ran      bool
	ExitCode int
	// Failure says why the command did not run or was cut off.
	Failure string
	Output  string
}

func (o hookOutcome) succeeded() bool { return o.Ran && o.ExitCode == 0 }

// hookRun is a hook the runner started.
type hookRun struct {
	done    bool
	outcome hookOutcome
}

// hookRequest is what the runner needs to run one hook.
type hookRequest struct {
	Backup     types.NamespacedName
	Namespace  string
	Pod        string
	UID        types.UID
	Container  string
	Annotation string
	Timeout    time.Duration
	// Deadline, when set, stops the command earlier than its timeout: the
	// end of the run for a pre-backup hook.
	Deadline time.Time
}

// hookRunner runs hook commands in the background, so that a reconcile
// never waits for one, and keeps their outcomes until the run is over. It
// lives in memory: a hook that was running when the operator stopped is
// unknown to the next one (see collectHooks).
type hookRunner struct {
	exec   PodExecutor
	reader client.Reader
	now    func() time.Time
	// notify asks for a reconcile of the Backup when a hook ended.
	notify func(backup types.NamespacedName)

	mu   sync.Mutex
	runs map[hookKey]*hookRun
	// reported holds the hooks whose failure has its Event.
	reported map[hookKey]bool
	wg       sync.WaitGroup
}

// start runs the hook unless it was started before; it reports whether it did.
func (h *hookRunner) start(key hookKey, req hookRequest) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.runs[key]; ok {
		return false
	}
	if h.runs == nil {
		h.runs = map[hookKey]*hookRun{}
	}
	run := &hookRun{}
	h.runs[key] = run
	h.wg.Go(func() {
		outcome := h.run(req)
		h.mu.Lock()
		run.done, run.outcome = true, outcome
		h.mu.Unlock()
		if h.notify != nil {
			h.notify(req.Backup)
		}
	})
	return true
}

// state returns what the runner knows about a hook.
func (h *hookRunner) state(key hookKey) (hookRun, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	run, ok := h.runs[key]
	if !ok {
		return hookRun{}, false
	}
	return *run, true
}

// forget drops the finished hooks of a run.
func (h *hookRunner) forget(backup types.UID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, run := range h.runs {
		if key.Backup == backup && run.done {
			delete(h.runs, key)
		}
	}
	for key := range h.reported {
		if key.Backup == backup {
			delete(h.reported, key)
		}
	}
}

// report says whether the failure of a hook is to be reported: true the
// first time it is asked for a hook. A reconcile that reads the Backup
// from a cache without the status the last one stored records a failure
// again; its Event is emitted once.
func (h *hookRunner) report(key hookKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reported[key] {
		return false
	}
	if h.reported == nil {
		h.reported = map[hookKey]bool{}
	}
	h.reported[key] = true
	return true
}

// wait blocks until every started hook ended (tests).
func (h *hookRunner) wait() { h.wg.Wait() }

// run runs one hook command and says how it ended.
func (h *hookRunner) run(req hookRequest) (out hookOutcome) {
	out = hookOutcome{Start: h.now(), ExitCode: -1}
	defer func() { out.End = h.now() }()
	ctx, cancel := context.WithTimeout(context.Background(), req.Timeout)
	defer cancel()
	stoppedByRun := false
	if !req.Deadline.IsZero() && req.Deadline.Before(out.Start.Add(req.Timeout)) {
		stoppedByRun = true
		var cancelRun context.CancelFunc
		ctx, cancelRun = context.WithDeadline(ctx, req.Deadline)
		defer cancelRun()
	}
	log := logf.Log.WithName("hooks").WithValues("backup", req.Backup.Name, "namespace", req.Namespace, "pod", req.Pod, "hook", req.Annotation)

	var pod corev1.Pod
	if err := h.reader.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: req.Pod}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			out.Failure = "the pod no longer exists"
		} else {
			out.Failure = "read the pod: " + err.Error()
		}
		return out
	}
	command := strings.TrimSpace(pod.Annotations[req.Annotation])
	switch {
	case req.UID != "" && pod.UID != req.UID:
		out.Failure = "the pod was replaced by another of the same name after the run was planned"
		return out
	case pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero():
		out.Failure = fmt.Sprintf("the pod is not running (phase %s)", pod.Status.Phase)
		return out
	case command == "":
		out.Failure = "the pod no longer has the annotation " + req.Annotation
		return out
	case h.exec == nil:
		out.Failure = "the operator cannot run commands in pods"
		return out
	}

	log.Info("running hook", "container", req.Container, "timeout", req.Timeout.String())
	output := newTailBuffer(hookOutputTail)
	code, err := h.exec.Exec(ctx, req.Namespace, req.Pod, req.Container, append(slices.Clone(hookShell), command), output)
	out.Output = output.String()
	switch {
	case err == nil:
		out.Ran, out.ExitCode = true, code
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && stoppedByRun:
		out.Failure = "stopped at the run's timeout"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.Failure = "timed out after " + req.Timeout.String()
	default:
		out.Failure = err.Error()
	}
	// The output may hold anything the application prints: it goes to the
	// status of the Backup only, never to the log.
	log.Info("hook ended", "exitCode", out.ExitCode, "succeeded", out.succeeded(), "duration", h.now().Sub(out.Start).Round(time.Millisecond).String())
	return out
}

// hookRunnerFor returns the reconciler's runner, creating it on first use.
func (r *BackupReconciler) hookRunnerFor() *hookRunner {
	r.hooksOnce.Do(func() {
		if r.hooks == nil {
			r.hooks = &hookRunner{exec: r.Exec, reader: r.Reader, now: r.Config.now, notify: r.notifyHook}
		}
	})
	return r.hooks
}

// startHook starts one hook of a pod and marks it Running.
func (r *BackupReconciler) startHook(backup *kbov1.Backup, h *kbov1.PodHooksStatus, stage string, deadline time.Time) {
	status := hookStage(h, stage)
	timeout := DefaultHookTimeout
	if h.Timeout != nil && h.Timeout.Duration > 0 {
		timeout = h.Timeout.Duration
	}
	annotation := kbov1.AnnotationPreBackup
	if stage == stagePost {
		annotation, deadline = kbov1.AnnotationPostBackup, time.Time{} // a post hook always gets its full time
	}
	r.hookRunnerFor().start(keyOf(backup, h, stage), hookRequest{
		Backup:    types.NamespacedName{Name: backup.Name},
		Namespace: h.Namespace, Pod: h.Pod, UID: types.UID(h.UID), Container: h.Container,
		Annotation: annotation, Timeout: timeout, Deadline: deadline,
	})
	now := metav1.NewTime(r.Config.now())
	status.Phase, status.StartTime, status.CompletionTime, status.ExitCode = kbov1.HookRunning, &now, nil, nil
}

// collectHooks takes the outcomes of hooks that ended into the status. A
// hook the status says is running but the runner does not know about was
// running when the operator stopped: a pre-backup hook then counts as
// failed (whether it did its work is unknown), a post-backup hook is run
// again, because it must never be skipped once a pre-backup hook ran.
func (r *BackupReconciler) collectHooks(backup *kbov1.Backup, volumes *kbov1.VolumesBackupStatus) {
	runner := r.hookRunnerFor()
	for i := range volumes.Hooks {
		h := &volumes.Hooks[i]
		for _, stage := range []string{stagePre, stagePost} {
			status := hookStage(h, stage)
			if status == nil || status.Phase.Finished() {
				continue
			}
			run, known := runner.state(keyOf(backup, h, stage))
			switch {
			case known && run.done:
				r.recordHook(backup, h, stage, status, run.outcome)
			case known:
				status.Phase = kbov1.HookRunning
			case status.Phase != kbov1.HookRunning:
			case stage == stagePre:
				now := metav1.NewTime(r.Config.now())
				status.Phase, status.CompletionTime = kbov1.HookFailed, &now
				status.Message = "the operator restarted while the hook ran; whether it did its work is unknown"
				r.hookEvent(backup, h, stage, status.Message)
			default:
				status.Phase, status.StartTime = kbov1.HookPending, nil
				status.Message = "the operator restarted while the hook ran; it runs again"
			}
		}
	}
}

// recordHook writes the outcome of a hook into its status.
func (r *BackupReconciler) recordHook(backup *kbov1.Backup, h *kbov1.PodHooksStatus, stage string, status *kbov1.HookStatus, out hookOutcome) {
	start, end := metav1.NewTime(out.Start), metav1.NewTime(out.End)
	status.StartTime, status.CompletionTime, status.ExitCode = &start, &end, nil
	if out.Ran {
		code := int32(out.ExitCode)
		status.ExitCode = &code
	}
	if out.succeeded() {
		status.Phase, status.Message = kbov1.HookSucceeded, ""
		return
	}
	reason := out.Failure
	if out.Ran {
		reason = fmt.Sprintf("exit code %d", out.ExitCode)
	}
	message := reason
	if out.Output != "" {
		message += outputSeparator + out.Output
	}
	status.Phase, status.Message = kbov1.HookFailed, fitHookMessage("", message, maxHookMessage)
	r.hookEvent(backup, h, stage, reason)
}

// outputSeparator joins the reason a hook failed and the end of its output.
const outputSeparator = "; output: "

// fitHookMessage returns prefix and a hook message in at most limit bytes.
// When it is too long, the end of the output is shortened from its start:
// what the reason says and the last lines of the output are what matters.
func fitHookMessage(prefix, message string, limit int) string {
	if len(prefix)+len(message) <= limit {
		return prefix + message
	}
	reason, output, found := strings.Cut(message, outputSeparator)
	head := prefix + reason
	room := limit - len(head) - len(outputSeparator) - len("…")
	if !found || room < 64 {
		return clipTo(head, limit)
	}
	return head + outputSeparator + tail(output, room, true)
}

// hookEvent records a failed hook as a Warning Event of the Backup, once
// per hook.
func (r *BackupReconciler) hookEvent(backup *kbov1.Backup, h *kbov1.PodHooksStatus, stage, reason string) {
	if r.Recorder == nil || !r.hookRunnerFor().report(keyOf(backup, h, stage)) {
		return
	}
	// The recorder folds Events of the same object, reason, action and
	// related object into one that counts them, with the first one's
	// message. The pod as the related object and the stage as the action
	// keep the failures of different hooks apart.
	action := "PreBackupHook"
	if stage == stagePost {
		action = "PostBackupHook"
	}
	pod := &corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: h.Namespace, Name: h.Pod, UID: types.UID(h.UID)}
	r.Recorder.Eventf(backup, pod, corev1.EventTypeWarning, "HookFailed", action,
		"The %s hook of pod %s/%s failed: %s", stage, h.Namespace, h.Pod, clip(reason))
}

// runningHooks counts the hooks of a run that are running.
func runningHooks(volumes *kbov1.VolumesBackupStatus) int {
	n := 0
	for i := range volumes.Hooks {
		for _, status := range []*kbov1.HookStatus{volumes.Hooks[i].PreBackup, volumes.Hooks[i].PostBackup} {
			if status != nil && status.Phase == kbov1.HookRunning {
				n++
			}
		}
	}
	return n
}

// podsOf returns the hook entries of the pods that use a claim.
func podsOf(volumes *kbov1.VolumesBackupStatus, namespace, claim string) []*kbov1.PodHooksStatus {
	var out []*kbov1.PodHooksStatus
	for i := range volumes.Hooks {
		h := &volumes.Hooks[i]
		if h.Namespace == namespace && slices.Contains(h.Claims, claim) {
			out = append(out, h)
		}
	}
	return out
}

// preHookGate says whether the copy of a claim may start: when the
// pre-backup hooks of every pod that uses it ended. It starts hooks that
// have not run yet, as long as slots are free. failure is set when a hook
// failed with the on-error policy Fail; waiting while a hook runs.
func (r *BackupReconciler) preHookGate(backup *kbov1.Backup, volumes *kbov1.VolumesBackupStatus, item *kbov1.VolumeBackupStatus, slots *int, deadline time.Time) (failure, waiting string) {
	pods := podsOf(volumes, item.Namespace, item.Name)
	for _, h := range pods {
		if pre := h.PreBackup; pre != nil && pre.Phase == kbov1.HookFailed && h.OnError != kbov1.HookOnErrorContinue {
			return fitHookMessage(fmt.Sprintf("the pre-backup hook of pod %s failed (hook-on-error is Fail): ", h.Pod), pre.Message, maxStatusMessage), ""
		}
	}
	for _, h := range pods {
		pre := h.PreBackup
		if pre == nil || pre.Phase.Finished() {
			continue
		}
		if pre.Phase == kbov1.HookPending && *slots > 0 {
			r.startHook(backup, h, stagePre, deadline)
			*slots--
		}
		waiting = fmt.Sprintf("waiting for the pre-backup hook of pod %s", h.Pod)
	}
	return "", waiting
}

// hookWarning returns the warning of a copied claim whose pods' pre-backup
// hooks failed with the on-error policy Continue.
func hookWarning(volumes *kbov1.VolumesBackupStatus, item *kbov1.VolumeBackupStatus) string {
	var failed []string
	for _, h := range podsOf(volumes, item.Namespace, item.Name) {
		if h.PreBackup != nil && h.PreBackup.Phase == kbov1.HookFailed {
			failed = append(failed, h.Pod)
		}
	}
	if len(failed) == 0 {
		return ""
	}
	return clip(fmt.Sprintf("copied although the pre-backup hook of pod %s failed (hook-on-error is Continue)", strings.Join(failed, ", ")))
}

// stepPostHooks settles the hooks of pods whose claims are all done: a
// pre-backup hook that never started is skipped, and the post-backup hook
// runs, whatever the copies' outcome, unless the pre-backup hook was
// skipped. A claim is done when its copy ended or when it is in captured
// ("<namespace>/<claim>"): read from a snapshot that is ready to use, so
// that the application need not wait for the copy. With force (the run was
// ended or deleted) the claims are not waited for.
func (r *BackupReconciler) stepPostHooks(backup *kbov1.Backup, volumes *kbov1.VolumesBackupStatus, slots *int, captured map[string]bool, force bool) {
	done := map[string]bool{}
	for _, item := range volumes.Items {
		key := item.Namespace + "/" + item.Name
		done[key] = item.Phase.Finished() || captured[key]
	}
	now := metav1.NewTime(r.Config.now())
	for i := range volumes.Hooks {
		h := &volumes.Hooks[i]
		claimsDone := true
		for _, claim := range h.Claims {
			claimsDone = claimsDone && done[h.Namespace+"/"+claim]
		}
		if !claimsDone && !force {
			continue
		}
		pre, post := h.PreBackup, h.PostBackup
		if pre != nil && pre.Phase == kbov1.HookPending {
			pre.Phase, pre.Message, pre.CompletionTime = kbov1.HookSkipped, "none of the pod's claims was copied", &now
		}
		if post == nil || post.Phase != kbov1.HookPending {
			continue
		}
		switch {
		case pre != nil && pre.Phase == kbov1.HookSkipped:
			post.Phase, post.Message, post.CompletionTime = kbov1.HookSkipped, "the pre-backup hook did not run", &now
		case pre != nil && !pre.Phase.Finished():
			// The pre-backup hook still runs: the post-backup hook follows it.
		case *slots > 0:
			r.startHook(backup, h, stagePost, time.Time{})
			*slots--
		}
	}
}

// hooksSettled reports whether every hook of a run reached its end.
func hooksSettled(volumes *kbov1.VolumesBackupStatus) bool {
	for i := range volumes.Hooks {
		for _, status := range []*kbov1.HookStatus{volumes.Hooks[i].PreBackup, volumes.Hooks[i].PostBackup} {
			if status != nil && !status.Phase.Finished() {
				return false
			}
		}
	}
	return true
}

// hookWarnings counts the hooks that failed without failing a volume: a
// pre-backup hook with the on-error policy Continue and every failed
// post-backup hook.
func hookWarnings(volumes *kbov1.VolumesBackupStatus) int32 {
	var n int32
	for i := range volumes.Hooks {
		h := &volumes.Hooks[i]
		if h.PreBackup != nil && h.PreBackup.Phase == kbov1.HookFailed && h.OnError == kbov1.HookOnErrorContinue {
			n++
		}
		if h.PostBackup != nil && h.PostBackup.Phase == kbov1.HookFailed {
			n++
		}
	}
	return n
}

// settleHooks ends the hooks of a run that ended or is being deleted
// without them: a post-backup hook whose pre-backup hook ran still runs.
// It reports whether hooks are still running.
func (r *BackupReconciler) settleHooks(backup *kbov1.Backup) bool {
	volumes := backup.Status.Volumes
	if volumes == nil || len(volumes.Hooks) == 0 {
		return false
	}
	if hooksSettled(volumes) {
		r.hookRunnerFor().forget(backup.UID)
		return false
	}
	r.collectHooks(backup, volumes)
	slots := backup.Spec.Volumes.ParallelismOrDefault() - runningHooks(volumes)
	r.stepPostHooks(backup, volumes, &slots, nil, true)
	return !hooksSettled(volumes)
}
