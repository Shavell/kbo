// Package layout defines where a backup lives in a storage and the JSON
// documents that describe it. It is the storage format of kbo; everything
// that reads or writes a storage goes through this package.
//
// Below the prefix of a BackupStorage the layout is:
//
//	backups/<backup>/kbo-backup.json                 index, written last
//	backups/<backup>/etcd/artifact.json              descriptor of the datastore snapshot
//	backups/<backup>/etcd/snapshot.db.zst.00000      its data, in numbered chunks
//	backups/<backup>/manifests/artifact.json
//	backups/<backup>/manifests/manifests.tar.zst.00000
//	backups/<backup>/volumes/<namespace>/<claim>/artifact.json
//	backups/<backup>/volumes/<namespace>/<claim>/data.tar.zst.00000
//	backups/<backup>/volumes/<namespace>/<claim>/files.jsonl.zst.00000      file index
//	backups/<backup>/volumes/<namespace>/<claim>/deletions.jsonl.zst.00000  incremental copies only
//	restores/<restore>/report-<stage>.json           what a stage of a Restore did
//
// A backup exists for readers once its index exists: the index is the commit
// marker. Data is plain zstd (and tar inside): concatenating the chunks of
// an artifact in order and decompressing them yields the snapshot file or
// the tar archive, with no kbo-specific framing.
package layout

import (
	"fmt"
	"time"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/store"
)

// Versions of the storage format. Every document (index, descriptor,
// report, manifest index) carries the version a reader needs to know to
// read it; readers refuse a higher version than FormatVersion.
//
// Writers use BaseFormatVersion for everything older readers understand,
// and IncrementalFormatVersion only where those would misread the data:
// the descriptor of an incremental volume copy, whose archive holds only
// what changed, and the index of a backup with such a copy.
const (
	// FormatVersion is the newest version this kbo reads.
	FormatVersion = 2
	// BaseFormatVersion is the version of documents that need no newer one.
	BaseFormatVersion = 1
	// IncrementalFormatVersion is the version of an incremental volume
	// descriptor and of the index of a backup that holds one.
	IncrementalFormatVersion = 2
)

// Names of directories and files in a storage.
const (
	BackupsDir     = "backups"
	RestoresDir    = "restores"
	IndexFile      = "kbo-backup.json"
	DescriptorFile = "artifact.json"

	EtcdDir      = "etcd"
	ManifestsDir = "manifests"
	VolumesDir   = "volumes"

	// Base names of the chunked data of each artifact.
	EtcdSnapshotName   = "snapshot.db.zst"
	SQLiteSnapshotName = "state.db.zst"
	ManifestsName      = "manifests.tar.zst"
	VolumeName         = "data.tar.zst"
)

// Kinds of artifacts.
const (
	KindEtcd      = "etcd"
	KindManifests = "manifests"
	KindVolume    = "volume"
)

// Encodings of artifact data.
const (
	// EncodingZstd: one file, zstd-compressed.
	EncodingZstd = "zstd"
	// EncodingTarZstd: a tar archive (PAX), zstd-compressed.
	EncodingTarZstd = "tar+zstd"
)

// BackupPrefix returns the directory of a backup.
func BackupPrefix(backup string) string { return store.Join(BackupsDir, backup) }

// IndexKey returns the key of a backup's index.
func IndexKey(backup string) string { return store.Join(BackupsDir, backup, IndexFile) }

// EtcdPrefix returns the directory of a backup's datastore snapshot.
func EtcdPrefix(backup string) string { return store.Join(BackupsDir, backup, EtcdDir) }

// ManifestsPrefix returns the directory of a backup's manifests.
func ManifestsPrefix(backup string) string { return store.Join(BackupsDir, backup, ManifestsDir) }

// VolumePrefix returns the directory of one volume of a backup.
func VolumePrefix(backup, namespace, claim string) string {
	return store.Join(BackupsDir, backup, VolumesDir, namespace, claim)
}

// DescriptorKey returns the key of the descriptor of the artifact stored
// in the directory prefix.
func DescriptorKey(prefix string) string { return store.Join(prefix, DescriptorFile) }

// ChunkName returns the name of chunk n of the data called name.
func ChunkName(name string, n int) string { return fmt.Sprintf("%s.%05d", name, n) }

// RestorePrefix returns the directory of a restore's report.
func RestorePrefix(restore string) string { return store.Join(RestoresDir, restore) }

// ReportKey returns the key of the report of one stage of a restore.
func ReportKey(restore, stage string) string {
	return store.Join(RestoresDir, restore, "report-"+stage+".json")
}

// Chunk is one stored piece of an artifact's data.
type Chunk struct {
	// Name of the object, relative to the artifact's directory.
	Name string `json:"name"`
	// Size of the object in bytes.
	Size int64 `json:"size"`
	// SHA256 of the object, hex-encoded.
	SHA256 string `json:"sha256"`
}

// Stream describes a side stream of an artifact, stored like its data:
// zstd-compressed and cut into chunks named <name>.00000 and so on, next
// to the data in the artifact's directory.
type Stream struct {
	// Name is the base name of the chunks.
	Name string `json:"name"`
	// Chunks of the stream, in order.
	Chunks []Chunk `json:"chunks"`
	// StoredBytes is the sum of the chunk sizes.
	StoredBytes int64 `json:"storedBytes"`
	// Bytes and SHA256 describe the stream before compression.
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	// Entries is the number of lines of the stream.
	Entries int64 `json:"entries"`
}

// Artifact describes the stored data of one part of a backup: the
// datastore snapshot, the manifests or one volume. It is written as
// artifact.json next to the chunks, after the last chunk.
type Artifact struct {
	FormatVersion int `json:"formatVersion"`
	// Kind is one of the Kind constants.
	Kind string `json:"kind"`
	// Encoding is one of the Encoding constants.
	Encoding string `json:"encoding"`
	// Chunks of the data, in order.
	Chunks []Chunk `json:"chunks"`
	// StoredBytes is the sum of the chunk sizes.
	StoredBytes int64 `json:"storedBytes"`
	// Bytes is the size of the data before compression: the snapshot file
	// or the tar archive.
	Bytes int64 `json:"bytes"`
	// SHA256 of the data before compression, hex-encoded.
	SHA256 string `json:"sha256"`
	// StartTime and CompletionTime of the agent that produced the artifact.
	StartTime      time.Time `json:"startTime"`
	CompletionTime time.Time `json:"completionTime"`
	// Version is the kbo version that produced the artifact.
	Version string `json:"version"`
	// WarningCount is the number of problems that did not fail the
	// artifact; Warnings holds the first of them (at most MaxWarnings).
	WarningCount int      `json:"warningCount,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`

	// Exactly one of the following is set, by Kind.
	Etcd      *EtcdDetails      `json:"etcd,omitempty"`
	Manifests *ManifestsDetails `json:"manifests,omitempty"`
	Volume    *VolumeDetails    `json:"volume,omitempty"`
}

// MaxWarnings is the number of warning texts an Artifact or Report keeps.
const MaxWarnings = 100

// EtcdDetails describes a datastore snapshot.
type EtcdDetails struct {
	// Datastore is Etcd or SQLite.
	Datastore kbov1.Datastore `json:"datastore"`
	// Version of the datastore (the etcd server or SQLite library version).
	Version string `json:"version,omitempty"`
	// Node the snapshot was taken on.
	Node string `json:"node,omitempty"`
	// Endpoint the snapshot was read from (etcd only).
	Endpoint string `json:"endpoint,omitempty"`
	// Revision of the etcd key space at the snapshot, when known.
	Revision int64 `json:"revision,omitempty"`
	// Distribution the agent ran for: K3s, RKE2, Kubeadm or External.
	Distribution string `json:"distribution,omitempty"`
}

// ManifestsDetails describes a manifest archive.
type ManifestsDetails struct {
	// Objects is the number of YAML files in the archive.
	Objects int `json:"objects"`
	// Namespaces is the number of namespaces with objects.
	Namespaces int `json:"namespaces"`
	// ResourceTypes is the number of resource types with objects.
	ResourceTypes int `json:"resourceTypes"`
	// Cleaned says whether the objects were cleaned for re-applying.
	Cleaned bool `json:"cleaned"`
}

// VolumeDetails describes the archive of one PersistentVolumeClaim.
type VolumeDetails struct {
	Namespace string `json:"namespace"`
	Claim     string `json:"claim"`
	// Node the volume was read on.
	Node string `json:"node,omitempty"`
	// Entries is the number of files, directories and links in the archive.
	Entries int64 `json:"entries"`
	// FileBytes is the size of the file contents.
	FileBytes int64 `json:"fileBytes"`
	// RunAs is the identity the reading pod used: Root or Workload.
	RunAs string `json:"runAs,omitempty"`
	// Method says how the volume was read: Snapshot (from a claim restored
	// from a CSI VolumeSnapshot of the claim) or Live (from the claim
	// itself). Empty in artifacts written before kbo knew snapshots: Live.
	Method string `json:"method,omitempty"`
	// User, Group and Groups are the IDs the reading process ran with. A
	// restore with the Workload identity into a claim that no pod uses
	// runs with the same ones.
	User   *int64  `json:"user,omitempty"`
	Group  *int64  `json:"group,omitempty"`
	Groups []int64 `json:"groups,omitempty"`

	// Files is the file index (FileEntry lines): the whole tree as it was
	// read, also for an incremental copy. Copies written before kbo knew
	// incremental copies have none and cannot be the parent of one.
	Files *Stream `json:"files,omitempty"`
	// Incremental is set for a copy that holds only what changed since its
	// parent; its descriptor has IncrementalFormatVersion.
	Incremental *IncrementalDetails `json:"incremental,omitempty"`
}

// IncrementalDetails describes an incremental volume copy. Its archive
// holds the entries that are new or changed since the parent copy (a
// changed entry in full); its deletion list the paths of the parent's tree
// that are gone or changed their type. The tree it stands for is the
// parent's tree with the deletions removed and the archive extracted over
// it; equally, the entries of its file index, each taken from the archive
// of the layer the index names.
type IncrementalDetails struct {
	// Parent is the backup whose copy of the same claim this one is based on.
	Parent string `json:"parent"`
	// ParentSHA256 and ParentFilesSHA256 are the checksums of the parent's
	// archive and file index: a parent that was replaced does not match.
	ParentSHA256      string `json:"parentSha256"`
	ParentFilesSHA256 string `json:"parentFilesSha256"`
	// Depth is the copy's place in its chain: 1 for the first incremental
	// copy after a full one, which is layer 0.
	Depth int `json:"depth"`
	// ChangeDetection is how unchanged files were recognized: Metadata or
	// Content.
	ChangeDetection string `json:"changeDetection,omitempty"`
	// Deletions is the deletion list (Deletion lines).
	Deletions *Stream `json:"deletions"`
	// UnchangedEntries and UnchangedBytes count the entries, and the file
	// contents, that were not stored again because the chain holds them.
	UnchangedEntries int64 `json:"unchangedEntries"`
	UnchangedBytes   int64 `json:"unchangedBytes"`
}

// MaxChain bounds the number of copies in a chain that is read: parent
// references that lead around in a circle must end somewhere.
const MaxChain = 1000

// Parent returns the backup an incremental copy is based on; "" for a
// full copy.
func (v *VolumeDetails) Parent() string {
	if v == nil || v.Incremental == nil {
		return ""
	}
	return v.Incremental.Parent
}

// Depth returns the place of a volume copy in its chain: 0 for a full copy.
func (v *VolumeDetails) Depth() int {
	if v == nil || v.Incremental == nil {
		return 0
	}
	return v.Incremental.Depth
}

// Index is the document at backups/<backup>/kbo-backup.json. It holds the
// Backup object as it was when the run finished (name, labels, annotations,
// spec and status), which is all that is needed to import the backup into
// another cluster.
type Index struct {
	FormatVersion int `json:"formatVersion"`
	// Backup is the Backup object of the run.
	Backup kbov1.Backup `json:"backup"`
}

// Report is the document at restores/<restore>/report-<stage>.json.
type Report struct {
	FormatVersion int `json:"formatVersion"`
	// Restore is the name of the Restore and Stage the stage that wrote
	// the report: pre-volumes, post-volumes or all.
	Restore string `json:"restore"`
	Stage   string `json:"stage"`
	// Backup is the name of the Backup that was restored.
	Backup string `json:"backup"`
	// Created, Updated, Skipped and Failed count the objects by outcome.
	Created int `json:"created"`
	Updated int `json:"updated"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
	// Objects lists what happened to each object of the manifests; it is
	// capped at MaxReportObjects entries, failures first.
	Objects []ReportObject `json:"objects,omitempty"`
}

// MaxReportObjects is the number of objects a Report lists.
const MaxReportObjects = 20000

// ReportObject is the outcome for one restored object.
type ReportObject struct {
	// Resource is "<resource>.<group>", or "<resource>" for the core group.
	// For an object a Restore names that the backup does not hold, it is
	// the kind as named, "<Kind>" or "<Kind>.<group>".
	Resource  string `json:"resource"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	// Action is created, updated, skipped or failed.
	Action string `json:"action"`
	// Message explains a failed or skipped object.
	Message string `json:"message,omitempty"`
}

// ManifestIndexFile is the last entry of a manifest archive.
const ManifestIndexFile = "index.json"

// CoreGroupDir is the directory name of the core API group in a manifest
// archive, whose group name is empty.
const CoreGroupDir = "core"

// ManifestPath returns the path of an object's YAML file inside a manifest
// archive: cluster/<group>/<resource>/<name>.yaml for a cluster-scoped
// object, namespaces/<namespace>/<group>/<resource>/<name>.yaml otherwise.
func ManifestPath(group, resource, namespace, name string) string {
	if group == "" {
		group = CoreGroupDir
	}
	if namespace == "" {
		return "cluster/" + group + "/" + resource + "/" + name + ".yaml"
	}
	return "namespaces/" + namespace + "/" + group + "/" + resource + "/" + name + ".yaml"
}

// ManifestIndex is index.json of a manifest archive: what the archive
// holds, in the order of its entries.
type ManifestIndex struct {
	FormatVersion int `json:"formatVersion"`
	// KubernetesVersion is the version of the API server the objects were read from.
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	// Cleaned says whether the objects were cleaned for re-applying.
	Cleaned bool `json:"cleaned"`
	// Objects lists the YAML files of the archive.
	Objects []ManifestEntry `json:"objects"`
	// Failed lists the resource types that could not be read.
	Failed []ManifestFailure `json:"failed,omitempty"`
}

// ManifestEntry describes one object of a manifest archive.
type ManifestEntry struct {
	// Group is the API group, empty for the core group.
	Group    string `json:"group,omitempty"`
	Version  string `json:"version"`
	Kind     string `json:"kind"`
	Resource string `json:"resource"`
	// Namespace is empty for a cluster-scoped object.
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	// Path of the YAML file inside the archive.
	Path string `json:"path"`
}

// ManifestFailure names a resource type that could not be read and why.
type ManifestFailure struct {
	// Resource is "<resource>.<group>", or "<resource>" for the core group.
	Resource string `json:"resource"`
	Message  string `json:"message"`
}
