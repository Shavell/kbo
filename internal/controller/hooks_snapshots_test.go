package controller

import (
	"context"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// Hooks and snapshots together (docs/design.md §5.4, "Order of hooks"):
// the pre-backup hook runs before the VolumeSnapshot is created, the
// post-backup hook as soon as the snapshot is ready to use, while the copy
// still reads the temporary claim.

// newHookSnapshotEnv is a snapshot cluster whose claim app/data is also
// used by the pod db, which declares a pre-backup and a post-backup hook.
func newHookSnapshotEnv(t *testing.T, mode kbov1.VolumeSnapshotMode, annotations map[string]string) (*snapshotEnv, *fakeExec) {
	t.Helper()
	e := newSnapshotEnv(t, mode, true, snapshotClass("default", testDriver, true),
		workloadPod("app", "db", annotations, "data"))
	exec := &fakeExec{}
	e.r.Exec = exec
	e.backup.Status.Volumes.Phase = kbov1.ComponentPending
	hooks, err := e.r.planHooks(context.Background(), e.backup.Status.Volumes.Items)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].Pod != "db" {
		t.Fatalf("planned hooks = %+v, want the pod db", hooks)
	}
	e.backup.Status.Volumes.Hooks = hooks
	return e, exec
}

// stepAndWait runs one pass and waits for the hooks it started.
func (e *snapshotEnv) stepAndWait() *kbov1.VolumeBackupStatus {
	e.t.Helper()
	item := e.step(false)
	e.r.hookRunnerFor().wait()
	return item
}

func (e *snapshotEnv) podHooks() *kbov1.PodHooksStatus { return &e.backup.Status.Volumes.Hooks[0] }

// useReadWriteOnce makes the claim app/data ReadWriteOnce, so that a live
// copy of it can start next to the workload.
func (e *snapshotEnv) useReadWriteOnce() {
	e.t.Helper()
	var claim corev1.PersistentVolumeClaim
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "app", Name: "data"}, &claim); err != nil {
		e.t.Fatal(err)
	}
	claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	if err := e.c.Update(context.Background(), &claim); err != nil {
		e.t.Fatal(err)
	}
}

func TestPostHookRunsOnceTheSnapshotIsReady(t *testing.T) {
	e, exec := newHookSnapshotEnv(t, kbov1.VolumeSnapshotIfAvailable, hooksAnnotations("fsfreeze --freeze /data", "fsfreeze --unfreeze /data"))

	// 1. The pre-backup hook runs first; no snapshot is requested yet.
	item := e.stepAndWait()
	if pre := e.podHooks().PreBackup; pre.Phase != kbov1.HookRunning {
		t.Fatalf("pre-backup hook = %s, want Running", pre.Phase)
	}
	if e.snapshot() != nil || item.Phase != kbov1.ComponentPending {
		t.Fatalf("the snapshot was requested before the pre-backup hook ended: item %+v", item)
	}

	// 2. The pre-backup hook ended: the snapshot is requested.
	item = e.stepAndWait()
	if pre := e.podHooks().PreBackup; pre.Phase != kbov1.HookSucceeded {
		t.Fatalf("pre-backup hook = %+v, want Succeeded", pre)
	}
	if e.snapshot() == nil || item.Method != kbov1.VolumeMethodSnapshot || item.Phase != kbov1.ComponentInProgress {
		t.Fatalf("no snapshot after the pre-backup hook: item %+v", item)
	}

	// 3. The snapshot is not ready: the application stays paused.
	e.stepAndWait()
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookPending {
		t.Fatalf("post-backup hook = %s before the snapshot is ready, want Pending", post.Phase)
	}

	// 4. The snapshot is ready: the Job is created on the temporary claim
	// and the post-backup hook starts at once, before the copy ended.
	e.setSnapshotStatus(map[string]any{"readyToUse": true})
	item = e.stepAndWait()
	if e.job() == nil || item.Phase != kbov1.ComponentInProgress {
		t.Fatalf("no Job reads the snapshot: item %+v", item)
	}
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookRunning {
		t.Fatalf("post-backup hook = %s once the snapshot is ready, want Running", post.Phase)
	}

	// 5. The post-backup hook ended while the copy still runs; the volume
	// part waits for the copy.
	item = e.stepAndWait()
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v, want Succeeded", post)
	}
	if item.Phase != kbov1.ComponentInProgress || e.backup.Status.Volumes.Phase.Finished() {
		t.Fatalf("item %s, volumes %s: the copy should still run", item.Phase, e.backup.Status.Volumes.Phase)
	}
	if got := strings.Join(exec.commands(), "; "); got != "db: fsfreeze --freeze /data; db: fsfreeze --unfreeze /data" {
		t.Fatalf("commands = %s", got)
	}

	// 6. The copy ends: the volume is complete, no hook runs again.
	e.finishJob(`{"ok":true,"files":1,"bytes":10,"storedBytes":10}`)
	item = e.stepAndWait()
	if item.Phase != kbov1.ComponentCompleted || e.backup.Status.Volumes.Phase != kbov1.ComponentCompleted {
		t.Fatalf("item %+v, volumes %s", item, e.backup.Status.Volumes.Phase)
	}
	if n := len(exec.commands()); n != 2 {
		t.Fatalf("%d hook commands ran, want 2", n)
	}
}

func TestPostHookWaitsForALiveCopyAfterAFailedSnapshot(t *testing.T) {
	e, exec := newHookSnapshotEnv(t, kbov1.VolumeSnapshotIfAvailable, hooksAnnotations("sync", "echo resumed"))
	e.useReadWriteOnce()

	e.stepAndWait() // pre-backup hook
	e.stepAndWait() // snapshot requested
	if e.snapshot() == nil {
		t.Fatal("no snapshot was requested")
	}
	// The snapshot fails: the claim is read live, with the application
	// still paused between its hooks.
	e.setSnapshotStatus(map[string]any{"error": map[string]any{"message": "out of space"}})
	item := e.stepAndWait()
	if item.Method != kbov1.VolumeMethodLive || item.Phase != kbov1.ComponentInProgress || e.job() == nil {
		t.Fatalf("after the failed snapshot: item %+v, want a live copy", item)
	}
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookPending {
		t.Fatalf("post-backup hook = %s during a live copy, want Pending", post.Phase)
	}
	e.stepAndWait()
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookPending {
		t.Fatalf("post-backup hook = %s during a live copy, want Pending", post.Phase)
	}

	e.finishJob(`{"ok":true,"files":1,"bytes":10,"storedBytes":10}`)
	e.stepAndWait()
	e.stepAndWait()
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v after the live copy, want Succeeded", post)
	}
	if got := strings.Join(exec.commands(), "; "); got != "db: sync; db: echo resumed" {
		t.Fatalf("commands = %s", got)
	}
	if e.backup.Status.Volumes.Phase != kbov1.ComponentCompleted {
		t.Fatalf("volumes = %s", e.backup.Status.Volumes.Phase)
	}
}

func TestFailedPreHookTakesNoSnapshot(t *testing.T) {
	e, exec := newHookSnapshotEnv(t, kbov1.VolumeSnapshotAlways, hooksAnnotations("exit 4", "echo resumed"))
	exec.run = func(_ context.Context, call execCall, _ io.Writer) (int, error) {
		if strings.HasSuffix(call.Command[len(call.Command)-1], "exit 4") {
			return 4, nil
		}
		return 0, nil
	}
	e.stepAndWait()
	item := e.stepAndWait()
	if item.Phase != kbov1.ComponentFailed || !strings.Contains(item.Message, "pre-backup hook of pod db failed") {
		t.Fatalf("item = %+v, want Failed by the pre-backup hook", item)
	}
	if e.snapshot() != nil {
		t.Fatal("a snapshot was taken after a failed pre-backup hook with hook-on-error Fail")
	}
	e.stepAndWait()
	if post := e.podHooks().PostBackup; post.Phase != kbov1.HookSucceeded {
		t.Fatalf("post-backup hook = %+v, want it run after the failed pre-backup hook", post)
	}
}
