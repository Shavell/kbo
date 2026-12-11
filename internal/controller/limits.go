package controller

import (
	"k8s.io/apimachinery/pkg/api/resource"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// bandwidthShare returns the bytes per second one agent of a run may
// transfer: the run's limit divided by agents, the number of the run's
// agents that can still run at the same time when this one starts; 0
// when the run has no limit (docs/design.md §6.2).
//
// The number of agents that can still run at once only shrinks during a
// run, so an agent that started earlier holds a share no larger than one
// that starts now, and the agents that run at any moment, at most that
// many, never exceed the limit together.
func bandwidthShare(limit *resource.Quantity, agents int) int64 {
	total := kbov1.BytesPerSecond(limit)
	if total == 0 {
		return 0
	}
	return max(total/int64(max(agents, 1)), 1)
}

// backupAgents returns how many agents of a Backup can still run at the
// same time: one for the datastore snapshot and one for the manifest
// export while they have not finished, and the smaller of the volume
// parallelism and the volumes not yet copied.
func backupAgents(backup *kbov1.Backup) int {
	status := &backup.Status
	n := 0
	if status.Etcd != nil && !status.Etcd.Phase.Finished() {
		n++
	}
	if status.Manifests != nil && !status.Manifests.Phase.Finished() {
		n++
	}
	if status.Volumes != nil {
		open := 0
		for i := range status.Volumes.Items {
			if !status.Volumes.Items[i].Phase.Finished() {
				open++
			}
		}
		n += min(open, backup.Spec.Volumes.ParallelismOrDefault())
	}
	return max(n, 1)
}

// restoreVolumeAgents returns how many volume agents of a Restore can
// still run at the same time: the smaller of the parallelism and the
// volumes not yet restored. The object restore never runs beside them:
// its stages come before and after the volumes (docs/design.md §5.5).
func restoreVolumeAgents(restore *kbov1.Restore) int {
	open := 0
	if volumes := restore.Status.Volumes; volumes != nil {
		for i := range volumes.Items {
			if !volumes.Items[i].Phase.Finished() {
				open++
			}
		}
	}
	return max(min(open, restore.Spec.Volumes.ParallelismOrDefault()), 1)
}

// bandwidthAnnotation is the value of kbov1.AnnotationBandwidth: bytes
// per second as a quantity, "25Mi" where that is exact.
func bandwidthAnnotation(bytesPerSecond int64) string {
	return resource.NewQuantity(bytesPerSecond, resource.BinarySI).String()
}
