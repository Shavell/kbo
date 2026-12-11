package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultRestoreTimeout bounds a Restore whose spec.timeout is unset.
const DefaultRestoreTimeout = 6 * time.Hour

// BackupReference names a Backup.
type BackupReference struct {
	// Name of the Backup.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// RestoreSpec describes what is restored from a backup. The spec cannot be
// changed after the Restore was created. The datastore snapshot is never
// restored by the operator: restoring etcd replaces the whole cluster state
// and is done on the control-plane nodes (see the documentation).
type RestoreSpec struct {
	// BackupRef names the Backup to restore from. It must be Completed or
	// PartiallyFailed.
	BackupRef BackupReference `json:"backupRef"`

	// NamespaceFilter selects the namespaces to restore, by their names in
	// the backup. The namespaces kube-system, kube-public and
	// kube-node-lease and the operator namespace are restored only when
	// includedNamespaces names them.
	NamespaceFilter `json:",inline"`

	// NamespaceMapping restores a namespace of the backup under another
	// name: the key is the name in the backup, the value the name in the
	// cluster.
	// +optional
	// +kubebuilder:validation:MaxProperties=256
	NamespaceMapping map[string]string `json:"namespaceMapping,omitempty"`

	// Manifests configures the restore of objects.
	// +optional
	// +kubebuilder:default={}
	Manifests ManifestsRestoreSpec `json:"manifests,omitempty"`

	// Volumes configures the restore of PersistentVolumeClaim contents.
	// +optional
	// +kubebuilder:default={}
	Volumes VolumesRestoreSpec `json:"volumes,omitempty"`

	// Timeout bounds the whole run. Defaults to 6h.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Bandwidth bounds the data that the run's agents receive from the
	// storage gateway, all of them together, in bytes per second: a
	// quantity such as "50Mi", at least 64Ki. It counts the bytes as
	// stored, before decompression. The manifest restore runs on its own
	// and gets the whole limit; a volume agent gets the limit divided by
	// the smaller of volumes.parallelism and the number of volumes not yet
	// restored when it starts. So the agents never exceed the limit
	// together. The annotation kbo.kubebench.io/bandwidth of an agent's
	// Job holds its share. Unset means no limit.
	// +optional
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 65536 : isQuantity(self) && quantity(self).compareTo(quantity('64Ki')) >= 0",message="bandwidth must be at least 64Ki (bytes per second)"
	Bandwidth *resource.Quantity `json:"bandwidth,omitempty"`

	// PriorityClassName is the PriorityClass of the run's agent pods.
	// Defaults to the operator's setting (the chart's
	// agents.priorityClassName), which is none.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PriorityClassName string `json:"priorityClassName,omitempty"`
}

// ClusterResourcesPolicy selects the cluster-scoped objects a Restore applies.
// +kubebuilder:validation:Enum=Auto;All;None
type ClusterResourcesPolicy string

const (
	// ClusterResourcesAuto restores the cluster-scoped objects the selected
	// namespaces need: the Namespace objects, the CustomResourceDefinitions
	// of restored custom resources and statically provisioned
	// PersistentVolumes bound to restored claims.
	ClusterResourcesAuto ClusterResourcesPolicy = "Auto"
	// ClusterResourcesAll restores every cluster-scoped object that passes the resource filter.
	ClusterResourcesAll ClusterResourcesPolicy = "All"
	// ClusterResourcesNone restores only the Namespace objects.
	ClusterResourcesNone ClusterResourcesPolicy = "None"
)

// ExistingResourcePolicy says what a Restore does with an object that exists.
// +kubebuilder:validation:Enum=Skip;Update
type ExistingResourcePolicy string

const (
	// ExistingResourceSkip leaves an existing object untouched.
	ExistingResourceSkip ExistingResourcePolicy = "Skip"
	// ExistingResourceUpdate applies the backed-up object over the existing one.
	ExistingResourceUpdate ExistingResourcePolicy = "Update"
)

// ManifestsRestoreSpec configures the restore of objects.
type ManifestsRestoreSpec struct {
	// Enabled restores objects from the backup's manifests.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	ResourceFilter `json:",inline"`

	// LabelSelector limits the restore to objects with matching labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// ClusterResources selects the cluster-scoped objects to restore.
	// +optional
	// +kubebuilder:default=Auto
	ClusterResources ClusterResourcesPolicy `json:"clusterResources,omitempty"`

	// ExistingResourcePolicy says what happens to an object that already
	// exists in the cluster.
	// +optional
	// +kubebuilder:default=Skip
	ExistingResourcePolicy ExistingResourcePolicy `json:"existingResourcePolicy,omitempty"`

	// Resources of the pods that restore the objects. Defaults to the
	// operator's settings (the chart's agents.resources).
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// VolumesRestoreSpec configures the restore of PersistentVolumeClaim contents.
type VolumesRestoreSpec struct {
	// Enabled restores volume data. The claims are created from the
	// backup's manifests first (or must exist), then filled, and only then
	// are workloads restored.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// Overwrite allows restoring into a volume that already holds files:
	// files of the backup replace files with the same path, other files
	// stay. Without it a volume that is not empty is skipped.
	// +optional
	Overwrite bool `json:"overwrite,omitempty"`

	// Parallelism is the number of volumes restored at the same time.
	// +optional
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32
	Parallelism *int32 `json:"parallelism,omitempty"`

	// RunAs selects the identity of the pods that write the volumes.
	// +optional
	// +kubebuilder:default=Auto
	RunAs VolumeRunAs `json:"runAs,omitempty"`

	// Resources of the pods that write the volumes. Defaults to the
	// operator's settings (the chart's agents.resources).
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// RestorePhase is the state of a Restore.
// +kubebuilder:validation:Enum=Pending;InProgress;Completed;PartiallyFailed;Failed
type RestorePhase string

const (
	// RestorePending: accepted, waiting for its backup or storage.
	RestorePending RestorePhase = "Pending"
	// RestoreInProgress: its Jobs are running.
	RestoreInProgress RestorePhase = "InProgress"
	// RestoreCompleted: everything selected was restored.
	RestoreCompleted RestorePhase = "Completed"
	// RestorePartiallyFailed: finished, some objects or volumes failed.
	RestorePartiallyFailed RestorePhase = "PartiallyFailed"
	// RestoreFailed: the restore could not run.
	RestoreFailed RestorePhase = "Failed"
)

// Finished reports whether the phase is final.
func (p RestorePhase) Finished() bool {
	switch p {
	case RestoreCompleted, RestorePartiallyFailed, RestoreFailed:
		return true
	}
	return false
}

// ManifestsRestoreStatus is the result of restoring objects.
type ManifestsRestoreStatus struct {
	// Phase of the object restore.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped part.
	// +optional
	Message string `json:"message,omitempty"`

	// Stage is the step the object restore is at: "pre-volumes" (namespaces,
	// CustomResourceDefinitions and claims), "volumes" (waiting for the
	// volume data), "post-volumes" (everything else) or "all".
	// +optional
	Stage string `json:"stage,omitempty"`

	// Created is the number of objects created.
	// +optional
	Created int32 `json:"created,omitempty"`

	// Updated is the number of existing objects updated.
	// +optional
	Updated int32 `json:"updated,omitempty"`

	// Skipped is the number of objects left out because they exist.
	// +optional
	Skipped int32 `json:"skipped,omitempty"`

	// Failed is the number of objects the API server refused.
	// +optional
	Failed int32 `json:"failed,omitempty"`
}

// VolumeRestoreStatus is the result of restoring one PersistentVolumeClaim.
type VolumeRestoreStatus struct {
	// Namespace of the PersistentVolumeClaim in the cluster.
	Namespace string `json:"namespace"`

	// Name of the PersistentVolumeClaim.
	Name string `json:"name"`

	// SourceNamespace is the namespace of the claim in the backup when it
	// differs from Namespace.
	// +optional
	SourceNamespace string `json:"sourceNamespace,omitempty"`

	// Phase of the volume restore.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped volume.
	// +optional
	Message string `json:"message,omitempty"`

	// Node the volume was written on.
	// +optional
	Node string `json:"node,omitempty"`

	// Files is the number of files, directories and links restored.
	// +optional
	Files int64 `json:"files,omitempty"`

	// Bytes is the size of the restored file contents.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`

	// Warnings is the number of attributes that could not be restored.
	// +optional
	Warnings int32 `json:"warnings,omitempty"`
}

// VolumesRestoreStatus is the result of the volume restores.
type VolumesRestoreStatus struct {
	// Phase of the volume restores as a whole.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped part.
	// +optional
	Message string `json:"message,omitempty"`

	// Total is the number of selected volumes.
	// +optional
	Total int32 `json:"total,omitempty"`

	// Completed is the number of volumes restored.
	// +optional
	Completed int32 `json:"completed,omitempty"`

	// Failed is the number of volumes whose restore failed.
	// +optional
	Failed int32 `json:"failed,omitempty"`

	// Skipped is the number of volumes left out (the message of each item says why).
	// +optional
	Skipped int32 `json:"skipped,omitempty"`

	// Items lists the selected volumes.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	Items []VolumeRestoreStatus `json:"items,omitempty"`
}

// RestoreStatus is the observed state of a Restore.
type RestoreStatus struct {
	// ObservedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase of the restore.
	// +optional
	Phase RestorePhase `json:"phase,omitempty"`

	// Message explains a failure or the reason the restore waits.
	// +optional
	Message string `json:"message,omitempty"`

	// StartTime is when the run started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is when the run finished.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// Warnings is the number of problems that did not fail the restore.
	// +optional
	Warnings int32 `json:"warnings,omitempty"`

	// Manifests is the result of restoring objects.
	// +optional
	Manifests *ManifestsRestoreStatus `json:"manifests,omitempty"`

	// Volumes is the result of restoring volume data.
	// +optional
	Volumes *VolumesRestoreStatus `json:"volumes,omitempty"`

	// Conditions: Complete and Failed.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// Restore restores objects and volume data from a Backup into the cluster:
// first namespaces, CustomResourceDefinitions and PersistentVolumeClaims,
// then the contents of the volumes, then everything else.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
// +kubebuilder:resource:scope=Cluster,shortName=kbr,categories=kbo
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.spec.backupRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Started",type=date,JSONPath=`.status.startTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Manifests",type=string,JSONPath=`.status.manifests.phase`,priority=1
// +kubebuilder:printcolumn:name="Volumes",type=string,JSONPath=`.status.volumes.phase`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type Restore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec cannot be changed after the Restore was created"
	Spec   RestoreSpec   `json:"spec"`
	Status RestoreStatus `json:"status,omitempty"`
}

// RestoreList is a list of Restore objects.
// +kubebuilder:object:root=true
type RestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Restore `json:"items"`
}

// ManifestsEnabled reports whether objects are restored.
func (s *RestoreSpec) ManifestsEnabled() bool { return isTrue(s.Manifests.Enabled) }

// VolumesEnabled reports whether volume data is restored.
func (s *RestoreSpec) VolumesEnabled() bool { return isTrue(s.Volumes.Enabled) }

// TimeoutOrDefault returns the bound of the whole run.
func (s *RestoreSpec) TimeoutOrDefault() time.Duration {
	return durationOr(s.Timeout, metav1.Duration{Duration: DefaultRestoreTimeout}).Duration
}

// ClusterResourcesOrDefault returns the configured policy, Auto when unset.
func (s *ManifestsRestoreSpec) ClusterResourcesOrDefault() ClusterResourcesPolicy {
	if s.ClusterResources == "" {
		return ClusterResourcesAuto
	}
	return s.ClusterResources
}

// ExistingResourcePolicyOrDefault returns the configured policy, Skip when unset.
func (s *ManifestsRestoreSpec) ExistingResourcePolicyOrDefault() ExistingResourcePolicy {
	if s.ExistingResourcePolicy == "" {
		return ExistingResourceSkip
	}
	return s.ExistingResourcePolicy
}

// ParallelismOrDefault returns the number of volumes restored at once.
func (s *VolumesRestoreSpec) ParallelismOrDefault() int {
	if s.Parallelism == nil || *s.Parallelism < 1 {
		return DefaultVolumeParallelism
	}
	return int(*s.Parallelism)
}

// RunAsOrDefault returns the configured identity selection, Auto when unset.
func (s *VolumesRestoreSpec) RunAsOrDefault() VolumeRunAs {
	if s.RunAs == "" {
		return VolumeRunAsAuto
	}
	return s.RunAs
}
