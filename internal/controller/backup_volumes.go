package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
)

// applicationVolumes is what the volume plan of a Backup with
// applications says of them.
type applicationVolumes struct {
	// Failure explains why the volumes part fails before it starts: an
	// application is missing.
	Failure string
	// Claims is the number of planned claims of each application.
	Claims []int32
}

// planVolumes lists the claims the run copies (docs/design.md §5.4): one
// status item per selected claim, Pending or with the reason it is left out.
// With applications, only the claims of their closures are selected
// (§5.6), and apps says what each application got.
func (r *BackupReconciler) planVolumes(ctx context.Context, backup *kbov1.Backup) ([]kbov1.VolumeBackupStatus, *applicationVolumes, error) {
	spec := &backup.Spec.Volumes
	var apps *applicationVolumes
	var perApp []map[string]bool
	var inClosure map[string]bool
	if len(backup.Spec.Applications) > 0 {
		claims, failure, err := r.applicationClaims(ctx, backup)
		if err != nil {
			return nil, nil, err
		}
		if failure != "" {
			return nil, &applicationVolumes{Failure: failure}, nil
		}
		perApp, inClosure = claims, map[string]bool{}
		for _, set := range claims {
			for key := range set {
				inClosure[key] = true
			}
		}
	}
	var namespaces corev1.NamespaceList
	if err := r.Reader.List(ctx, &namespaces); err != nil {
		return nil, nil, fmt.Errorf("list namespaces: %w", err)
	}
	excluded := map[string]bool{}
	for _, ns := range namespaces.Items {
		if ns.Annotations[kbov1.AnnotationExclude] == "true" {
			excluded[ns.Name] = true
		}
	}
	// A claim that is a backup destination is never backed up into itself.
	var storages kbov1.BackupStorageList
	if err := r.List(ctx, &storages); err != nil {
		return nil, nil, err
	}
	destinations := map[string]bool{}
	for _, s := range storages.Items {
		if s.Spec.PVC != nil {
			destinations[s.Spec.PVC.ClaimName] = true
		}
	}

	opts := []client.ListOption{}
	if spec.LabelSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(spec.LabelSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("spec.volumes.labelSelector: %w", err)
		}
		opts = append(opts, client.MatchingLabelsSelector{Selector: selector})
	}
	var claims corev1.PersistentVolumeClaimList
	if err := r.Reader.List(ctx, &claims, opts...); err != nil {
		return nil, nil, fmt.Errorf("list claims: %w", err)
	}
	selected := filter.Namespaces(spec.NamespaceFilter)
	var items []kbov1.VolumeBackupStatus
	for i := range claims.Items {
		claim := &claims.Items[i]
		switch {
		case inClosure != nil && !inClosure[claim.Namespace+"/"+claim.Name],
			!selected(claim.Namespace), excluded[claim.Namespace],
			claim.Annotations[kbov1.AnnotationExclude] == "true",
			claim.Namespace == r.Config.Namespace && destinations[claim.Name]:
			continue
		}
		item := kbov1.VolumeBackupStatus{
			Namespace: claim.Namespace, Name: claim.Name, Phase: kbov1.ComponentPending,
			ClaimUID: string(claim.UID), VolumeName: claim.Spec.VolumeName,
		}
		switch {
		case !claim.DeletionTimestamp.IsZero():
			item.Phase, item.Message = kbov1.ComponentSkipped, "the claim is being deleted"
		case claim.Status.Phase != corev1.ClaimBound:
			item.Phase, item.Message = kbov1.ComponentSkipped, "the claim is not bound to a volume"
		case claim.Spec.VolumeMode != nil && *claim.Spec.VolumeMode == corev1.PersistentVolumeBlock:
			item.Phase, item.Message = kbov1.ComponentFailed, "block volumes are not supported"
		}
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b kbov1.VolumeBackupStatus) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if perApp != nil {
		apps = &applicationVolumes{Claims: make([]int32, len(perApp))}
		for i, set := range perApp {
			for _, item := range items {
				if set[item.Namespace+"/"+item.Name] {
					apps.Claims[i]++
				}
			}
		}
	}
	return items, apps, nil
}

// countVolumes derives the totals and the phase of the volume part from
// its items.
func countVolumes(v *kbov1.VolumesBackupStatus) {
	v.Total, v.Completed, v.Failed, v.Skipped, v.StoredBytes = int32(len(v.Items)), 0, 0, 0, 0
	active := 0
	for i := range v.Items {
		item := &v.Items[i]
		v.StoredBytes += item.StoredBytes
		switch item.Phase {
		case kbov1.ComponentCompleted:
			v.Completed++
		case kbov1.ComponentFailed, kbov1.ComponentPartiallyFailed:
			v.Failed++
		case kbov1.ComponentSkipped:
			v.Skipped++
		default:
			active++
		}
	}
	switch {
	case active > 0, !hooksSettled(v):
		v.Phase = kbov1.ComponentInProgress
	case v.Failed == 0:
		v.Phase = kbov1.ComponentCompleted
	case v.Completed > 0:
		v.Phase = kbov1.ComponentPartiallyFailed
	default:
		v.Phase = kbov1.ComponentFailed
	}
}

// stepVolumes reads the results of the volume Jobs that run and starts
// waiting ones, up to the run's parallelism, each after the pre-backup
// hooks of the pods that use its claim. A volume read from a snapshot
// counts as running from the moment its snapshot is requested. The
// post-backup hooks of a pod run once each of its claims is captured: read
// to the end, or, for a claim read from a snapshot, once the snapshot is
// ready to use and the Job that reads the claim restored from it exists.
// With hold no further copy starts: the copies that run are read, and the
// post-backup hooks they owe still run.
func (r *BackupReconciler) stepVolumes(ctx context.Context, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut, hold bool) error {
	volumes := backup.Status.Volumes
	if volumes == nil || volumes.Phase.Finished() {
		return nil
	}
	now := r.Config.now()
	parallelism := backup.Spec.Volumes.ParallelismOrDefault()
	r.collectHooks(backup, volumes)
	hookSlots := parallelism - runningHooks(volumes)
	running := 0
	// captured holds the claims ("<namespace>/<claim>") whose data no
	// longer depends on the workload: their snapshot is ready to use.
	captured := map[string]bool{}
	for i := range volumes.Items {
		item := &volumes.Items[i]
		if item.Phase != kbov1.ComponentInProgress {
			continue
		}
		key := types.NamespacedName{Namespace: item.Namespace, Name: jobName(RoleVolumeBackup, string(backup.UID), item.Namespace, item.Name)}
		if item.Method == kbov1.VolumeMethodSnapshot {
			job, err := getJob(ctx, r.Reader, key)
			if err != nil {
				return err
			}
			if job == nil {
				// The snapshot is not read yet: wait for it, then start
				// the Job on a claim restored from it.
				err := r.stepSnapshot(ctx, backup, item, timedOut, func(claim string, taken time.Time) error {
					if err := r.startVolumeJob(ctx, backup, access, expires, item, claim, taken); err != nil {
						return err
					}
					captured[item.Namespace+"/"+item.Name] = item.Phase == kbov1.ComponentInProgress
					return nil
				})
				if err != nil {
					return err
				}
				if item.Phase == kbov1.ComponentInProgress {
					running++
				}
				continue
			}
			// The Job reads the claim restored from the snapshot, which
			// was ready to use when the Job was created.
			captured[item.Namespace+"/"+item.Name] = true
		}
		outcome, err := watchJob(ctx, r.Client, r.Reader, key, timedOut, now)
		if err != nil {
			return err
		}
		if outcome.Done && item.Method == kbov1.VolumeMethodSnapshot {
			// The snapshot has been read, or never will be: it and the
			// claim restored from it go before the item is final.
			if err := r.deleteSnapshotObjects(ctx, item.Namespace, snapshotName(string(backup.UID), item.Namespace, item.Name)); err != nil {
				return err
			}
		}
		switch {
		case !outcome.Done:
			item.Message = outcome.Waiting
			running++
		case outcome.Failure != "":
			item.Phase, item.Message = kbov1.ComponentFailed, clip(outcome.Failure)
		default:
			res := outcome.Result
			item.Phase, item.Message = kbov1.ComponentCompleted, ""
			item.Node = firstNonEmpty(res.Node, outcome.Node, item.Node)
			item.Files, item.Bytes, item.StoredBytes, item.Warnings = res.Files, res.Bytes, res.StoredBytes, res.Warnings
			// The agent makes a full copy when the parent cannot be used.
			item.Type, item.Parent, item.Depth, item.BytesSaved = kbov1.VolumeCopyFull, "", 0, 0
			if res.Parent != "" {
				item.Type, item.Parent, item.Depth, item.BytesSaved = kbov1.VolumeCopyIncremental, res.Parent, res.Depth, res.BytesSaved
			}
			item.Message = hookWarning(volumes, item)
		}
	}
	for i := range volumes.Items {
		item := &volumes.Items[i]
		if item.Phase != kbov1.ComponentPending {
			continue
		}
		if timedOut {
			item.Phase, item.Message = kbov1.ComponentFailed, timedOutMessage
			continue
		}
		if hold {
			continue // the storage cannot be reached: no hook, no copy starts now
		}
		if running >= parallelism {
			break
		}
		failure, waiting := r.preHookGate(backup, volumes, item, &hookSlots, expires.Add(-tokenMargin))
		if failure != "" {
			item.Phase, item.Message = kbov1.ComponentFailed, clip(failure)
			continue
		}
		if waiting != "" {
			item.Message = waiting
			running++ // the hook is the first step of this copy
			continue
		}
		if err := r.startVolume(ctx, backup, access, expires, item); err != nil {
			return err
		}
		if item.Phase == kbov1.ComponentInProgress {
			running++
		}
	}
	r.stepPostHooks(backup, volumes, &hookSlots, captured, false)
	countVolumes(volumes)
	return nil
}

// startVolume starts the copy of one claim: it requests a snapshot of it,
// or creates the Job that reads it live, or records why the claim cannot
// be copied now.
func (r *BackupReconciler) startVolume(ctx context.Context, backup *kbov1.Backup, access *storageAccess, expires time.Time, item *kbov1.VolumeBackupStatus) error {
	var claim corev1.PersistentVolumeClaim
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: item.Namespace, Name: item.Name}, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			item.Phase, item.Message = kbov1.ComponentFailed, "the claim no longer exists"
			return nil
		}
		return err
	}
	// The method is chosen once; a volume whose snapshot failed comes back
	// here with Live.
	if item.Method == "" {
		mode := backup.Spec.Volumes.SnapshotOrDefault()
		if mode == kbov1.VolumeSnapshotNever {
			item.Method = kbov1.VolumeMethodLive
		} else {
			plan, reason, err := r.planSnapshot(ctx, &backup.Spec.Volumes, &claim)
			if err != nil {
				return err
			}
			switch {
			case plan != nil:
				return r.startSnapshot(ctx, backup, item, plan)
			case mode == kbov1.VolumeSnapshotAlways:
				item.Phase, item.Method, item.Message = kbov1.ComponentFailed, kbov1.VolumeMethodSnapshot, clip("cannot snapshot the claim: "+reason)
				return nil
			default:
				item.Method = kbov1.VolumeMethodLive
			}
		}
	}
	return r.startVolumeJob(ctx, backup, access, expires, item, "", time.Time{})
}

// startVolumeJob creates the Job that copies one claim. With source empty
// the Job reads the claim itself, next to the pods that use it; else it
// reads source, the temporary claim restored from the claim's snapshot,
// which no other pod uses; taken is when its VolumeSnapshot was created.
func (r *BackupReconciler) startVolumeJob(ctx context.Context, backup *kbov1.Backup, access *storageAccess, expires time.Time, item *kbov1.VolumeBackupStatus, source string, taken time.Time) error {
	cfg := r.Config
	consumers, err := claimConsumers(ctx, r.Reader, item.Namespace, item.Name)
	if err != nil {
		return err
	}
	node, mounted := "", source
	if source == "" {
		var claim corev1.PersistentVolumeClaim
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: item.Namespace, Name: item.Name}, &claim); err != nil {
			if apierrors.IsNotFound(err) {
				item.Phase, item.Message = kbov1.ComponentFailed, "the claim no longer exists"
				return nil
			}
			return err
		}
		if len(consumers) > 0 && slices.Contains(claim.Spec.AccessModes, corev1.ReadWriteOncePod) {
			item.Phase = kbov1.ComponentFailed
			item.Message = fmt.Sprintf("the claim is ReadWriteOncePod and in use by pod %s: it cannot be mounted a second time", consumers[0].Name)
			return nil
		}
		node, mounted = pinnedNode(consumers), item.Name
	}
	enforce, err := enforcedLevel(ctx, r.Reader, item.Namespace)
	if err != nil {
		return err
	}
	var consumer *corev1.Pod
	if len(consumers) > 0 {
		consumer = &consumers[0]
	}
	// The identity follows the pods of the original claim, also when a
	// copy of it is read.
	identity := volumeIdentity(backup.Spec.Volumes.RunAsOrDefault(), enforce, consumer, item.Name, nil, false)

	prefix := layout.VolumePrefix(backup.Name, item.Namespace, item.Name)
	token, err := access.token(gateway.AccessAdmin, prefix, "backup/"+backup.Name+"/volume/"+item.Namespace+"/"+item.Name, expires)
	if err != nil {
		return err
	}
	if err := r.confirmParent(ctx, backup, item); err != nil {
		return err
	}
	incremental, err := parentEnv(backup, access, expires, item)
	if err != nil {
		return err
	}
	if !taken.IsZero() {
		// The file index tells files that changed just before the
		// snapshot by this time (docs/design.md §5.4).
		incremental = append(incremental, corev1.EnvVar{Name: EnvSnapshotTime, Value: taken.UTC().Format(time.RFC3339)})
	}
	tmp, tmpMount := tmpVolume("tmp", "/tmp")
	job, err := cfg.buildJob(r.Scheme, agentJob{
		Name:      jobName(RoleVolumeBackup, string(backup.UID), item.Namespace, item.Name),
		Namespace: item.Namespace, Role: RoleVolumeBackup, Owner: backup,
		Labels:      backupLabels(backup),
		Annotations: map[string]string{kbov1.AnnotationVolume: item.Namespace + "/" + item.Name},
		Command:     RoleVolumeBackup,
		Env: append(append(gatewayEnv(access, token, prefix),
			corev1.EnvVar{Name: EnvNamespace, Value: item.Namespace},
			corev1.EnvVar{Name: EnvClaim, Value: item.Name},
			corev1.EnvVar{Name: EnvRunAs, Value: identity.RunAs},
			corev1.EnvVar{Name: EnvVolumeMethod, Value: string(item.Method)},
		), incremental...),
		Volumes: []corev1.Volume{tmp, {Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: mounted, ReadOnly: true},
		}}},
		Mounts:            []corev1.VolumeMount{tmpMount, {Name: "data", MountPath: VolumeMountPath, ReadOnly: true}},
		Pod:               identity.Pod,
		Container:         identity.Container,
		Node:              node,
		TolerateAll:       node != "",
		Resources:         backup.Spec.Volumes.Resources,
		PriorityClassName: backup.Spec.PriorityClassName,
		Bandwidth:         bandwidthShare(backup.Spec.Bandwidth, backupAgents(backup)),
		Compression:       backup.Spec.CompressionOrDefault(),
		Deadline:          expires.Add(-tokenMargin).Sub(cfg.now()),
	})
	if err != nil {
		return err
	}
	if err := createJob(ctx, r.Client, job); err != nil {
		return err
	}
	item.Phase, item.Node, item.Message = kbov1.ComponentInProgress, node, ""
	return nil
}

// claimConsumers returns the pods of a namespace that mount the claim and
// can still run, oldest first.
func claimConsumers(ctx context.Context, reader client.Reader, namespace, claim string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list pods of %s: %w", namespace, err)
	}
	var consumers []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		// kbo's own agents are not workloads: a retried agent pod must not
		// make the claim look in use.
		if pod.Labels[kbov1.LabelManagedBy] == kbov1.ManagedByValue {
			continue
		}
		if usesClaim(pod, claim) {
			consumers = append(consumers, *pod)
		}
	}
	slices.SortFunc(consumers, func(a, b corev1.Pod) int {
		return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
	})
	return consumers, nil
}

// pinnedNode returns the node the pods that use a claim run on, when they
// all run on one. A volume that only one node can attach must be read there.
func pinnedNode(consumers []corev1.Pod) string {
	node := ""
	for i := range consumers {
		switch n := consumers[i].Spec.NodeName; {
		case n == "":
		case node == "":
			node = n
		case node != n:
			return "" // used from several nodes: any of them can attach it
		}
	}
	return node
}

// enforcedLevel returns the Pod Security level a namespace enforces.
func enforcedLevel(ctx context.Context, reader client.Reader, namespace string) (string, error) {
	var ns corev1.Namespace
	if err := reader.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return ns.Labels[LabelPodSecurityEnforce], nil
}
