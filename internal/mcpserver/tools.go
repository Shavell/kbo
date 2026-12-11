package mcpserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
)

// tools implements the tool handlers.
type tools struct {
	c client.Client
	// open reads storages; nil when the server may not.
	open StorageOpener
	// now is the clock of generated names; nil means time.Now.
	now func() time.Time
}

// Storage summarises a BackupStorage.
type Storage struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Target   string `json:"target"`
	Phase    string `json:"phase"`
	Message  string `json:"message,omitempty"`
	Backups  int32  `json:"backups"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// StorageList is the result of list_storages.
type StorageList struct {
	Storages []Storage `json:"storages"`
}

func (t *tools) listStorages(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, StorageList, error) {
	var list kbov1.BackupStorageList
	if err := t.c.List(ctx, &list); err != nil {
		return nil, StorageList{}, err
	}
	out := StorageList{Storages: []Storage{}}
	for _, s := range list.Items {
		out.Storages = append(out.Storages, Storage{
			Name: s.Name, Type: string(s.Spec.Type()), Target: s.Status.Target, Phase: string(s.Status.Phase),
			Message: s.Status.Message, Backups: s.Status.Backups, ReadOnly: s.Spec.ReadOnly,
		})
	}
	return nil, out, nil
}

// Backup summarises a Backup.
type Backup struct {
	Name      string `json:"name"`
	Storage   string `json:"storage"`
	Schedule  string `json:"schedule,omitempty"`
	Imported  bool   `json:"imported,omitempty"`
	Phase     string `json:"phase"`
	Message   string `json:"message,omitempty"`
	Size      string `json:"size,omitempty"`
	Started   string `json:"started,omitempty"`
	Completed string `json:"completed,omitempty"`
	Expires   string `json:"expires,omitempty"`
}

// ListBackupsInput filters list_backups.
type ListBackupsInput struct {
	Storage  string `json:"storage,omitempty" jsonschema:"only the backups of this BackupStorage"`
	Schedule string `json:"schedule,omitempty" jsonschema:"only the backups of this BackupSchedule"`
	Phase    string `json:"phase,omitempty" jsonschema:"only backups in this phase: Pending, InProgress, Completed, PartiallyFailed, Failed or Deleting"`
	Limit    int    `json:"limit,omitempty" jsonschema:"at most this many backups, newest first (default 50)"`
}

// BackupList is the result of list_backups.
type BackupList struct {
	Backups []Backup `json:"backups"`
	// Total is the number of matching backups, also those left out by the limit.
	Total int `json:"total"`
}

func (t *tools) listBackups(ctx context.Context, _ *mcp.CallToolRequest, in ListBackupsInput) (*mcp.CallToolResult, BackupList, error) {
	var list kbov1.BackupList
	if err := t.c.List(ctx, &list); err != nil {
		return nil, BackupList{}, err
	}
	matching := slices.DeleteFunc(list.Items, func(b kbov1.Backup) bool {
		return (in.Storage != "" && b.Spec.StorageRef.Name != in.Storage) ||
			(in.Schedule != "" && b.Labels[kbov1.LabelSchedule] != in.Schedule) ||
			(in.Phase != "" && string(b.Status.Phase) != in.Phase)
	})
	slices.SortFunc(matching, func(a, b kbov1.Backup) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	out := BackupList{Backups: []Backup{}, Total: len(matching)}
	for i := range matching[:min(limit, len(matching))] {
		out.Backups = append(out.Backups, summarizeBackup(&matching[i]))
	}
	return nil, out, nil
}

func summarizeBackup(b *kbov1.Backup) Backup {
	return Backup{
		Name: b.Name, Storage: b.Spec.StorageRef.Name, Schedule: b.Labels[kbov1.LabelSchedule],
		Imported: b.Labels[kbov1.LabelImported] == "true", Phase: string(b.Status.Phase), Message: b.Status.Message,
		Size: b.Status.Size, Started: stamp(b.Status.StartTime), Completed: stamp(b.Status.CompletionTime),
		Expires: stamp(b.Status.ExpiresAt),
	}
}

// NameInput names one object.
type NameInput struct {
	Name string `json:"name" jsonschema:"the object's name"`
}

// BackupDetails is the result of get_backup.
type BackupDetails struct {
	Backup
	Warnings          int32                        `json:"warnings,omitempty"`
	KubernetesVersion string                       `json:"kubernetesVersion,omitempty"`
	Datastore         *kbov1.EtcdBackupStatus      `json:"datastore,omitempty"`
	Manifests         *kbov1.ManifestsBackupStatus `json:"manifests,omitempty"`
	Volumes           *kbov1.VolumesBackupStatus   `json:"volumes,omitempty"`
}

func (t *tools) getBackup(ctx context.Context, _ *mcp.CallToolRequest, in NameInput) (*mcp.CallToolResult, BackupDetails, error) {
	var b kbov1.Backup
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Name}, &b); err != nil {
		return nil, BackupDetails{}, notFound(err, "Backup", in.Name)
	}
	out := BackupDetails{Backup: summarizeBackup(&b), Warnings: b.Status.Warnings,
		Datastore: b.Status.Etcd, Manifests: b.Status.Manifests, Volumes: b.Status.Volumes}
	if b.Status.Cluster != nil {
		out.KubernetesVersion = b.Status.Cluster.KubernetesVersion
	}
	return nil, out, nil
}

// Schedule summarises a BackupSchedule.
type Schedule struct {
	Name            string                `json:"name"`
	Schedule        string                `json:"schedule"`
	TimeZone        string                `json:"timeZone,omitempty"`
	Suspended       bool                  `json:"suspended"`
	Storage         string                `json:"storage"`
	Retention       kbov1.RetentionPolicy `json:"retention"`
	LastBackup      string                `json:"lastBackup,omitempty"`
	LastBackupPhase string                `json:"lastBackupPhase,omitempty"`
	LastSuccess     string                `json:"lastSuccess,omitempty"`
	NextRun         string                `json:"nextRun,omitempty"`
	Message         string                `json:"message,omitempty"`
}

// ScheduleList is the result of list_schedules.
type ScheduleList struct {
	Schedules []Schedule `json:"schedules"`
}

func (t *tools) listSchedules(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ScheduleList, error) {
	var list kbov1.BackupScheduleList
	if err := t.c.List(ctx, &list); err != nil {
		return nil, ScheduleList{}, err
	}
	out := ScheduleList{Schedules: []Schedule{}}
	for _, s := range list.Items {
		item := Schedule{
			Name: s.Name, Schedule: s.Spec.Schedule, TimeZone: s.Spec.TimeZone, Suspended: s.Spec.Suspend,
			Storage: s.Spec.Template.Spec.StorageRef.Name, Retention: s.Spec.Retention,
			LastBackup: s.Status.LastBackup, LastBackupPhase: string(s.Status.LastBackupPhase),
			LastSuccess: stamp(s.Status.LastSuccessfulTime), NextRun: stamp(s.Status.NextScheduleTime),
		}
		for _, c := range s.Status.Conditions {
			if c.Type == kbov1.ConditionReady && c.Status != metav1.ConditionTrue {
				item.Message = c.Message
			}
		}
		out.Schedules = append(out.Schedules, item)
	}
	return nil, out, nil
}

// Restore summarises a Restore.
type Restore struct {
	Name      string `json:"name"`
	Backup    string `json:"backup"`
	Phase     string `json:"phase"`
	Message   string `json:"message,omitempty"`
	Started   string `json:"started,omitempty"`
	Completed string `json:"completed,omitempty"`
}

// RestoreList is the result of list_restores.
type RestoreList struct {
	Restores []Restore `json:"restores"`
}

func (t *tools) listRestores(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, RestoreList, error) {
	var list kbov1.RestoreList
	if err := t.c.List(ctx, &list); err != nil {
		return nil, RestoreList{}, err
	}
	slices.SortFunc(list.Items, func(a, b kbov1.Restore) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	out := RestoreList{Restores: []Restore{}}
	for i := range list.Items {
		out.Restores = append(out.Restores, summarizeRestore(&list.Items[i]))
	}
	return nil, out, nil
}

func summarizeRestore(r *kbov1.Restore) Restore {
	return Restore{Name: r.Name, Backup: r.Spec.BackupRef.Name, Phase: string(r.Status.Phase), Message: r.Status.Message,
		Started: stamp(r.Status.StartTime), Completed: stamp(r.Status.CompletionTime)}
}

// RestoreDetails is the result of get_restore.
type RestoreDetails struct {
	Restore
	Warnings  int32                         `json:"warnings,omitempty"`
	Manifests *kbov1.ManifestsRestoreStatus `json:"manifests,omitempty"`
	Volumes   *kbov1.VolumesRestoreStatus   `json:"volumes,omitempty"`
}

func (t *tools) getRestore(ctx context.Context, _ *mcp.CallToolRequest, in NameInput) (*mcp.CallToolResult, RestoreDetails, error) {
	var r kbov1.Restore
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Name}, &r); err != nil {
		return nil, RestoreDetails{}, notFound(err, "Restore", in.Name)
	}
	return nil, RestoreDetails{Restore: summarizeRestore(&r), Warnings: r.Status.Warnings,
		Manifests: r.Status.Manifests, Volumes: r.Status.Volumes}, nil
}

// CreateBackupInput describes the backup to take.
type CreateBackupInput struct {
	Storage    string   `json:"storage" jsonschema:"the BackupStorage that receives the backup"`
	Name       string   `json:"name,omitempty" jsonschema:"name of the Backup; generated from the storage's name when empty"`
	Namespaces []string `json:"namespaces,omitempty" jsonschema:"only the objects and volumes of these namespaces (\"*\" patterns allowed); empty means all"`
	Datastore  *bool    `json:"datastore,omitempty" jsonschema:"include the datastore snapshot (default true)"`
	Manifests  *bool    `json:"manifests,omitempty" jsonschema:"include the objects as manifests (default true)"`
	Volumes    *bool    `json:"volumes,omitempty" jsonschema:"include volume data (default true)"`
	TTL        string   `json:"ttl,omitempty" jsonschema:"how long to keep the backup, e.g. 720h; empty means no expiry"`
	// Applications limit the backup to applications and what they need.
	Applications []ApplicationInput `json:"applications,omitempty" jsonschema:"only these applications and what they need to run (ConfigMaps, Secrets, ServiceAccount, RBAC, claims, Services, routes...); the namespaces still narrow them; the datastore snapshot is left out unless datastore is true"`
	// Limits of the run (spec.bandwidth, spec.priorityClassName).
	Bandwidth         string `json:"bandwidth,omitempty" jsonschema:"bytes per second that all the run's agents transfer through the storage gateway together, a quantity such as 50Mi (MiB/s) or 100M (MB/s), at least 64Ki; empty means no limit. A limit makes the run take longer"`
	PriorityClassName string `json:"priorityClassName,omitempty" jsonschema:"PriorityClass of the run's agent pods; empty for the operator's default"`
}

// ApplicationInput names one application: a workload, or a Helm release.
type ApplicationInput struct {
	Kind        string `json:"kind,omitempty" jsonschema:"a workload's kind: Deployment, StatefulSet, DaemonSet, CronJob or Job; empty for a Helm release"`
	Namespace   string `json:"namespace" jsonschema:"the namespace of the workload, or the namespace the Helm release was installed in"`
	Name        string `json:"name" jsonschema:"the name of the workload or of the Helm release"`
	HelmRelease bool   `json:"helmRelease,omitempty" jsonschema:"true when namespace and name are a Helm release"`
}

// application returns the API form of an application.
func (a ApplicationInput) application() (kbov1.Application, error) {
	switch {
	case a.Namespace == "" || a.Name == "":
		return kbov1.Application{}, errors.New("an application needs a namespace and a name")
	case a.HelmRelease && a.Kind != "":
		return kbov1.Application{}, fmt.Errorf("application %s/%s: a Helm release has no kind", a.Namespace, a.Name)
	case a.HelmRelease:
		return kbov1.Application{HelmRelease: &kbov1.HelmReleaseReference{Namespace: a.Namespace, Name: a.Name}}, nil
	}
	switch kind := kbov1.WorkloadKind(a.Kind); kind {
	case kbov1.WorkloadDeployment, kbov1.WorkloadStatefulSet, kbov1.WorkloadDaemonSet, kbov1.WorkloadCronJob, kbov1.WorkloadJob:
		return kbov1.Application{Kind: kind, Namespace: a.Namespace, Name: a.Name}, nil
	}
	return kbov1.Application{}, fmt.Errorf("application %s/%s: kind %q is not Deployment, StatefulSet, DaemonSet, CronJob or Job; set helmRelease for a Helm release",
		a.Namespace, a.Name, a.Kind)
}

// minBandwidth is the least spec.bandwidth of a Backup or a Restore the
// CRDs accept.
var minBandwidth = resource.MustParse("64Ki")

// runLimits checks the limits of a run as the CRDs do, and returns the
// bandwidth (nil for none) and the priority class.
func runLimits(bandwidth, priorityClass string) (*resource.Quantity, string, error) {
	var q *resource.Quantity
	if bandwidth != "" {
		parsed, err := resource.ParseQuantity(bandwidth)
		if err != nil || parsed.Cmp(minBandwidth) < 0 {
			return nil, "", fmt.Errorf("bandwidth %q: want bytes per second as a quantity of at least 64Ki, such as 50Mi", bandwidth)
		}
		q = &parsed
	}
	if priorityClass != "" {
		if problems := validation.IsDNS1123Subdomain(priorityClass); len(problems) > 0 {
			return nil, "", fmt.Errorf("priorityClassName %q: %s", priorityClass, problems[0])
		}
	}
	return q, priorityClass, nil
}

// Created names the object a tool created.
type Created struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

func (t *tools) createBackup(ctx context.Context, _ *mcp.CallToolRequest, in CreateBackupInput) (*mcp.CallToolResult, Created, error) {
	var storage kbov1.BackupStorage
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Storage}, &storage); err != nil {
		return nil, Created{}, notFound(err, "BackupStorage", in.Storage)
	}
	if storage.Spec.ReadOnly {
		return nil, Created{}, fmt.Errorf("BackupStorage %s is read-only", in.Storage)
	}
	b := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: cmp.Or(in.Name, t.generatedName(in.Storage))},
		Spec:       kbov1.BackupSpec{StorageRef: kbov1.StorageReference{Name: in.Storage}},
	}
	b.Spec.Etcd.Enabled, b.Spec.Manifests.Enabled, b.Spec.Volumes.Enabled = in.Datastore, in.Manifests, in.Volumes
	var err error
	if b.Spec.Bandwidth, b.Spec.PriorityClassName, err = runLimits(in.Bandwidth, in.PriorityClassName); err != nil {
		return nil, Created{}, err
	}
	if len(in.Namespaces) > 0 {
		b.Spec.Manifests.IncludedNamespaces = in.Namespaces
		b.Spec.Volumes.IncludedNamespaces = in.Namespaces
		// A datastore snapshot holds every namespace: leave it out unless asked.
		if in.Datastore == nil {
			b.Spec.Etcd.Enabled = new(false)
		}
	}
	for _, a := range in.Applications {
		app, err := a.application()
		if err != nil {
			return nil, Created{}, err
		}
		b.Spec.Applications = append(b.Spec.Applications, app)
	}
	if len(in.Applications) > 0 && in.Datastore == nil {
		b.Spec.Etcd.Enabled = new(false)
	}
	if in.TTL != "" {
		d, err := time.ParseDuration(in.TTL)
		if err != nil || d <= 0 {
			return nil, Created{}, fmt.Errorf("ttl %q is not a positive duration such as 720h", in.TTL)
		}
		b.Spec.TTL = &metav1.Duration{Duration: d}
	}
	if err := t.c.Create(ctx, b); err != nil {
		return nil, Created{}, err
	}
	return nil, Created{Kind: "Backup", Name: b.Name}, nil
}

// CreateRestoreInput describes the restore to start.
type CreateRestoreInput struct {
	Backup                 string            `json:"backup" jsonschema:"the Backup to restore from"`
	Name                   string            `json:"name,omitempty" jsonschema:"name of the Restore; generated from the backup's name when empty"`
	Namespaces             []string          `json:"namespaces,omitempty" jsonschema:"only these namespaces of the backup; empty means all except the system namespaces"`
	NamespaceMapping       map[string]string `json:"namespaceMapping,omitempty" jsonschema:"restore a namespace under another name: backup name to cluster name"`
	ExistingResourcePolicy string            `json:"existingResourcePolicy,omitempty" jsonschema:"Skip (default) leaves existing objects alone, Update applies the backed-up ones over them"`
	Manifests              *bool             `json:"manifests,omitempty" jsonschema:"restore objects (default true); false restores volume data only"`
	Volumes                *bool             `json:"volumes,omitempty" jsonschema:"restore volume data (default true)"`
	// Objects and VolumeItems make the restore selective.
	Objects     []ObjectInput     `json:"objects,omitempty" jsonschema:"restore only these objects of the backup (list_backup_contents with manifests lists them), with their namespace and what they need; namespaces still narrow them; with volumes on, the data of the named claims is restored too"`
	VolumeItems []VolumeItemInput `json:"volumeItems,omitempty" jsonschema:"restore only these claims of the backup, each whole or only some paths, into its own claim or another one"`
	Overwrite   bool              `json:"overwrite,omitempty" jsonschema:"let restored files replace files that exist; without it a whole volume is restored only into an empty claim, and paths only where nothing exists"`
	// Limits of the run (spec.bandwidth, spec.priorityClassName).
	Bandwidth         string `json:"bandwidth,omitempty" jsonschema:"bytes per second that all the run's agents transfer through the storage gateway together, a quantity such as 50Mi (MiB/s) or 100M (MB/s), at least 64Ki; empty means no limit. A limit makes the run take longer"`
	PriorityClassName string `json:"priorityClassName,omitempty" jsonschema:"PriorityClass of the run's agent pods; empty for the operator's default"`
}

// ObjectInput names one object of a backup.
type ObjectInput struct {
	Group     string `json:"group,omitempty" jsonschema:"API group, e.g. apps; core for the core group; empty matches the kind in any group"`
	Kind      string `json:"kind" jsonschema:"kind, e.g. Deployment or ConfigMap"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace in the backup; empty for a cluster-scoped object"`
	Name      string `json:"name" jsonschema:"name of the object"`
}

// VolumeItemInput selects one claim of a backup to restore.
type VolumeItemInput struct {
	Namespace   string   `json:"namespace" jsonschema:"namespace of the claim in the backup"`
	Claim       string   `json:"claim" jsonschema:"name of the claim in the backup"`
	Paths       []string `json:"paths,omitempty" jsonschema:"only these paths of the volume, relative to its root (list_backup_contents with volume lists them); a directory with everything below it; no patterns; empty restores the whole volume"`
	TargetClaim string   `json:"targetClaim,omitempty" jsonschema:"an existing claim to restore into instead of the claim of the same name, e.g. to compare before overwriting"`
	TargetPath  string   `json:"targetPath,omitempty" jsonschema:"a directory of the target claim to restore into instead of its root; made when missing"`
}

// volumeItems returns the API form of the volume items, with paths that
// name an entry below the root of a volume.
func volumeItems(in []VolumeItemInput) ([]kbov1.VolumeRestoreItem, error) {
	var out []kbov1.VolumeRestoreItem
	for _, v := range in {
		if v.Namespace == "" || v.Claim == "" {
			return nil, errors.New("a volume item needs a namespace and a claim")
		}
		item := kbov1.VolumeRestoreItem{Namespace: v.Namespace, Claim: v.Claim, TargetClaim: v.TargetClaim, TargetPath: kbov1.VolumePath(v.TargetPath)}
		if v.TargetPath != "" {
			if _, err := layout.CleanSelectedPath(v.TargetPath); err != nil {
				return nil, fmt.Errorf("volume item %s/%s: targetPath: %w", v.Namespace, v.Claim, err)
			}
		}
		for _, p := range v.Paths {
			if _, err := layout.CleanSelectedPath(p); err != nil {
				return nil, fmt.Errorf("volume item %s/%s: %w", v.Namespace, v.Claim, err)
			}
			item.Paths = append(item.Paths, kbov1.VolumePath(p))
		}
		out = append(out, item)
	}
	return out, nil
}

func (t *tools) createRestore(ctx context.Context, _ *mcp.CallToolRequest, in CreateRestoreInput) (*mcp.CallToolResult, Created, error) {
	var b kbov1.Backup
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Backup}, &b); err != nil {
		return nil, Created{}, notFound(err, "Backup", in.Backup)
	}
	if !b.Status.Phase.Restorable() {
		return nil, Created{}, fmt.Errorf("Backup %s is %s; only a Completed or PartiallyFailed backup can be restored", in.Backup, cmp.Or(string(b.Status.Phase), "new"))
	}
	policy := kbov1.ExistingResourcePolicy(cmp.Or(in.ExistingResourcePolicy, string(kbov1.ExistingResourceSkip)))
	if policy != kbov1.ExistingResourceSkip && policy != kbov1.ExistingResourceUpdate {
		return nil, Created{}, fmt.Errorf("existingResourcePolicy %q: want Skip or Update", in.ExistingResourcePolicy)
	}
	items, err := volumeItems(in.VolumeItems)
	if err != nil {
		return nil, Created{}, err
	}
	bandwidth, priorityClass, err := runLimits(in.Bandwidth, in.PriorityClassName)
	if err != nil {
		return nil, Created{}, err
	}
	if len(items) > 0 && in.Volumes != nil && !*in.Volumes {
		return nil, Created{}, errors.New("volumeItems need volumes on")
	}
	r := &kbov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: cmp.Or(in.Name, t.generatedName(in.Backup))},
		Spec: kbov1.RestoreSpec{
			BackupRef:         kbov1.BackupReference{Name: in.Backup},
			Bandwidth:         bandwidth,
			PriorityClassName: priorityClass,
			NamespaceFilter:   kbov1.NamespaceFilter{IncludedNamespaces: in.Namespaces},
			NamespaceMapping:  in.NamespaceMapping,
			Manifests:         kbov1.ManifestsRestoreSpec{Enabled: in.Manifests, ExistingResourcePolicy: policy},
			Volumes:           kbov1.VolumesRestoreSpec{Enabled: in.Volumes, Overwrite: in.Overwrite, Items: items},
		},
	}
	for _, o := range in.Objects {
		if o.Kind == "" || o.Name == "" {
			return nil, Created{}, errors.New("an object needs a kind and a name")
		}
		r.Spec.Manifests.IncludedObjects = append(r.Spec.Manifests.IncludedObjects, kbov1.ObjectReference(o))
	}
	if err := t.c.Create(ctx, r); err != nil {
		return nil, Created{}, err
	}
	return nil, Created{Kind: "Restore", Name: r.Name}, nil
}

// SuspendInput suspends or resumes a schedule.
type SuspendInput struct {
	Name      string `json:"name" jsonschema:"the BackupSchedule"`
	Suspended bool   `json:"suspended" jsonschema:"true suspends the schedule, false resumes it"`
}

// Changed reports a change.
type Changed struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Changed bool   `json:"changed"`
}

func (t *tools) setSuspended(ctx context.Context, _ *mcp.CallToolRequest, in SuspendInput) (*mcp.CallToolResult, Changed, error) {
	var s kbov1.BackupSchedule
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Name}, &s); err != nil {
		return nil, Changed{}, notFound(err, "BackupSchedule", in.Name)
	}
	if s.Spec.Suspend == in.Suspended {
		return nil, Changed{Kind: "BackupSchedule", Name: in.Name}, nil
	}
	patch := client.MergeFrom(s.DeepCopy())
	s.Spec.Suspend = in.Suspended
	if err := t.c.Patch(ctx, &s, patch); err != nil {
		return nil, Changed{}, err
	}
	return nil, Changed{Kind: "BackupSchedule", Name: in.Name, Changed: true}, nil
}

// DeleteInput deletes a backup.
type DeleteInput struct {
	Name    string `json:"name" jsonschema:"the Backup to delete"`
	Confirm string `json:"confirm" jsonschema:"the Backup's name again, to confirm the deletion"`
}

// Deleted reports a deletion.
type Deleted struct {
	Name string `json:"name"`
	// DataDeleted says whether the stored data goes with the object.
	DataDeleted bool `json:"dataDeleted"`
}

var errNotConfirmed = errors.New("confirm must repeat the name of the backup")

func (t *tools) deleteBackup(ctx context.Context, _ *mcp.CallToolRequest, in DeleteInput) (*mcp.CallToolResult, Deleted, error) {
	if in.Confirm != in.Name || in.Name == "" {
		return nil, Deleted{}, errNotConfirmed
	}
	var b kbov1.Backup
	if err := t.c.Get(ctx, types.NamespacedName{Name: in.Name}, &b); err != nil {
		return nil, Deleted{}, notFound(err, "Backup", in.Name)
	}
	if err := t.c.Delete(ctx, &b); client.IgnoreNotFound(err) != nil {
		return nil, Deleted{}, err
	}
	dataDeleted := b.Spec.DeletionPolicy != kbov1.DeletionPolicyRetain &&
		b.Annotations[kbov1.AnnotationSkipDataDeletion] != "true" && b.Status.Path != ""
	return nil, Deleted{Name: in.Name, DataDeleted: dataDeleted}, nil
}

// generatedName returns "<base>-<yyyymmddhhmmss>" within the name limit.
func (t *tools) generatedName(base string) string {
	now := time.Now
	if t.now != nil {
		now = t.now
	}
	stamp := now().UTC().Format("20060102150405")
	return base[:min(len(base), 63-len(stamp)-1)] + "-" + stamp
}

// notFound gives a missing object an error message a model can act on.
func notFound(err error, kind, name string) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%s %q does not exist", kind, name)
	}
	return err
}

func stamp(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
