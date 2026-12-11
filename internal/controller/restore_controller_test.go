package controller

import (
	"testing"
	"time"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
)

// A restore from a read-only storage cannot write its reports. Each stage
// counts a warning, and the status says why: the agent's log, the only
// other place that does, goes with its Job.
func TestARestoreSaysWhyItsReportsAreMissing(t *testing.T) {
	note := "the report could not be written: the storage is read-only"
	restore := &kbov1.Restore{Status: kbov1.RestoreStatus{
		Phase:     kbov1.RestoreInProgress,
		Manifests: &kbov1.ManifestsRestoreStatus{Phase: kbov1.ComponentInProgress, Stage: StagePreVolumes, Message: "waiting for the agent"},
	}}
	addStageResult(restore, agent.Result{OK: true, Created: 2, Warnings: 1, Message: note})
	addStageResult(restore, agent.Result{OK: true, Created: 5, Warnings: 1, Message: note})
	m := restore.Status.Manifests
	if m.Phase != kbov1.ComponentCompleted || m.Created != 7 || m.Message != note || restore.Status.Warnings != 2 {
		t.Fatalf("manifests = %+v with %d warnings; want Completed, 7 created, the note and 2 warnings", m, restore.Status.Warnings)
	}

	r := &RestoreReconciler{Config: &Config{Now: func() time.Time { return testNow }}}
	r.finish(restore)
	if restore.Status.Phase != kbov1.RestoreCompleted || restore.Status.Message != "manifests: "+note {
		t.Fatalf("restore = %s %q, want Completed with the note", restore.Status.Phase, restore.Status.Message)
	}
}

// A failure of an earlier stage stays the message; a stage without
// failures or warnings clears what the part waited for.
func TestStageResultMessages(t *testing.T) {
	restore := &kbov1.Restore{Status: kbov1.RestoreStatus{
		Manifests: &kbov1.ManifestsRestoreStatus{Phase: kbov1.ComponentInProgress, Stage: StagePreVolumes, Message: "waiting for the agent"},
	}}
	addStageResult(restore, agent.Result{OK: true, Created: 1})
	if m := restore.Status.Manifests; m.Message != "" || m.Stage != StageVolumes {
		t.Fatalf("after a clean first stage: %+v, want no message and the volumes stage", m)
	}

	restore.Status.Manifests.Stage = StagePreVolumes
	addStageResult(restore, agent.Result{OK: true, Failed: 1, Message: "1 of 2 objects failed; the first: …"})
	addStageResult(restore, agent.Result{OK: true, Message: "the report could not be written: the storage is read-only"})
	m := restore.Status.Manifests
	if m.Phase != kbov1.ComponentPartiallyFailed || m.Message != "1 of 2 objects failed; the first: …" {
		t.Fatalf("manifests = %+v, want PartiallyFailed with the failure", m)
	}
}
