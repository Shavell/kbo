package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// ChainLink is one parent of an incremental volume copy that a restore
// reads: its backup, its artifact directory and a read token for it. The
// restore agent gets the chain, full copy first, as JSON in KBO_CHAIN.
type ChainLink struct {
	Backup string `json:"backup"`
	Prefix string `json:"prefix"`
	Token  string `json:"token"`
}

// planIncremental decides, for each claim the run copies, whether its copy
// is full or incremental, and on which parent (docs/design.md §5.4).
func (r *BackupReconciler) planIncremental(ctx context.Context, backup *kbov1.Backup, items []kbov1.VolumeBackupStatus) error {
	for i := range items {
		if items[i].Phase == kbov1.ComponentPending {
			items[i].Type = kbov1.VolumeCopyFull
		}
	}
	if backup.Spec.Volumes.IncrementalOrDefault() != kbov1.IncrementalAuto {
		return nil
	}
	var backups kbov1.BackupList
	if err := r.List(ctx, &backups); err != nil {
		return err
	}
	for i := range items {
		item := &items[i]
		if item.Phase != kbov1.ComponentPending {
			continue
		}
		if parent, depth := chooseParent(backup, backups.Items, item); parent != "" {
			item.Type, item.Parent, item.Depth = kbov1.VolumeCopyIncremental, parent, depth
		}
	}
	return nil
}

// chooseParent returns the Backup an incremental copy of item is based on
// and the copy's depth, or "" when the claim is copied in full: the newest
// restorable Backup in the same storage, of the same schedule (or of none),
// not imported, whose copy of the same claim completed with a file index,
// and whose chain is shorter than fullEvery. A Backup whose data is kept
// (deletionPolicy Retain) is based only on Backups that keep theirs too.
func chooseParent(backup *kbov1.Backup, backups []kbov1.Backup, item *kbov1.VolumeBackupStatus) (string, int32) {
	if item.ClaimUID == "" {
		return "", 0
	}
	var best *kbov1.Backup
	var bestItem *kbov1.VolumeBackupStatus
	for i := range backups {
		b := &backups[i]
		switch {
		case b.Name == backup.Name, !b.DeletionTimestamp.IsZero(),
			b.Spec.StorageRef.Name != backup.Spec.StorageRef.Name,
			b.Labels[kbov1.LabelSchedule] != backup.Labels[kbov1.LabelSchedule],
			b.Labels[kbov1.LabelImported] == "true",
			!b.Status.Phase.Restorable(),
			retains(backup) && !retains(b):
			continue
		}
		v := volumeItem(b, item.Namespace, item.Name)
		if v == nil || v.Phase != kbov1.ComponentCompleted || v.Type == "" ||
			v.ClaimUID != item.ClaimUID || v.VolumeName != item.VolumeName {
			continue
		}
		if best == nil || newerBackup(b, best) {
			best, bestItem = b, v
		}
	}
	if best == nil || int(bestItem.Depth)+1 >= backup.Spec.Volumes.Incremental.FullEveryOrDefault() {
		return "", 0
	}
	return best.Name, bestItem.Depth + 1
}

// plansIncremental reports whether a run plans an incremental copy that
// has not started.
func plansIncremental(status *kbov1.BackupStatus) bool {
	if status.Volumes == nil {
		return false
	}
	for _, v := range status.Volumes.Items {
		if v.Type == kbov1.VolumeCopyIncremental && v.Phase == kbov1.ComponentPending {
			return true
		}
	}
	return false
}

// confirmParent makes the planned incremental copy item a full one when
// its parent, read from the API server, is gone, being deleted or not
// restorable. The plan came from the cache. The run's stored status names
// the parent, so a deletion of the parent that starts after this check
// waits for the run (deleteData). A Job that exists already (its creation
// was not recorded before a restart) reads the parent it was given, and
// the status keeps naming that one.
func (r *BackupReconciler) confirmParent(ctx context.Context, backup *kbov1.Backup, item *kbov1.VolumeBackupStatus) error {
	key := client.ObjectKey{Namespace: item.Namespace, Name: jobName(RoleVolumeBackup, string(backup.UID), item.Namespace, item.Name)}
	job, err := getJob(ctx, r.Reader, key)
	if err != nil {
		return err
	}
	if job != nil {
		if p := jobEnvValue(job, EnvParentBackup); p != item.Parent {
			item.Type, item.Parent = kbov1.VolumeCopyIncremental, p
			if p == "" {
				item.Type, item.Depth = kbov1.VolumeCopyFull, 0
			}
		}
		return nil
	}
	if item.Type != kbov1.VolumeCopyIncremental || item.Parent == "" {
		return nil
	}
	var parent kbov1.Backup
	err = r.Reader.Get(ctx, client.ObjectKey{Name: item.Parent}, &parent)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case parent.DeletionTimestamp.IsZero() && parent.Status.Phase.Restorable():
		return nil
	}
	item.Type, item.Parent, item.Depth = kbov1.VolumeCopyFull, "", 0
	return nil
}

// jobEnvValue returns the value of an environment variable of the agent
// container of a Job.
func jobEnvValue(job *batchv1.Job, name string) string {
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value
			}
		}
	}
	return ""
}

// retains reports whether deleting the Backup object keeps its data.
func retains(b *kbov1.Backup) bool {
	return b.Spec.DeletionPolicy == kbov1.DeletionPolicyRetain
}

// newerBackup orders Backups by the start of their run, then by name.
func newerBackup(a, b *kbov1.Backup) bool {
	if c := backupTime(a).Compare(backupTime(b)); c != 0 {
		return c > 0
	}
	return a.Name > b.Name
}

// volumeItem returns the status item of a Backup for a claim.
func volumeItem(b *kbov1.Backup, namespace, claim string) *kbov1.VolumeBackupStatus {
	if b.Status.Volumes == nil {
		return nil
	}
	for i := range b.Status.Volumes.Items {
		if v := &b.Status.Volumes.Items[i]; v.Namespace == namespace && v.Name == claim {
			return v
		}
	}
	return nil
}

// parentsOf returns the Backups whose data the volume copies of b are
// based on, or will be while they run. A Backup whose run failed holds no
// data (§6.2: a failed run removes what it stored), whatever phase its
// volume items were left in when the run ended early, and depends on
// nothing.
func parentsOf(b *kbov1.Backup) []string {
	if b.Status.Volumes == nil || b.Status.Phase == kbov1.BackupFailed {
		return nil
	}
	var parents []string
	for _, v := range b.Status.Volumes.Items {
		if v.Parent != "" && v.Phase != kbov1.ComponentFailed && v.Phase != kbov1.ComponentSkipped && !slices.Contains(parents, v.Parent) {
			parents = append(parents, v.Parent)
		}
	}
	return parents
}

// dependents returns the names of the Backups in the storage of backup
// whose volume copies are based on its data.
func dependents(backup *kbov1.Backup, backups []kbov1.Backup) []string {
	var out []string
	for i := range backups {
		b := &backups[i]
		if b.Name != backup.Name && b.Spec.StorageRef.Name == backup.Spec.StorageRef.Name && slices.Contains(parentsOf(b), backup.Name) {
			out = append(out, b.Name)
		}
	}
	slices.Sort(out)
	return out
}

// dependentsMessage says why the data of a Backup is kept.
func dependentsMessage(names []string) string {
	shown := names[:min(len(names), 3)]
	text := strings.Join(shown, ", ")
	if more := len(names) - len(shown); more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return "incremental volume copies of Backup " + text + " are based on this backup's data; it is deleted when they are gone"
}

// parentRequests asks for a reconcile of the parents of a Backup that
// changed: one that is being deleted may be waiting for it to go.
func (r *BackupReconciler) parentRequests(_ context.Context, obj client.Object) []reconcile.Request {
	b, ok := obj.(*kbov1.Backup)
	if !ok {
		return nil
	}
	if b.Status.Volumes == nil {
		return nil
	}
	// Every parent a copy names, also of a copy that failed: the parent
	// may wait for exactly that.
	var requests []reconcile.Request
	for _, v := range b.Status.Volumes.Items {
		req := reconcile.Request{NamespacedName: client.ObjectKey{Name: v.Parent}}
		if v.Parent != "" && !slices.Contains(requests, req) {
			requests = append(requests, req)
		}
	}
	return requests
}

// parentEnv returns the environment of the Job of an incremental copy: the
// parent's directory with a read token limited to it.
func parentEnv(backup *kbov1.Backup, access *storageAccess, expires time.Time, item *kbov1.VolumeBackupStatus) ([]corev1.EnvVar, error) {
	env := []corev1.EnvVar{{Name: EnvChangeDetection, Value: string(backup.Spec.Volumes.Incremental.ChangeDetection)}}
	if item.Type != kbov1.VolumeCopyIncremental || item.Parent == "" {
		return env, nil
	}
	prefix := layout.VolumePrefix(item.Parent, item.Namespace, item.Name)
	token, err := access.token(gateway.AccessRead, prefix, "backup/"+backup.Name+"/parent/"+item.Namespace+"/"+item.Name, expires)
	if err != nil {
		return nil, err
	}
	return append(env,
		corev1.EnvVar{Name: EnvParentBackup, Value: item.Parent},
		corev1.EnvVar{Name: EnvParentPrefix, Value: prefix},
		corev1.EnvVar{Name: EnvParentToken, Value: token},
	), nil
}

// errBrokenChain marks a chain of incremental copies that cannot be read.
var errBrokenChain = errors.New("broken chain")

// resolveChain follows the parents of the copy of a claim in a backup
// through their descriptors in the storage and returns them, the full copy
// first, without the copy itself. The descriptors, not the Backup objects,
// are the reference: a chain is found also when the objects of its parents
// were never imported or are gone. desc is the copy's descriptor.
func resolveChain(ctx context.Context, s store.Store, desc layout.Artifact, namespace, claim string) ([]string, error) {
	var chain []string
	for child := desc; child.Volume.Parent() != ""; {
		parent := child.Volume.Parent()
		if len(chain) >= layout.MaxChain || slices.Contains(chain, parent) {
			return nil, fmt.Errorf("%w: the parents of the copy lead around in a circle", errBrokenChain)
		}
		next, err := artifact.ReadDescriptor(ctx, s, layout.VolumePrefix(parent, namespace, claim))
		switch {
		case errors.Is(err, store.ErrNotFound), errors.Is(err, artifact.ErrCorrupt):
			return nil, fmt.Errorf("%w: the copy is incremental, and the copy of backup %s it depends on cannot be read from the storage: %w", errBrokenChain, parent, err)
		case err != nil:
			return nil, err
		}
		inc := child.Volume.Incremental
		if next.SHA256 != inc.ParentSHA256 || next.Volume == nil || next.Volume.Files == nil || next.Volume.Files.SHA256 != inc.ParentFilesSHA256 {
			return nil, fmt.Errorf("%w: the copy is incremental, and the copy of backup %s it depends on was replaced", errBrokenChain, parent)
		}
		chain = append(chain, parent)
		child = next
	}
	slices.Reverse(chain)
	return chain, nil
}

// chainEnv returns the environment variable with the chain of parents of a
// copy, each with a read token for its directory.
func chainEnv(access *storageAccess, expires time.Time, subject string, parents []string, namespace, claim string) (corev1.EnvVar, error) {
	links := make([]ChainLink, 0, len(parents))
	for _, p := range parents {
		prefix := layout.VolumePrefix(p, namespace, claim)
		token, err := access.token(gateway.AccessRead, prefix, subject+"/parent/"+p, expires)
		if err != nil {
			return corev1.EnvVar{}, err
		}
		links = append(links, ChainLink{Backup: p, Prefix: prefix, Token: token})
	}
	data, err := json.Marshal(links)
	if err != nil {
		return corev1.EnvVar{}, err
	}
	return corev1.EnvVar{Name: EnvChain, Value: string(data)}, nil
}
