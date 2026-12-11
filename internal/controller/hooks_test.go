package controller

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

// execCall is one command the fake executor was asked to run.
type execCall struct {
	Namespace, Pod, Container string
	Command                   []string
}

// fakeExec runs hooks in memory: run decides the outcome of each call.
type fakeExec struct {
	mu    sync.Mutex
	calls []execCall
	run   func(ctx context.Context, call execCall, out io.Writer) (int, error)
}

func (f *fakeExec) Exec(ctx context.Context, namespace, pod, container string, command []string, out io.Writer) (int, error) {
	call := execCall{namespace, pod, container, command}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.run == nil {
		return 0, nil
	}
	return f.run(ctx, call, out)
}

func (f *fakeExec) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Pod+": "+c.Command[len(c.Command)-1])
	}
	return out
}

func hookScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := kbov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func claimObj(namespace, name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

func workloadPod(namespace, name string, annotations map[string]string, claims ...string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + name), Annotations: annotations},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: "app"}, {Name: "sidecar"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, c := range claims {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: c, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c},
		}})
	}
	return pod
}

func hooksAnnotations(pre, post string, extra ...string) map[string]string {
	a := map[string]string{}
	if pre != "" {
		a[kbov1.AnnotationPreBackup] = pre
	}
	if post != "" {
		a[kbov1.AnnotationPostBackup] = post
	}
	for i := 0; i+1 < len(extra); i += 2 {
		a[extra[i]] = extra[i+1]
	}
	return a
}

// hookFixture is a reconciler on a fake cluster with a Backup in progress.
type hookFixture struct {
	t      *testing.T
	r      *BackupReconciler
	exec   *fakeExec
	backup *kbov1.Backup
	access *storageAccess
	now    time.Time
}

func newHookFixture(t *testing.T, parallelism int32, objects ...client.Object) *hookFixture {
	t.Helper()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "backup-uid"},
		Spec: kbov1.BackupSpec{
			StorageRef: kbov1.StorageReference{Name: "s3"},
			Volumes:    kbov1.VolumesBackupSpec{Parallelism: &parallelism},
		},
	}
	start := metav1.NewTime(now)
	backup.Status = kbov1.BackupStatus{Phase: kbov1.BackupInProgress, StartTime: &start}
	objects = append(objects, backup,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	c := fake.NewClientBuilder().WithScheme(hookScheme(t)).WithObjects(objects...).
		WithStatusSubresource(&kbov1.Backup{}).Build()
	exec := &fakeExec{}
	cfg := &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return now }}
	r := &BackupReconciler{Client: c, Reader: c, Scheme: c.Scheme(), Config: cfg, Exec: exec}
	return &hookFixture{t: t, r: r, exec: exec, backup: backup, now: now,
		access: &storageAccess{url: "https://gw", ca: []byte("ca"), key: make([]byte, gateway.KeySize)}}
}

// plan plans the volumes and hooks like the start of a run.
func (f *hookFixture) plan() {
	f.t.Helper()
	items, _, err := f.r.planVolumes(context.Background(), f.backup)
	if err != nil {
		f.t.Fatal(err)
	}
	volumes := &kbov1.VolumesBackupStatus{Phase: kbov1.ComponentPending, Items: items}
	if volumes.Hooks, err = f.r.planHooks(context.Background(), items); err != nil {
		f.t.Fatal(err)
	}
	countVolumes(volumes)
	f.backup.Status.Volumes = volumes
}

// step runs one volume step and waits for the hooks it started.
func (f *hookFixture) step(timedOut bool) {
	f.t.Helper()
	if err := f.r.stepVolumes(context.Background(), f.backup, f.access, f.now.Add(7*time.Hour), timedOut, false); err != nil {
		f.t.Fatal(err)
	}
	f.r.hookRunnerFor().wait()
}

func (f *hookFixture) item(claim string) *kbov1.VolumeBackupStatus {
	for i := range f.backup.Status.Volumes.Items {
		if f.backup.Status.Volumes.Items[i].Name == claim {
			return &f.backup.Status.Volumes.Items[i]
		}
	}
	f.t.Fatalf("no item %s", claim)
	return nil
}

func (f *hookFixture) hooks(pod string) *kbov1.PodHooksStatus {
	for i := range f.backup.Status.Volumes.Hooks {
		if f.backup.Status.Volumes.Hooks[i].Pod == pod {
			return &f.backup.Status.Volumes.Hooks[i]
		}
	}
	f.t.Fatalf("no hooks of pod %s", pod)
	return nil
}

func (f *hookFixture) jobs() int {
	var jobs batchv1.JobList
	if err := f.r.List(context.Background(), &jobs); err != nil {
		f.t.Fatal(err)
	}
	return len(jobs.Items)
}

// finishJob makes the copy of a claim end by deleting its Job: the next
// step reads that as a failed copy.
func (f *hookFixture) finishJob(claim string) {
	f.t.Helper()
	key := types.NamespacedName{Namespace: "shop", Name: jobName(RoleVolumeBackup, string(f.backup.UID), "shop", claim)}
	if err := deleteJob(context.Background(), f.r.Client, key); err != nil {
		f.t.Fatal(err)
	}
}

func TestParsePodHooks(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		declared    bool
		wantErr     string
		want        podHooks
	}{
		{name: "no hooks", annotations: map[string]string{kbov1.AnnotationHookContainer: "app"}},
		{name: "defaults", annotations: hooksAnnotations("sync", ""), declared: true,
			want: podHooks{Pre: "sync", Container: "app", Timeout: DefaultHookTimeout, OnError: kbov1.HookOnErrorFail}},
		{name: "every annotation", declared: true,
			annotations: hooksAnnotations(" fsfreeze ", "unfreeze", kbov1.AnnotationHookContainer, "sidecar",
				kbov1.AnnotationHookTimeout, "90s", kbov1.AnnotationHookOnError, "continue"),
			want: podHooks{Pre: "fsfreeze", Post: "unfreeze", Container: "sidecar", Timeout: 90 * time.Second, OnError: kbov1.HookOnErrorContinue}},
		{name: "invalid timeout", annotations: hooksAnnotations("", "x", kbov1.AnnotationHookTimeout, "soon"), declared: true,
			wantErr: "hook-timeout is not a duration"},
		{name: "timeout out of bounds", annotations: hooksAnnotations("x", "", kbov1.AnnotationHookTimeout, "48h"), declared: true,
			wantErr: "between 1s and 24h"},
		{name: "invalid on-error falls back to Fail", annotations: hooksAnnotations("x", "", kbov1.AnnotationHookOnError, "Ignore"), declared: true,
			wantErr: "must be Fail or Continue", want: podHooks{OnError: kbov1.HookOnErrorFail}},
		{name: "unknown container", annotations: hooksAnnotations("x", "", kbov1.AnnotationHookContainer, "db"), declared: true,
			wantErr: "names no container"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, declared, err := parsePodHooks(workloadPod("shop", "web", tc.annotations))
			if declared != tc.declared {
				t.Fatalf("declared = %v, want %v", declared, tc.declared)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one with %q", err, tc.wantErr)
				}
				if tc.want.OnError != "" && got.OnError != tc.want.OnError {
					t.Fatalf("on-error = %s, want %s", got.OnError, tc.want.OnError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if declared && got != tc.want {
				t.Fatalf("hooks = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPlanHooks(t *testing.T) {
	agent := workloadPod("shop", "kbo-agent", hooksAnnotations("x", "y"), "data")
	agent.Labels = map[string]string{kbov1.LabelManagedBy: kbov1.ManagedByValue}
	pending := workloadPod("shop", "starting", hooksAnnotations("x", "y"), "data")
	pending.Status.Phase = corev1.PodPending
	f := newHookFixture(t, 2,
		claimObj("shop", "data"), claimObj("shop", "logs"), claimObj("shop", "other"),
		workloadPod("shop", "web", hooksAnnotations("pre", "post", kbov1.AnnotationHookOnError, "Continue"), "data", "logs"),
		workloadPod("shop", "plain", nil, "other"),
		workloadPod("shop", "broken", hooksAnnotations("pre", "post", kbov1.AnnotationHookTimeout, "never"), "other"),
		workloadPod("shop", "unrelated", hooksAnnotations("pre", ""), "not-selected"),
		agent, pending,
	)
	f.plan()
	hooks := f.backup.Status.Volumes.Hooks
	if len(hooks) != 2 || hooks[0].Pod != "broken" || hooks[1].Pod != "web" {
		t.Fatalf("hooks = %+v, want the pods broken and web", hooks)
	}
	web := hooks[1]
	if web.UID != "uid-web" || web.Container != "app" || web.OnError != kbov1.HookOnErrorContinue ||
		strings.Join(web.Claims, ",") != "data,logs" || web.Timeout.Duration != DefaultHookTimeout {
		t.Fatalf("web = %+v", web)
	}
	if web.PreBackup.Phase != kbov1.HookPending || web.PostBackup.Phase != kbov1.HookPending {
		t.Fatalf("web's hooks = %+v %+v, want both Pending", web.PreBackup, web.PostBackup)
	}
	broken := hooks[0]
	if broken.PreBackup.Phase != kbov1.HookFailed || !strings.Contains(broken.PreBackup.Message, "invalid hook annotations") ||
		broken.PostBackup.Phase != kbov1.HookFailed || broken.OnError != kbov1.HookOnErrorFail {
		t.Fatalf("broken = %+v %+v", broken.PreBackup, broken.PostBackup)
	}
}

func TestHooksRunAroundTheCopy(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("touch /data/marker", "rm -f /data/lock"), "data"))
	f.plan()

	f.step(false)
	if got := f.hooks("web").PreBackup.Phase; got != kbov1.HookRunning {
		t.Fatalf("after the first step the pre-backup hook is %s, want Running", got)
	}
	if f.jobs() != 0 || f.item("data").Phase != kbov1.ComponentPending || !strings.Contains(f.item("data").Message, "waiting for the pre-backup hook") {
		t.Fatalf("the copy started before its pre-backup hook ended: jobs=%d item=%+v", f.jobs(), f.item("data"))
	}
	call := f.exec.calls[0]
	if call.Container != "app" || strings.Join(call.Command, " ") != "/bin/sh -c touch /data/marker" {
		t.Fatalf("exec = %+v", call)
	}

	f.step(false)
	pre := f.hooks("web").PreBackup
	if pre.Phase != kbov1.HookSucceeded || *pre.ExitCode != 0 || pre.CompletionTime.IsZero() || pre.StartTime.IsZero() {
		t.Fatalf("pre-backup hook = %+v, want Succeeded with exit code 0", pre)
	}
	if f.jobs() != 1 || f.item("data").Phase != kbov1.ComponentInProgress {
		t.Fatalf("the copy did not start after the pre-backup hook: jobs=%d item=%+v", f.jobs(), f.item("data"))
	}
	if f.hooks("web").PostBackup.Phase != kbov1.HookPending {
		t.Fatal("the post-backup hook started while the copy runs")
	}

	// The copy fails: the post-backup hook runs anyway.
	f.finishJob("data")
	f.step(false)
	if f.item("data").Phase != kbov1.ComponentFailed {
		t.Fatalf("item = %+v, want Failed", f.item("data"))
	}
	if f.backup.Status.Volumes.Phase.Finished() {
		t.Fatal("the volume part finished while its post-backup hook runs")
	}
	f.step(false)
	if post := f.hooks("web").PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v, want Succeeded", post)
	}
	if !f.backup.Status.Volumes.Phase.Finished() {
		t.Fatalf("volume phase = %s, want final", f.backup.Status.Volumes.Phase)
	}
	if got := strings.Join(f.exec.commands(), "; "); got != "web: touch /data/marker; web: rm -f /data/lock" {
		t.Fatalf("commands = %s, want the pre-backup and the post-backup hook once each", got)
	}
}

func TestFailedPreHookWithFail(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("exit 3", "rm -f /data/lock"), "data"))
	f.exec.run = func(_ context.Context, call execCall, out io.Writer) (int, error) {
		if strings.Contains(call.Command[2], "exit 3") {
			_, _ = io.WriteString(out, strings.Repeat("noise\n", 2000)+"database is busy\n")
			return 3, nil
		}
		return 0, nil
	}
	f.plan()
	f.step(false)
	f.step(false)
	item := f.item("data")
	if item.Phase != kbov1.ComponentFailed || f.jobs() != 0 {
		t.Fatalf("item = %+v with %d jobs, want Failed without a copy", item, f.jobs())
	}
	for _, want := range []string{"pre-backup hook of pod web failed", "exit code 3", "database is busy"} {
		if !strings.Contains(item.Message, want) {
			t.Errorf("item message %q lacks %q", item.Message, want)
		}
	}
	pre := f.hooks("web").PreBackup
	if pre.Phase != kbov1.HookFailed || *pre.ExitCode != 3 || len(pre.Message) > maxHookMessage ||
		!strings.HasPrefix(pre.Message, "exit code 3; output: …") || !strings.HasSuffix(pre.Message, "database is busy") {
		t.Fatalf("pre-backup hook = %+v", pre)
	}
	// The post-backup hook undoes what a pre-backup hook that failed halfway did.
	f.step(false)
	if post := f.hooks("web").PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v, want Succeeded", post)
	}
	if f.backup.Status.Volumes.Phase != kbov1.ComponentFailed || hookWarnings(f.backup.Status.Volumes) != 0 {
		t.Fatalf("volumes = %s with %d hook warnings, want Failed and none", f.backup.Status.Volumes.Phase, hookWarnings(f.backup.Status.Volumes))
	}
}

func TestFailedPreHookWithContinue(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("false", "", kbov1.AnnotationHookOnError, "Continue"), "data"))
	f.exec.run = func(context.Context, execCall, io.Writer) (int, error) { return 1, nil }
	f.plan()
	f.step(false)
	f.step(false)
	if f.jobs() != 1 || f.item("data").Phase != kbov1.ComponentInProgress {
		t.Fatalf("Continue did not copy the volume: jobs=%d item=%+v", f.jobs(), f.item("data"))
	}
	if got := hookWarnings(f.backup.Status.Volumes); got != 1 {
		t.Fatalf("hook warnings = %d, want 1", got)
	}
	if got := hookWarning(f.backup.Status.Volumes, f.item("data")); !strings.Contains(got, "copied although the pre-backup hook of pod web failed") {
		t.Fatalf("warning = %q", got)
	}
}

func TestHookTimeoutAndPodChecks(t *testing.T) {
	replaced := workloadPod("shop", "replaced", hooksAnnotations("x", ""), "b")
	f := newHookFixture(t, 4, claimObj("shop", "a"), claimObj("shop", "b"), claimObj("shop", "c"),
		workloadPod("shop", "slow", hooksAnnotations("sleep 60", ""), "a"),
		replaced,
		workloadPod("shop", "gone", hooksAnnotations("x", "y"), "c"),
	)
	f.exec.run = func(ctx context.Context, call execCall, _ io.Writer) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	}
	f.plan()
	f.hooks("slow").Timeout = &metav1.Duration{Duration: 20 * time.Millisecond}
	f.hooks("replaced").UID = "uid-of-an-older-pod"
	if err := f.r.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "gone"}}); err != nil {
		t.Fatal(err)
	}
	f.step(false)
	f.step(false)
	for pod, want := range map[string]string{
		"slow":     "timed out after 20ms",
		"replaced": "replaced by another of the same name",
		"gone":     "the pod no longer exists",
	} {
		if pre := f.hooks(pod).PreBackup; pre.Phase != kbov1.HookFailed || !strings.Contains(pre.Message, want) || pre.ExitCode != nil {
			t.Errorf("pod %s: pre-backup hook = %+v, want Failed with %q", pod, pre, want)
		}
	}
	if len(f.exec.calls) != 1 {
		t.Fatalf("commands ran in %d pods, want only in the one that still runs", len(f.exec.calls))
	}
}

func TestHookParallelism(t *testing.T) {
	release := make(chan struct{})
	f := newHookFixture(t, 2, claimObj("shop", "a"), claimObj("shop", "b"), claimObj("shop", "c"),
		workloadPod("shop", "pa", hooksAnnotations("x", ""), "a"),
		workloadPod("shop", "pb", hooksAnnotations("x", ""), "b"),
		workloadPod("shop", "pc", hooksAnnotations("x", ""), "c"),
	)
	f.exec.run = func(context.Context, execCall, io.Writer) (int, error) { <-release; return 0, nil }
	f.plan()
	if err := f.r.stepVolumes(context.Background(), f.backup, f.access, f.now.Add(7*time.Hour), false, false); err != nil {
		t.Fatal(err)
	}
	if got := runningHooks(f.backup.Status.Volumes); got != 2 {
		t.Fatalf("%d hooks run at once, want the parallelism of 2", got)
	}
	if f.hooks("pc").PreBackup.Phase != kbov1.HookPending {
		t.Fatal("a third hook started")
	}
	close(release)
	f.r.hookRunnerFor().wait()
}

func TestHooksAfterOperatorRestart(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "a"), claimObj("shop", "b"),
		workloadPod("shop", "pa", hooksAnnotations("x", "undo-a"), "a"),
		workloadPod("shop", "pb", hooksAnnotations("x", "undo-b"), "b"),
	)
	f.plan()
	started := metav1.NewTime(f.now)
	// pa's pre-backup hook ran when the operator stopped; pb's post-backup hook too.
	f.hooks("pa").PreBackup.Phase, f.hooks("pa").PreBackup.StartTime = kbov1.HookRunning, &started
	f.hooks("pb").PreBackup.Phase = kbov1.HookSucceeded
	f.hooks("pb").PostBackup.Phase, f.hooks("pb").PostBackup.StartTime = kbov1.HookRunning, &started
	f.item("b").Phase = kbov1.ComponentCompleted

	f.step(false) // a new operator: its runner knows none of them
	if pre := f.hooks("pa").PreBackup; pre.Phase != kbov1.HookFailed || !strings.Contains(pre.Message, "operator restarted") {
		t.Fatalf("an interrupted pre-backup hook = %+v, want Failed", pre)
	}
	if f.item("a").Phase != kbov1.ComponentFailed {
		t.Fatalf("item a = %+v, want Failed (hook-on-error Fail)", f.item("a"))
	}
	f.step(false)
	if got := strings.Join(f.exec.commands(), "; "); !strings.Contains(got, "pb: undo-b") || !strings.Contains(got, "pa: undo-a") {
		t.Fatalf("commands = %s, want both post-backup hooks", got)
	}
	f.step(false)
	if f.hooks("pa").PostBackup.Phase != kbov1.HookSucceeded || f.hooks("pb").PostBackup.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hooks = %+v %+v", f.hooks("pa").PostBackup, f.hooks("pb").PostBackup)
	}
}

// hookEvents returns the HookFailed Events recorded so far.
func hookEvents(recorder *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-recorder.Events:
			if strings.Contains(e, " HookFailed ") {
				out = append(out, e)
			}
		default:
			return out
		}
	}
}

// A reconcile may read the Backup from a cache that does not have the
// status the last one stored yet: the hook it recorded as failed is still
// Running there. The failure is recorded again, but its Event is not.
func TestAFailedHookEmitsOneEvent(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("exit 3", "rm -f /data/lock"), "data"))
	recorder := events.NewFakeRecorder(16)
	f.r.Recorder = recorder
	f.exec.run = func(_ context.Context, call execCall, _ io.Writer) (int, error) {
		if strings.Contains(call.Command[2], "exit 3") {
			return 3, nil
		}
		return 0, nil
	}
	f.plan()
	f.step(false) // the pre-backup hook runs
	stale := f.backup.Status.DeepCopy()
	f.step(false) // it failed
	f.backup.Status = *stale
	f.step(false) // the same, read from a stale cache
	if pre := f.hooks("web").PreBackup; pre.Phase != kbov1.HookFailed {
		t.Fatalf("pre-backup hook = %+v, want Failed", pre)
	}
	got := hookEvents(recorder)
	want := "Warning HookFailed The pre-backup hook of pod shop/web failed: exit code 3"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("events = %q, want one %q", got, want)
	}
}

// keyedEvent is an Event with what the event recorder aggregates by: its
// type, reason, action and the objects it is about, but not its note. Two
// Events with the same key become one Event that counts two.
type keyedEvent struct {
	Key  string
	Note string
}

// keyRecorder records the Events with their aggregation keys.
type keyRecorder struct {
	mu     sync.Mutex
	events []keyedEvent
}

func (k *keyRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any) {
	key := fmt.Sprintf("%s %s %s", eventtype, reason, action)
	if ref, ok := related.(*corev1.ObjectReference); ok {
		key += fmt.Sprintf(" %s %s/%s %s", ref.Kind, ref.Namespace, ref.Name, ref.UID)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.events = append(k.events, keyedEvent{key, fmt.Sprintf(note, args...)})
}

// Each failed hook has an Event of its own: the hooks of two pods, and
// the two hooks of one pod, do not fold into one Event that repeats the
// first one's message.
func TestHookEventsAreDistinctPerHook(t *testing.T) {
	f := newHookFixture(t, 4, claimObj("shop", "a"), claimObj("shop", "b"),
		workloadPod("shop", "pa", hooksAnnotations("exit 3", "exit 4"), "a"),
		workloadPod("shop", "pb", hooksAnnotations("exit 5", ""), "b"))
	recorder := &keyRecorder{}
	f.r.Recorder = recorder
	f.exec.run = func(_ context.Context, call execCall, _ io.Writer) (int, error) {
		return int(call.Command[2][5] - '0'), nil // the code of "exit n"
	}
	f.plan()
	for range 4 {
		f.step(false)
	}
	keys := map[string]string{}
	for _, e := range recorder.events {
		if other, ok := keys[e.Key]; ok {
			t.Fatalf("the Events %q and %q have the same key %q: the second would only count the first", other, e.Note, e.Key)
		}
		keys[e.Key] = e.Note
	}
	if len(keys) != 3 {
		t.Fatalf("events = %+v, want one for each of the three failed hooks", recorder.events)
	}
}

// Invalid annotations fail the pod's hooks when the run is planned; each
// failed hook has its Event, once, when the run's start is stored.
func TestInvalidHookAnnotationsEmitEvents(t *testing.T) {
	ctx := context.Background()
	s := newFakeStore(t)
	scheme := hookScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "s3"}, Status: kbov1.BackupStorageStatus{Phase: kbov1.BackupStorageReady}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: "cluster-uid"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		claimObj("shop", "data"),
		workloadPod("shop", "broken", hooksAnnotations("sync", "unlock", kbov1.AnnotationHookTimeout, "48h"), "data"),
		&kbov1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "backup-uid"},
			Spec: kbov1.BackupSpec{
				StorageRef: kbov1.StorageReference{Name: "s3"},
				Etcd:       kbov1.EtcdBackupSpec{Enabled: new(false)},
				Manifests:  kbov1.ManifestsBackupSpec{Enabled: new(false)},
			},
		},
	).WithStatusSubresource(&kbov1.Backup{}, &kbov1.BackupStorage{}).Build()
	recorder := events.NewFakeRecorder(16)
	r := &BackupReconciler{
		Client: c, Reader: c, Scheme: scheme, Recorder: recorder, Exec: &fakeExec{},
		Config: &Config{Namespace: "kbo-system", Image: "kbo:test", Now: func() time.Time { return testNow }},
		Open:   func(context.Context, string) (gatewayClient, error) { return fakeGateway{s}, nil },
	}
	for range 2 {
		// The run goes on without the gateway's Secret; its start is stored.
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "b"}})
	}
	var backup kbov1.Backup
	if err := c.Get(ctx, types.NamespacedName{Name: "b"}, &backup); err != nil {
		t.Fatal(err)
	}
	if backup.Status.Phase != kbov1.BackupInProgress || backup.Status.Volumes == nil || len(backup.Status.Volumes.Hooks) != 1 {
		t.Fatalf("status = %+v, want a run in progress with the hooks of pod broken", backup.Status)
	}
	got := hookEvents(recorder)
	reason := "invalid hook annotations: kbo.kubebench.io/hook-timeout must be between 1s and 24h0m0s, not 48h0m0s"
	want := []string{
		"Warning HookFailed The pre-backup hook of pod shop/broken failed: " + reason,
		"Warning HookFailed The post-backup hook of pod shop/broken failed: " + reason,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events =\n%q\nwant\n%q", got, want)
	}
}

func TestTimedOutRunSkipsHooksThatNeverStarted(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("x", "y"), "data"))
	f.plan()
	f.step(true)
	h := f.hooks("web")
	if h.PreBackup.Phase != kbov1.HookSkipped || h.PostBackup.Phase != kbov1.HookSkipped || len(f.exec.calls) != 0 {
		t.Fatalf("hooks = %+v %+v after %d commands, want both Skipped and nothing run", h.PreBackup, h.PostBackup, len(f.exec.calls))
	}
	if !f.backup.Status.Volumes.Phase.Finished() {
		t.Fatal("the volume part did not end")
	}
}

func TestDeletedRunStillRunsPostHook(t *testing.T) {
	f := newHookFixture(t, 2, claimObj("shop", "data"),
		workloadPod("shop", "web", hooksAnnotations("x", "unlock"), "data"))
	f.plan()
	f.step(false)
	f.step(false) // pre-backup hook done, copy in progress
	if f.item("data").Phase != kbov1.ComponentInProgress {
		t.Fatalf("item = %+v", f.item("data"))
	}
	if !f.r.settleHooks(f.backup) {
		t.Fatal("settleHooks says nothing runs")
	}
	f.r.hookRunnerFor().wait()
	if f.r.settleHooks(f.backup) {
		t.Fatal("the post-backup hook did not end")
	}
	if post := f.hooks("web").PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v", post)
	}
}

func TestHooksEnabledByDefault(t *testing.T) {
	if !(&kbov1.VolumesBackupSpec{}).HooksEnabled() {
		t.Fatal("hooks are off by default")
	}
	if (&kbov1.VolumesBackupSpec{Hooks: kbov1.VolumeHooksSpec{Enabled: new(false)}}).HooksEnabled() {
		t.Fatal("hooks.enabled=false is on")
	}
}

func TestTailBuffer(t *testing.T) {
	b := newTailBuffer(8)
	_, _ = b.Write([]byte("hello "))
	if got := b.String(); got != "hello" {
		t.Fatalf("String = %q", got)
	}
	_, _ = b.Write([]byte("world, ğ"))
	if got := b.String(); got != "…orld, ğ" && got != "…rld, ğ" {
		t.Fatalf("String = %q, want the last 8 bytes", got)
	}
	_, _ = b.Write([]byte(strings.Repeat("x", 20) + "ş"))
	if got := b.String(); !strings.HasSuffix(got, "xxxxxxş") || !utf8.ValidString(got) {
		t.Fatalf("String = %q", got)
	}
}

func FuzzTail(f *testing.F) {
	f.Add([]byte("ok"), []byte("ğüş\xff"), 5)
	f.Add([]byte{}, []byte("\x80\x80\x80abc"), 3)
	f.Fuzz(func(t *testing.T, a, b []byte, limit int) {
		if limit < 1 || limit > 4096 {
			return
		}
		buf := newTailBuffer(limit)
		_, _ = buf.Write(a)
		_, _ = buf.Write(b)
		got := buf.String()
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8: %q", got)
		}
		if len(strings.TrimPrefix(got, "…")) > limit {
			t.Fatalf("kept %d bytes, limit %d", len(got), limit)
		}
	})
}

func FuzzParsePodHooks(f *testing.F) {
	f.Add("sync", "", "", "5m", "Fail")
	f.Add("", "x", "sidecar", "-1s", "continue")
	f.Add("x", "y", "\xff", "1h1h", "\x00")
	f.Fuzz(func(t *testing.T, pre, post, container, timeout, onError string) {
		pod := workloadPod("shop", "web", hooksAnnotations(pre, post, kbov1.AnnotationHookContainer, container,
			kbov1.AnnotationHookTimeout, timeout, kbov1.AnnotationHookOnError, onError))
		hooks, declared, err := parsePodHooks(pod)
		if !declared {
			if strings.TrimSpace(pre) != "" || strings.TrimSpace(post) != "" {
				t.Fatal("hooks were not found")
			}
			return
		}
		if hooks.OnError != kbov1.HookOnErrorFail && hooks.OnError != kbov1.HookOnErrorContinue {
			t.Fatalf("on-error %q", hooks.OnError)
		}
		if err == nil && (hooks.Timeout < time.Second || hooks.Timeout > maxHookTimeout || hooks.Container == "") {
			t.Fatalf("accepted %+v", hooks)
		}
		if err != nil && len(clipHook("invalid hook annotations: "+err.Error())) > maxHookMessage {
			t.Fatal("message too long")
		}
	})
}
