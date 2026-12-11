package v1alpha1

import (
	"math"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Label and annotation keys kbo sets or reads.
const (
	// LabelManagedBy marks every object kbo creates (value "kbo").
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// LabelComponent names the role of a pod kbo creates: gateway, etcd,
	// manifests, volume-backup, volume-restore or manifests-restore.
	LabelComponent = "app.kubernetes.io/component"
	// LabelBackup carries the name of the Backup a Job works for.
	LabelBackup = GroupName + "/backup"
	// LabelRestore carries the name of a Restore: on the Jobs that work for
	// it and on every object it created or updated.
	LabelRestore = GroupName + "/restore"
	// LabelStorage carries the name of the BackupStorage an object serves.
	LabelStorage = GroupName + "/storage"
	// LabelSchedule carries the name of the BackupSchedule that created a Backup.
	LabelSchedule = GroupName + "/schedule"
	// LabelImported marks a Backup that was found in a storage and not taken
	// by this cluster's operator (value "true").
	LabelImported = GroupName + "/imported"
	// AnnotationExclude on a PersistentVolumeClaim or a Namespace (value
	// "true") leaves its volume data out of every backup.
	AnnotationExclude = GroupName + "/exclude"
	// AnnotationSkipDataDeletion on a Backup (value "true") deletes the
	// object without deleting its data from the storage.
	AnnotationSkipDataDeletion = GroupName + "/skip-data-deletion"
	// AnnotationVolume carries "<namespace>/<claim>" on a volume Job.
	AnnotationVolume = GroupName + "/volume"
	// AnnotationBandwidth on an agent's Job and pod carries the bytes per
	// second the agent may transfer, as a quantity: its share of the run's
	// spec.bandwidth.
	AnnotationBandwidth = GroupName + "/bandwidth"
	// AnnotationPreBackup on a pod holds a shell command (run with
	// "/bin/sh -c" in the pod) that runs before the pod's claims are copied
	// or snapshotted.
	AnnotationPreBackup = GroupName + "/pre-backup"
	// AnnotationPostBackup on a pod holds a shell command that runs after
	// the pod's claims were copied, also when a copy failed; for a claim
	// read from a snapshot, as soon as the snapshot is ready to use.
	AnnotationPostBackup = GroupName + "/post-backup"
	// AnnotationHookContainer on a pod names the container the hooks run
	// in; the first container by default.
	AnnotationHookContainer = GroupName + "/hook-container"
	// AnnotationHookTimeout on a pod bounds each hook command (a duration
	// such as "30s"; 5m by default).
	AnnotationHookTimeout = GroupName + "/hook-timeout"
	// AnnotationHookOnError on a pod says what a failed pre-backup hook
	// does: "Fail" (default) or "Continue".
	AnnotationHookOnError = GroupName + "/hook-on-error"
	// Finalizer is set on kbo objects that own data or pods to clean up.
	Finalizer = GroupName + "/finalizer"
	// ManagedByValue is the value of LabelManagedBy and the field manager name.
	ManagedByValue = "kbo"
	// ComponentVolumeSnapshot is the value of LabelComponent on the
	// VolumeSnapshots and temporary claims of volumes read from a
	// snapshot. They exist only during a run and are never exported.
	ComponentVolumeSnapshot = "volume-snapshot"
)

// Condition types.
const (
	// ConditionReady: a BackupStorage can be used, a BackupSchedule is valid.
	ConditionReady = "Ready"
	// ConditionGatewayUpToDate: the gateway of a BackupStorage runs the pod
	// template of the storage's current spec and of the operator's version.
	// False while a new template waits for the runs that use the storage.
	ConditionGatewayUpToDate = "GatewayUpToDate"
	// ConditionComplete: a Backup or Restore finished and every enabled part succeeded.
	ConditionComplete = "Complete"
	// ConditionFailed: a Backup or Restore finished and at least one part failed.
	ConditionFailed = "Failed"
)

// NamespaceFilter selects namespaces by name.
type NamespaceFilter struct {
	// Namespaces to include. Entries are names or patterns with "*" (for
	// example "team-*"). Empty means every namespace.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	IncludedNamespaces []string `json:"includedNamespaces,omitempty"`

	// Namespaces to leave out, as names or patterns with "*". An exclusion
	// wins over an inclusion.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`
}

// ResourceFilter selects resource types.
type ResourceFilter struct {
	// Resource types to include. An entry is "<resource>.<group>" (for
	// example "deployments.apps"), "<resource>" (that plural name in any
	// group, for example "secrets"), "*.<group>" (every resource of a group)
	// or "*". Empty means every resource type.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	IncludedResources []string `json:"includedResources,omitempty"`

	// Resource types to leave out, in the same notation. An exclusion wins
	// over an inclusion.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	ExcludedResources []string `json:"excludedResources,omitempty"`
}

// ComponentPhase is the state of one part of a Backup or Restore.
// +kubebuilder:validation:Enum=Pending;InProgress;Completed;PartiallyFailed;Failed;Skipped
type ComponentPhase string

const (
	// ComponentPending: not started yet.
	ComponentPending ComponentPhase = "Pending"
	// ComponentInProgress: its Jobs are running.
	ComponentInProgress ComponentPhase = "InProgress"
	// ComponentCompleted: finished without an error.
	ComponentCompleted ComponentPhase = "Completed"
	// ComponentPartiallyFailed: finished, some items failed.
	ComponentPartiallyFailed ComponentPhase = "PartiallyFailed"
	// ComponentFailed: failed.
	ComponentFailed ComponentPhase = "Failed"
	// ComponentSkipped: disabled, or not possible on this cluster (the message says why).
	ComponentSkipped ComponentPhase = "Skipped"
)

// Finished reports whether the phase is final.
func (p ComponentPhase) Finished() bool {
	switch p {
	case ComponentCompleted, ComponentPartiallyFailed, ComponentFailed, ComponentSkipped:
		return true
	}
	return false
}

// StorageReference names a BackupStorage.
type StorageReference struct {
	// Name of the BackupStorage.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
}

// SecretReference names a Secret in the operator namespace.
type SecretReference struct {
	// Name of the Secret in the operator namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// SecretKeyReference names one key of a Secret in the operator namespace.
type SecretKeyReference struct {
	// Name of the Secret in the operator namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key inside the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// isTrue returns *p, or true when p is nil: every switch of the API is
// on by default.
func isTrue(p *bool) bool {
	return p == nil || *p
}

// BytesPerSecond returns a bandwidth in bytes per second, rounded up, and
// at most math.MaxInt64; 0, no limit, when it is unset or not positive.
func BytesPerSecond(q *resource.Quantity) int64 {
	switch {
	case q == nil || q.Sign() <= 0:
		return 0
	case q.CmpInt64(math.MaxInt64) >= 0:
		return math.MaxInt64
	}
	return q.Value()
}

// durationOr returns p.Duration, or def when p is nil.
func durationOr(p *metav1.Duration, def metav1.Duration) metav1.Duration {
	if p == nil {
		return def
	}
	return *p
}
