package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Defaults of a Backup.
const (
	// DefaultBackupTimeout bounds a Backup whose spec.timeout is unset.
	DefaultBackupTimeout = 6 * time.Hour
	// DefaultVolumeParallelism is the number of volumes copied at once.
	DefaultVolumeParallelism = 2
)

// BackupSpec describes what one backup run stores and where. The spec
// cannot be changed after the Backup was created.
type BackupSpec struct {
	// StorageRef names the BackupStorage that receives the backup.
	StorageRef StorageReference `json:"storageRef"`

	// Etcd configures the snapshot of the cluster datastore: etcd, or the
	// SQLite database of a single-server k3s cluster.
	// +optional
	// +kubebuilder:default={}
	Etcd EtcdBackupSpec `json:"etcd,omitempty"`

	// Applications limits the manifests and volumes parts to the closure
	// of these applications: each entry is a workload or a Helm release,
	// and its closure is the object with what it needs to run (its
	// ConfigMaps, Secrets, ServiceAccount and RBAC, claims, Services and
	// routes, autoscalers, disruption budgets and network policies; for a
	// release every object of the release and its storage Secrets). The
	// filters of spec.manifests and spec.volumes still apply to the
	// objects and claims of the closure. A missing application fails the
	// part. The datastore snapshot is not limited by it: an application
	// backup normally sets etcd.enabled to false. Empty means no limit.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Applications []Application `json:"applications,omitempty"`

	// Manifests configures the export of the cluster's objects as YAML files.
	// +optional
	// +kubebuilder:default={}
	Manifests ManifestsBackupSpec `json:"manifests,omitempty"`

	// Volumes configures the file-level copy of PersistentVolumeClaim contents.
	// +optional
	// +kubebuilder:default={}
	Volumes VolumesBackupSpec `json:"volumes,omitempty"`

	// TTL is how long the backup is kept, counted from its start. When it
	// expires the Backup object is deleted, and with it the stored data
	// (see deletionPolicy). Unset means no expiry. Backups of a
	// BackupSchedule are usually pruned by its retention instead.
	// +optional
	TTL *metav1.Duration `json:"ttl,omitempty"`

	// Timeout bounds the whole run; Jobs still running then are stopped and
	// the backup fails. Defaults to 6h.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// DeletionPolicy says what happens to the stored data when the Backup
	// object is deleted: Delete (default) removes it from the storage,
	// Retain keeps it. Retained data is imported again as a Backup at the
	// next scan of the storage.
	// +optional
	// +kubebuilder:default=Delete
	DeletionPolicy DeletionPolicy `json:"deletionPolicy,omitempty"`

	// Bandwidth bounds the data that the run's agents send to and receive
	// from the storage gateway, all of them together, in bytes per second:
	// a quantity such as "50Mi", at least 64Ki. It counts the bytes as
	// stored, after compression. Each agent gets an equal share when it
	// starts: the limit divided by the number of the run's agents that can
	// still run at the same time, that is one for the datastore snapshot
	// and one for the manifest export while they have not finished, and
	// the smaller of volumes.parallelism and the number of volumes not yet
	// copied. So the agents never exceed the limit together, and an agent
	// that starts when fewer can run beside it gets a larger share. The
	// annotation kbo.kubebench.io/bandwidth of an agent's Job holds its
	// share. Unset means no limit.
	// +optional
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 65536 : isQuantity(self) && quantity(self).compareTo(quantity('64Ki')) >= 0",message="bandwidth must be at least 64Ki (bytes per second)"
	Bandwidth *resource.Quantity `json:"bandwidth,omitempty"`

	// PriorityClassName is the PriorityClass of the run's agent pods.
	// Defaults to the operator's setting (the chart's
	// agents.priorityClassName), which is none.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// Compression selects the zstd level of the stored data, a trade of
	// CPU time for size: Fastest, Default, Better (about twice the CPU
	// time of Default) or Best (several times more). Unset means Default.
	// Every level is read by every version of kbo and by zstd.
	// +optional
	Compression CompressionLevel `json:"compression,omitempty"`
}

// CompressionLevel selects how hard stored data is compressed.
// +kubebuilder:validation:Enum=Fastest;Default;Better;Best
type CompressionLevel string

const (
	// CompressionFastest is the fastest level, about zstd level 1.
	CompressionFastest CompressionLevel = "Fastest"
	// CompressionDefault is about zstd level 3.
	CompressionDefault CompressionLevel = "Default"
	// CompressionBetter is about zstd level 7.
	CompressionBetter CompressionLevel = "Better"
	// CompressionBest is about zstd level 11.
	CompressionBest CompressionLevel = "Best"
)

// DeletionPolicy says what happens to stored data when a Backup is deleted.
// +kubebuilder:validation:Enum=Delete;Retain
type DeletionPolicy string

const (
	// DeletionPolicyDelete removes the stored data with the Backup object.
	DeletionPolicyDelete DeletionPolicy = "Delete"
	// DeletionPolicyRetain keeps the stored data.
	DeletionPolicyRetain DeletionPolicy = "Retain"
)

// EtcdDistribution says where the cluster datastore is found.
// +kubebuilder:validation:Enum=Auto;K3s;RKE2;Kubeadm;External
type EtcdDistribution string

const (
	// EtcdAuto detects the distribution from the cluster's nodes.
	EtcdAuto EtcdDistribution = "Auto"
	// EtcdK3s: embedded etcd or the SQLite database of a k3s server.
	EtcdK3s EtcdDistribution = "K3s"
	// EtcdRKE2: the etcd of an RKE2 server.
	EtcdRKE2 EtcdDistribution = "RKE2"
	// EtcdKubeadm: the etcd static pod of a kubeadm control plane.
	EtcdKubeadm EtcdDistribution = "Kubeadm"
	// EtcdExternal: an etcd reached over the network with the endpoints
	// and client certificate given in the spec.
	EtcdExternal EtcdDistribution = "External"
)

// EtcdBackupSpec configures the snapshot of the cluster datastore.
// +kubebuilder:validation:XValidation:rule="!has(self.distribution) || self.distribution != 'External' || (has(self.endpoints) && size(self.endpoints) > 0)",message="endpoints are required when distribution is External"
// +kubebuilder:validation:XValidation:rule="!has(self.endpoints) || size(self.endpoints) == 0 || (has(self.distribution) && self.distribution == 'External')",message="endpoints are only used when distribution is External"
type EtcdBackupSpec struct {
	// Enabled includes the datastore snapshot in the backup.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// Distribution says where the datastore is found. Auto detects k3s,
	// RKE2 and kubeadm control planes; on a cluster whose control plane is
	// not reachable (a managed service) the snapshot is skipped with a
	// warning. With any other value a datastore that cannot be reached
	// fails the backup.
	// +optional
	// +kubebuilder:default=Auto
	Distribution EtcdDistribution `json:"distribution,omitempty"`

	// NodeSelector picks the control-plane nodes the snapshot pod may run
	// on. Defaults to the control-plane label of the distribution.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Endpoints of the etcd members, for example
	// ["https://10.0.0.10:2379"]. Only with distribution External.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Endpoints []string `json:"endpoints,omitempty"`

	// TLSSecretRef names a Secret in the operator namespace with the keys
	// "ca.crt", "tls.crt" and "tls.key" used to reach the endpoints. Only
	// with distribution External.
	// +optional
	TLSSecretRef *SecretReference `json:"tlsSecretRef,omitempty"`

	// Resources of the pod that takes the snapshot. Defaults to the
	// operator's settings (the chart's agents.resources).
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// ManifestsBackupSpec configures the export of the cluster's objects.
type ManifestsBackupSpec struct {
	// Enabled includes the manifests in the backup.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	NamespaceFilter `json:",inline"`
	ResourceFilter  `json:",inline"`

	// LabelSelector limits the export to objects with matching labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// IncludeClusterResources exports cluster-scoped objects (namespaces,
	// CustomResourceDefinitions, ClusterRoles, StorageClasses,
	// PersistentVolumes and so on) as well.
	// +optional
	// +kubebuilder:default=true
	IncludeClusterResources *bool `json:"includeClusterResources,omitempty"`

	// Cleanup configures how exported objects are cleaned.
	// +optional
	// +kubebuilder:default={}
	Cleanup ManifestCleanupSpec `json:"cleanup,omitempty"`

	// Resources of the pod that exports the manifests. Defaults to the
	// operator's settings (the chart's agents.resources).
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// ManifestCleanupSpec configures how exported objects are cleaned so that
// they can be applied again, to this or another cluster.
type ManifestCleanupSpec struct {
	// Enabled removes the fields the API server and controllers fill in:
	// metadata such as uid, resourceVersion, creationTimestamp and
	// managedFields, owner references, the status, bookkeeping annotations,
	// allocated addresses of Services, node assignments and the like. Set
	// it to false to store objects exactly as the API returns them.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// KeepStatus keeps the status of every object.
	// +optional
	KeepStatus bool `json:"keepStatus,omitempty"`

	// RemoveAnnotations lists more annotation keys to remove. An entry that
	// ends with "*" matches every key with that prefix, for example
	// "example.com/*".
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=128
	RemoveAnnotations []string `json:"removeAnnotations,omitempty"`

	// RemoveLabels lists more label keys to remove, with the same notation.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=128
	RemoveLabels []string `json:"removeLabels,omitempty"`
}

// VolumeRunAs selects the identity of the pods that read or write volume data.
// +kubebuilder:validation:Enum=Auto;Root;Workload
type VolumeRunAs string

const (
	// VolumeRunAsAuto uses Root, and Workload in namespaces that enforce
	// the restricted Pod Security level.
	VolumeRunAsAuto VolumeRunAs = "Auto"
	// VolumeRunAsRoot runs as root with only the capabilities needed to
	// read (or, for a restore, write and chown) every file.
	VolumeRunAsRoot VolumeRunAs = "Root"
	// VolumeRunAsWorkload runs with the user, groups and SELinux options of
	// the pod that uses the volume; it reads what the workload can read.
	VolumeRunAsWorkload VolumeRunAs = "Workload"
)

// VolumesBackupSpec configures the copy of PersistentVolumeClaim contents.
type VolumesBackupSpec struct {
	// Enabled includes volume data in the backup.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	NamespaceFilter `json:",inline"`

	// LabelSelector limits the copy to PersistentVolumeClaims with matching labels.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Parallelism is the number of volumes copied at the same time.
	// +optional
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32
	Parallelism *int32 `json:"parallelism,omitempty"`

	// RunAs selects the identity of the pods that read the volumes.
	// +optional
	// +kubebuilder:default=Auto
	RunAs VolumeRunAs `json:"runAs,omitempty"`

	// Resources of the pods that read the volumes. Defaults to the
	// operator's settings (the chart's agents.resources).
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Hooks configures the commands that pods using the selected claims
	// declare with the annotations kbo.kubebench.io/pre-backup and
	// kbo.kubebench.io/post-backup.
	// +optional
	// +kubebuilder:default={}
	Hooks VolumeHooksSpec `json:"hooks,omitempty"`

	// Snapshot selects how a volume is read. IfAvailable (default) takes a
	// CSI VolumeSnapshot of the claim, reads a temporary claim restored
	// from it and deletes both afterwards; a claim that cannot be
	// snapshotted (not a CSI volume, the VolumeSnapshot API not served, no
	// VolumeSnapshotClass for its driver) is read live, as with Never.
	// Always fails such a volume instead. Never reads every claim live,
	// mounted next to the workload.
	// +optional
	// +kubebuilder:default=IfAvailable
	Snapshot VolumeSnapshotMode `json:"snapshot,omitempty"`

	// SnapshotClassName names the VolumeSnapshotClass of the snapshots. Its
	// driver must be the claim's CSI driver; a claim of another driver
	// cannot be snapshotted. Unset picks, per claim, the class of the
	// claim's driver annotated as the default, else the first one by name.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	SnapshotClassName string `json:"snapshotClassName,omitempty"`

	// Incremental configures incremental copies, which store only what
	// changed since an earlier copy of the same claim.
	// +optional
	// +kubebuilder:default={}
	Incremental VolumeIncrementalSpec `json:"incremental,omitempty"`
}

// DefaultFullEvery is how many copies of a volume a chain of incremental
// copies holds at most (the full copy included) when fullEvery is unset.
const DefaultFullEvery = 7

// VolumeIncrementalSpec configures incremental volume copies.
type VolumeIncrementalSpec struct {
	// Mode selects how volumes are copied. Never (default) copies every
	// volume in full. Auto copies a volume incrementally when an earlier
	// copy of the same claim can be its parent: the newest restorable
	// Backup in the same storage (made by the same schedule, or for a
	// Backup of no schedule by no schedule; not imported) whose copy of the
	// claim completed, was made of the same claim (UID and
	// PersistentVolume) and has a file index; and its chain is shorter
	// than fullEvery. Otherwise the volume is copied in full.
	// +optional
	// +kubebuilder:default=Never
	Mode VolumeIncrementalMode `json:"mode,omitempty"`

	// ChangeDetection selects how an unchanged file is recognized.
	// Metadata (default): size, modification time, mode, owner and
	// extended attributes match the parent's, and so do the change time and
	// the inode number; a file whose change time or inode differs is read
	// and compared by checksum. Content: every file whose metadata matches
	// is read and compared by checksum, which reads the whole volume.
	// +optional
	// +kubebuilder:default=Metadata
	ChangeDetection ChangeDetection `json:"changeDetection,omitempty"`

	// FullEvery bounds a chain: a volume whose newest copy is the
	// (fullEvery-1)th incremental copy after a full one is copied in full
	// again, so that a restore reads at most fullEvery copies. A
	// BackupSchedule sets it from its own spec.fullEvery. Defaults to 7.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	FullEvery *int32 `json:"fullEvery,omitempty"`
}

// VolumeIncrementalMode says whether volumes are copied incrementally.
// +kubebuilder:validation:Enum=Never;Auto
type VolumeIncrementalMode string

const (
	// IncrementalNever copies every volume in full.
	IncrementalNever VolumeIncrementalMode = "Never"
	// IncrementalAuto copies a volume incrementally when it has a parent.
	IncrementalAuto VolumeIncrementalMode = "Auto"
)

// ChangeDetection says how an incremental copy recognizes unchanged files.
// +kubebuilder:validation:Enum=Metadata;Content
type ChangeDetection string

const (
	// ChangeDetectionMetadata compares metadata, and checksums where the
	// change time or inode differs.
	ChangeDetectionMetadata ChangeDetection = "Metadata"
	// ChangeDetectionContent compares the checksum of every file.
	ChangeDetectionContent ChangeDetection = "Content"
)

// VolumeCopyType says whether a volume copy is full or incremental.
// +kubebuilder:validation:Enum=Full;Incremental
type VolumeCopyType string

const (
	// VolumeCopyFull holds the whole tree.
	VolumeCopyFull VolumeCopyType = "Full"
	// VolumeCopyIncremental holds what changed since its parent.
	VolumeCopyIncremental VolumeCopyType = "Incremental"
)

// VolumeHooksSpec configures the application hooks of a run.
type VolumeHooksSpec struct {
	// Enabled runs the hooks that workload pods declare in their
	// annotations: a pre-backup command before their claims are copied or
	// snapshotted and a post-backup command after (for a claim read from a
	// snapshot, as soon as the snapshot is ready to use). false copies the
	// volumes without them.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`
}

// VolumeSnapshotMode says whether volumes are read from a CSI snapshot.
// +kubebuilder:validation:Enum=Never;IfAvailable;Always
type VolumeSnapshotMode string

const (
	// VolumeSnapshotNever reads every claim live.
	VolumeSnapshotNever VolumeSnapshotMode = "Never"
	// VolumeSnapshotIfAvailable reads a snapshot where one can be taken and
	// the live claim elsewhere.
	VolumeSnapshotIfAvailable VolumeSnapshotMode = "IfAvailable"
	// VolumeSnapshotAlways reads a snapshot of every claim and fails a
	// claim that cannot be snapshotted.
	VolumeSnapshotAlways VolumeSnapshotMode = "Always"
)

// VolumeBackupMethod says how a volume was read.
// +kubebuilder:validation:Enum=Snapshot;Live
type VolumeBackupMethod string

const (
	// VolumeMethodSnapshot: from a claim restored from a CSI VolumeSnapshot.
	VolumeMethodSnapshot VolumeBackupMethod = "Snapshot"
	// VolumeMethodLive: from the claim itself, while the workload may write.
	VolumeMethodLive VolumeBackupMethod = "Live"
)

// BackupPhase is the state of a Backup.
// +kubebuilder:validation:Enum=Pending;InProgress;Completed;PartiallyFailed;Failed;Deleting
type BackupPhase string

const (
	// BackupPending: accepted, waiting for its storage or for its turn.
	BackupPending BackupPhase = "Pending"
	// BackupInProgress: its Jobs are running.
	BackupInProgress BackupPhase = "InProgress"
	// BackupCompleted: every enabled part succeeded; the backup can be restored.
	BackupCompleted BackupPhase = "Completed"
	// BackupPartiallyFailed: stored and restorable, but at least one part or volume failed.
	BackupPartiallyFailed BackupPhase = "PartiallyFailed"
	// BackupFailed: nothing usable was stored.
	BackupFailed BackupPhase = "Failed"
	// BackupDeleting: the stored data is being removed.
	BackupDeleting BackupPhase = "Deleting"
)

// Finished reports whether the phase is final.
func (p BackupPhase) Finished() bool {
	switch p {
	case BackupCompleted, BackupPartiallyFailed, BackupFailed:
		return true
	}
	return false
}

// Restorable reports whether a backup in this phase has an index in the storage.
func (p BackupPhase) Restorable() bool {
	return p == BackupCompleted || p == BackupPartiallyFailed
}

// Datastore names the kind of cluster datastore a snapshot was taken from.
// +kubebuilder:validation:Enum=Etcd;SQLite
type Datastore string

const (
	// DatastoreEtcd is an etcd snapshot.
	DatastoreEtcd Datastore = "Etcd"
	// DatastoreSQLite is a copy of the SQLite database of a k3s server.
	DatastoreSQLite Datastore = "SQLite"
)

// ClusterInfo describes the cluster a backup was taken from.
type ClusterInfo struct {
	// UID is the UID of the kube-system namespace, which identifies a cluster.
	// +optional
	UID string `json:"uid,omitempty"`

	// KubernetesVersion is the version of the API server.
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// Distribution is the detected Kubernetes distribution, when known:
	// k3s, rke2 or kubeadm.
	// +optional
	Distribution string `json:"distribution,omitempty"`
}

// EtcdBackupStatus is the result of the datastore snapshot.
type EtcdBackupStatus struct {
	// Phase of the snapshot.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped snapshot.
	// +optional
	Message string `json:"message,omitempty"`

	// Datastore is the kind of datastore the snapshot was taken from.
	// +optional
	Datastore Datastore `json:"datastore,omitempty"`

	// Version of the datastore, for example the etcd server version.
	// +optional
	Version string `json:"version,omitempty"`

	// Node the snapshot was taken on.
	// +optional
	Node string `json:"node,omitempty"`

	// SnapshotBytes is the size of the snapshot before compression.
	// +optional
	SnapshotBytes int64 `json:"snapshotBytes,omitempty"`

	// StoredBytes is the size of the snapshot in the storage.
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`
}

// ManifestsBackupStatus is the result of the manifest export.
type ManifestsBackupStatus struct {
	// Phase of the export.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped export.
	// +optional
	Message string `json:"message,omitempty"`

	// Objects is the number of exported objects.
	// +optional
	Objects int32 `json:"objects,omitempty"`

	// Namespaces is the number of namespaces with exported objects.
	// +optional
	Namespaces int32 `json:"namespaces,omitempty"`

	// ResourceTypes is the number of resource types with exported objects.
	// +optional
	ResourceTypes int32 `json:"resourceTypes,omitempty"`

	// StoredBytes is the size of the archive in the storage.
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`

	// Warnings is the number of resource types that could not be read.
	// +optional
	Warnings int32 `json:"warnings,omitempty"`
}

// VolumeBackupStatus is the result of copying one PersistentVolumeClaim.
type VolumeBackupStatus struct {
	// Namespace of the PersistentVolumeClaim.
	Namespace string `json:"namespace"`

	// Name of the PersistentVolumeClaim.
	Name string `json:"name"`

	// Phase of the copy.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped volume.
	// +optional
	Message string `json:"message,omitempty"`

	// Method says how the volume is read: Snapshot or Live. It is set when
	// the copy starts.
	// +optional
	Method VolumeBackupMethod `json:"method,omitempty"`

	// Node the volume was read on.
	// +optional
	Node string `json:"node,omitempty"`

	// Files is the number of files, directories and links in the archive.
	// +optional
	Files int64 `json:"files,omitempty"`

	// Bytes is the size of the file contents before compression.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`

	// StoredBytes is the size of the archive in the storage.
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`

	// Warnings is the number of files that could not be read completely.
	// +optional
	Warnings int32 `json:"warnings,omitempty"`

	// ClaimUID and VolumeName identify the claim that was copied: its UID
	// and its PersistentVolume. A claim created again under the same name
	// starts a new chain with a full copy.
	// +optional
	ClaimUID string `json:"claimUID,omitempty"`
	// +optional
	VolumeName string `json:"volumeName,omitempty"`

	// Type says whether the copy is Full or Incremental. It is planned when
	// the run starts and final when the copy completed; a copy without a
	// type was made by a version of kbo without file indexes and cannot be
	// the parent of an incremental copy.
	// +optional
	Type VolumeCopyType `json:"type,omitempty"`

	// Parent is the Backup whose copy of the claim an incremental copy is
	// based on. Its data is kept as long as this Backup exists.
	// +optional
	Parent string `json:"parent,omitempty"`

	// Depth is the copy's place in its chain: 0 for a full copy, 1 for the
	// first incremental copy after it.
	// +optional
	Depth int32 `json:"depth,omitempty"`

	// BytesSaved is the size of the file contents an incremental copy did
	// not store again because its parents hold them.
	// +optional
	BytesSaved int64 `json:"bytesSaved,omitempty"`
}

// VolumesBackupStatus is the result of the volume copies.
type VolumesBackupStatus struct {
	// Phase of the volume copies as a whole.
	// +optional
	Phase ComponentPhase `json:"phase,omitempty"`

	// Message explains a failed or skipped part.
	// +optional
	Message string `json:"message,omitempty"`

	// Total is the number of selected PersistentVolumeClaims.
	// +optional
	Total int32 `json:"total,omitempty"`

	// Completed is the number of volumes copied.
	// +optional
	Completed int32 `json:"completed,omitempty"`

	// Failed is the number of volumes whose copy failed.
	// +optional
	Failed int32 `json:"failed,omitempty"`

	// Skipped is the number of volumes that could not be copied (the
	// message of each item says why).
	// +optional
	Skipped int32 `json:"skipped,omitempty"`

	// StoredBytes is the size of all volume archives in the storage.
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`

	// Items lists the selected PersistentVolumeClaims.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	Items []VolumeBackupStatus `json:"items,omitempty"`

	// Hooks lists the pods that use selected claims and declare hooks, with
	// the state of each hook. It is recorded when the run is planned.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=pod
	Hooks []PodHooksStatus `json:"hooks,omitempty"`
}

// HookOnError says what a failed pre-backup hook does to the volumes of its pod.
// +kubebuilder:validation:Enum=Fail;Continue
type HookOnError string

const (
	// HookOnErrorFail marks the volumes of the pod Failed without copying them.
	HookOnErrorFail HookOnError = "Fail"
	// HookOnErrorContinue copies the volumes anyway, with a warning.
	HookOnErrorContinue HookOnError = "Continue"
)

// HookPhase is the state of one hook.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Skipped
type HookPhase string

const (
	// HookPending: not started yet.
	HookPending HookPhase = "Pending"
	// HookRunning: the command runs in the pod.
	HookRunning HookPhase = "Running"
	// HookSucceeded: the command exited with status 0.
	HookSucceeded HookPhase = "Succeeded"
	// HookFailed: the command failed, timed out or could not be started.
	HookFailed HookPhase = "Failed"
	// HookSkipped: the hook was not run (the message says why).
	HookSkipped HookPhase = "Skipped"
)

// Finished reports whether the phase is final.
func (p HookPhase) Finished() bool {
	return p == HookSucceeded || p == HookFailed || p == HookSkipped
}

// HookStatus is the state of one hook command of a pod.
type HookStatus struct {
	// Phase of the hook.
	Phase HookPhase `json:"phase"`

	// Message explains a failed or skipped hook, with the end of its output.
	// +optional
	Message string `json:"message,omitempty"`

	// ExitCode is the exit status of the command, when it ended.
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`

	// StartTime is when the command was started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is when the hook reached its final phase.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// PodHooksStatus is the state of the hooks of one pod that uses selected claims.
type PodHooksStatus struct {
	// Namespace of the pod.
	Namespace string `json:"namespace"`

	// Pod is the name of the pod.
	Pod string `json:"pod"`

	// UID of the pod when the run was planned: a pod that was replaced by
	// another of the same name is not the one the hooks were planned for.
	// +optional
	UID string `json:"uid,omitempty"`

	// Container the commands run in.
	// +optional
	Container string `json:"container,omitempty"`

	// Claims are the selected PersistentVolumeClaims the pod uses.
	// +optional
	// +listType=set
	Claims []string `json:"claims,omitempty"`

	// Timeout of each command.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// OnError says what a failed pre-backup hook does to the pod's volumes.
	// +optional
	OnError HookOnError `json:"onError,omitempty"`

	// PreBackup is the state of the pre-backup hook; unset when the pod
	// declares none.
	// +optional
	PreBackup *HookStatus `json:"preBackup,omitempty"`

	// PostBackup is the state of the post-backup hook; unset when the pod
	// declares none.
	// +optional
	PostBackup *HookStatus `json:"postBackup,omitempty"`
}

// BackupStatus is the observed state of a Backup.
type BackupStatus struct {
	// ObservedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase of the backup.
	// +optional
	Phase BackupPhase `json:"phase,omitempty"`

	// Message explains a failure or the reason the backup waits.
	// +optional
	Message string `json:"message,omitempty"`

	// StartTime is when the run started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is when the run finished.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// ExpiresAt is when the backup is deleted because of its TTL.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Path is the location of the backup below the storage's prefix.
	// +optional
	Path string `json:"path,omitempty"`

	// StoredBytes is the size of the backup in the storage.
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`

	// Size is StoredBytes in a readable form, for example "1.4 GiB".
	// +optional
	Size string `json:"size,omitempty"`

	// Warnings is the number of problems that did not fail the backup.
	// +optional
	Warnings int32 `json:"warnings,omitempty"`

	// FormatVersion is the version of the storage layout the backup uses.
	// +optional
	FormatVersion int32 `json:"formatVersion,omitempty"`

	// Version is the kbo version that took the backup.
	// +optional
	Version string `json:"version,omitempty"`

	// Cluster describes the cluster the backup was taken from.
	// +optional
	Cluster *ClusterInfo `json:"cluster,omitempty"`

	// Etcd is the result of the datastore snapshot.
	// +optional
	Etcd *EtcdBackupStatus `json:"etcd,omitempty"`

	// Manifests is the result of the manifest export.
	// +optional
	Manifests *ManifestsBackupStatus `json:"manifests,omitempty"`

	// Volumes is the result of the volume copies.
	// +optional
	Volumes *VolumesBackupStatus `json:"volumes,omitempty"`

	// Applications records what each entry of spec.applications resolved
	// to, in the order of the spec.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Applications []ApplicationStatus `json:"applications,omitempty"`

	// Conditions: Complete and Failed.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// Backup is one backup run: a snapshot of the cluster datastore, the
// cluster's objects as cleaned YAML manifests and the contents of
// PersistentVolumeClaims, stored in a BackupStorage.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
// +kubebuilder:resource:scope=Cluster,shortName=kbb,categories=kbo
// +kubebuilder:printcolumn:name="Storage",type=string,JSONPath=`.spec.storageRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Size",type=string,JSONPath=`.status.size`
// +kubebuilder:printcolumn:name="Started",type=date,JSONPath=`.status.startTime`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Etcd",type=string,JSONPath=`.status.etcd.phase`,priority=1
// +kubebuilder:printcolumn:name="Manifests",type=string,JSONPath=`.status.manifests.phase`,priority=1
// +kubebuilder:printcolumn:name="Volumes",type=string,JSONPath=`.status.volumes.phase`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type Backup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec cannot be changed after the Backup was created"
	Spec   BackupSpec   `json:"spec"`
	Status BackupStatus `json:"status,omitempty"`
}

// BackupList is a list of Backup objects.
// +kubebuilder:object:root=true
type BackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Backup `json:"items"`
}

// EtcdEnabled reports whether the datastore snapshot is part of the backup.
func (s *BackupSpec) EtcdEnabled() bool { return isTrue(s.Etcd.Enabled) }

// ManifestsEnabled reports whether the manifest export is part of the backup.
func (s *BackupSpec) ManifestsEnabled() bool { return isTrue(s.Manifests.Enabled) }

// VolumesEnabled reports whether volume data is part of the backup.
func (s *BackupSpec) VolumesEnabled() bool { return isTrue(s.Volumes.Enabled) }

// TimeoutOrDefault returns the bound of the whole run.
func (s *BackupSpec) TimeoutOrDefault() time.Duration {
	return durationOr(s.Timeout, metav1.Duration{Duration: DefaultBackupTimeout}).Duration
}

// CompressionOrDefault returns the configured level, Default when unset.
func (s *BackupSpec) CompressionOrDefault() CompressionLevel {
	if s.Compression == "" {
		return CompressionDefault
	}
	return s.Compression
}

// DistributionOrDefault returns the configured distribution, Auto when unset.
func (s *EtcdBackupSpec) DistributionOrDefault() EtcdDistribution {
	if s.Distribution == "" {
		return EtcdAuto
	}
	return s.Distribution
}

// IncludesClusterResources reports whether cluster-scoped objects are exported.
func (s *ManifestsBackupSpec) IncludesClusterResources() bool {
	return isTrue(s.IncludeClusterResources)
}

// Clean reports whether exported objects are cleaned.
func (s *ManifestCleanupSpec) Clean() bool { return isTrue(s.Enabled) }

// ParallelismOrDefault returns the number of volumes copied at once.
func (s *VolumesBackupSpec) ParallelismOrDefault() int {
	if s.Parallelism == nil || *s.Parallelism < 1 {
		return DefaultVolumeParallelism
	}
	return int(*s.Parallelism)
}

// HooksEnabled reports whether the hooks of workload pods run.
func (s *VolumesBackupSpec) HooksEnabled() bool { return isTrue(s.Hooks.Enabled) }

// SnapshotOrDefault returns the configured snapshot mode, IfAvailable when unset.
func (s *VolumesBackupSpec) SnapshotOrDefault() VolumeSnapshotMode {
	if s.Snapshot == "" {
		return VolumeSnapshotIfAvailable
	}
	return s.Snapshot
}

// IncrementalOrDefault returns the incremental mode, Never when unset.
func (s *VolumesBackupSpec) IncrementalOrDefault() VolumeIncrementalMode {
	if s.Incremental.Mode == "" {
		return IncrementalNever
	}
	return s.Incremental.Mode
}

// FullEveryOrDefault returns the longest chain of copies, DefaultFullEvery
// when unset.
func (s *VolumeIncrementalSpec) FullEveryOrDefault() int {
	if s.FullEvery == nil || *s.FullEvery < 1 {
		return DefaultFullEvery
	}
	return int(*s.FullEvery)
}

// RunAsOrDefault returns the configured identity selection, Auto when unset.
func (s *VolumesBackupSpec) RunAsOrDefault() VolumeRunAs {
	if s.RunAs == "" {
		return VolumeRunAsAuto
	}
	return s.RunAs
}
