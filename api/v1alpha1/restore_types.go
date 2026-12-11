package v1alpha1

import (
	"slices"
	"strings"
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

	// IncludedObjects restores only these objects of the backup, with what
	// they cannot exist without (their Namespace, the
	// CustomResourceDefinition of a custom resource, the statically
	// provisioned PersistentVolume of a claim). The namespace filter, the
	// resource filter and the label selector still apply: a named object
	// they leave out is not restored, and the report says so. A named
	// object the backup does not hold counts as failed. Naming an object
	// of kube-system, kube-public, kube-node-lease or the operator
	// namespace restores it like naming the namespace in
	// includedNamespaces; naming one of kbo's own objects (a
	// BackupSchedule, a BackupStorage) restores it like naming its type in
	// includedResources, for that object alone. Empty restores every
	// selected object.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=1024
	IncludedObjects []ObjectReference `json:"includedObjects,omitempty"`
}

// ObjectReference names one object of a backup.
type ObjectReference struct {
	// Group is the API group of the object, for example "apps"; "core"
	// names the core group. Empty matches the kind in any group.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Group string `json:"group,omitempty"`

	// Kind of the object, for example Deployment. The case does not matter.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*$`
	Kind string `json:"kind"`

	// Namespace of the object in the backup, before the namespace mapping;
	// empty for a cluster-scoped object.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace,omitempty"`

	// Name of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// String names the object in messages, for example "Deployment.apps
// shop/web" or "Namespace shop".
func (o ObjectReference) String() string {
	kind := o.Kind
	if o.Group != "" {
		kind += "." + o.Group
	}
	if o.Namespace != "" {
		return kind + " " + o.Namespace + "/" + o.Name
	}
	return kind + " " + o.Name
}

// CoreGroup is how an ObjectReference names the core API group, whose
// name is empty.
const CoreGroup = "core"

// VolumesRestoreSpec configures the restore of PersistentVolumeClaim contents.
// +kubebuilder:validation:XValidation:rule="!has(self.items) || size(self.items) == 0 || !has(self.enabled) || self.enabled",message="items need volume restores enabled"
type VolumesRestoreSpec struct {
	// Enabled restores volume data. The claims are created from the
	// backup's manifests first (or must exist), then filled, and only then
	// are workloads restored.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// Overwrite allows restoring into a volume that already holds files:
	// files of the backup replace files with the same path, other files
	// stay. Without it a volume that is not empty is skipped; a restore of
	// some paths (items[].paths) restores what is missing and leaves every
	// file, link and directory that exists as it is.
	// +optional
	Overwrite bool `json:"overwrite,omitempty"`

	// Items restores only these claims of the backup, each whole or only
	// some of its paths, into its own claim or into another one. Empty
	// restores every completed volume of the selected namespaces, or with
	// manifests.includedObjects the volumes of the claims named there.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(x, self.exists_one(y, y.__namespace__ == x.__namespace__ && (has(y.targetClaim) ? y.targetClaim : y.claim) == (has(x.targetClaim) ? x.targetClaim : x.claim)))",message="two items restore into the same claim"
	Items []VolumeRestoreItem `json:"items,omitempty"`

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

// VolumeRestoreItem selects one claim of the backup to restore: the whole
// volume or some of its paths, into the claim of the same name or into
// another claim, at its root or below a directory.
type VolumeRestoreItem struct {
	// Namespace of the claim in the backup. The target claim is in the
	// namespace namespaceMapping maps it to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`

	// Claim is the name of the PersistentVolumeClaim in the backup.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Claim string `json:"claim"`

	// Paths restores only these paths of the volume: a path names a file,
	// a link or a directory with everything below it, relative to the
	// root of the volume ("data/db" or "/data/db"; no "*" patterns).
	// Directories on the way that the target lacks are created; those it
	// has are left as they are. A path the backup does not hold fails the
	// volume before anything is written. Empty restores the whole volume.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	Paths []VolumePath `json:"paths,omitempty"`

	// TargetClaim restores into this existing claim instead of the claim
	// of the same name, for example to compare the files of the backup
	// with the live ones before overwriting them.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	TargetClaim string `json:"targetClaim,omitempty"`

	// TargetPath restores below this directory of the target claim
	// instead of its root; it is created when it is missing. A restore of
	// the whole volume needs it empty unless overwrite is set.
	// +optional
	TargetPath VolumePath `json:"targetPath,omitempty"`
}

// VolumePath is a path inside a volume, relative to its root: elements
// separated by "/", none of them empty, "." or "..". A leading or trailing
// "/" is allowed and ignored.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=4096
// +kubebuilder:validation:XValidation:rule="self != '/' && !self.contains('//') && !self.matches('(^|/)[.][.]?(/|$)')",message="a path names an entry below the root of the volume: no empty, \".\" or \"..\" elements"
type VolumePath string

// TargetClaimOrDefault returns the claim an item restores into, before the
// namespace mapping.
func (i *VolumeRestoreItem) TargetClaimOrDefault() string {
	if i.TargetClaim != "" {
		return i.TargetClaim
	}
	return i.Claim
}

// Selective reports whether the item restores less than the whole volume
// into the root of its target.
func (i *VolumeRestoreItem) Selective() bool {
	return len(i.Paths) > 0 || i.TargetPath != ""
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

	// Message explains a failed or skipped part, or the warnings of one
	// that failed nothing (a report that could not be written).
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

	// Skipped is the number of objects left out because they exist, and of
	// objects includedObjects names that a filter leaves out (the report
	// says which).
	// +optional
	Skipped int32 `json:"skipped,omitempty"`

	// Failed is the number of objects the API server refused, and of
	// objects includedObjects names that the backup does not hold.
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

	// SourceClaim is the name of the claim in the backup when it differs
	// from Name (spec.volumes.items[].targetClaim).
	// +optional
	SourceClaim string `json:"sourceClaim,omitempty"`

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

	// SkippedFiles is the number of files, directories and links of a
	// restore of some paths that were left as they were because they exist
	// and overwrite is not set.
	// +optional
	SkippedFiles int64 `json:"skippedFiles,omitempty"`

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

	// Message explains a failure or the reason the restore waits; for a
	// restore that failed nothing, its warnings.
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

// NamesObjectsOf reports whether the spec names the objects of a namespace
// of the backup itself: the namespace in includedNamespaces, or an object
// of it (or its Namespace object) in manifests.includedObjects. The system
// namespaces and the operator's are restored only when named.
func (s *RestoreSpec) NamesObjectsOf(namespace string) bool {
	if slices.Contains(s.IncludedNamespaces, namespace) {
		return true
	}
	for _, o := range s.Manifests.IncludedObjects {
		if o.Namespace == namespace || (o.Namespace == "" && strings.EqualFold(o.Kind, "Namespace") && o.Name == namespace) {
			return true
		}
	}
	return false
}

// NamesVolumesOf reports whether the spec names the volumes of a namespace
// of the backup itself: the namespace in includedNamespaces, a claim of it
// in volumes.items or, without items, in manifests.includedObjects.
func (s *RestoreSpec) NamesVolumesOf(namespace string) bool {
	if slices.Contains(s.IncludedNamespaces, namespace) {
		return true
	}
	if len(s.Volumes.Items) > 0 {
		return slices.ContainsFunc(s.Volumes.Items, func(v VolumeRestoreItem) bool { return v.Namespace == namespace })
	}
	return slices.ContainsFunc(s.Manifests.IncludedObjects, func(o ObjectReference) bool {
		return o.Namespace == namespace && s.Manifests.NamesClaim(namespace, o.Name)
	})
}

// NamesClaim reports whether manifests.includedObjects names the
// PersistentVolumeClaim namespace/name of the backup.
func (s *ManifestsRestoreSpec) NamesClaim(namespace, name string) bool {
	for _, o := range s.IncludedObjects {
		if o.Namespace == namespace && o.Name == name && strings.EqualFold(o.Kind, "PersistentVolumeClaim") &&
			(o.Group == "" || o.Group == CoreGroup) {
			return true
		}
	}
	return false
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
