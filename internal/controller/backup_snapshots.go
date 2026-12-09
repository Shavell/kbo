package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// The CSI snapshot API (snapshot.storage.k8s.io/v1). It is a set of
// CustomResourceDefinitions a cluster may not have, so kbo reads and writes
// it as unstructured objects, always from the API server: the operator's
// cache has no informer for it.
const (
	snapshotGroup   = "snapshot.storage.k8s.io"
	snapshotVersion = "v1"
	// annotationDefaultSnapshotClass marks the default VolumeSnapshotClass
	// of a driver.
	annotationDefaultSnapshotClass = "snapshot.storage.kubernetes.io/is-default-class"
	// annotationStorageClass and annotationSize on a VolumeSnapshot kbo
	// made carry the StorageClass and the size of the temporary claim that
	// is restored from it, as they were when the snapshot was taken.
	annotationStorageClass = kbov1.GroupName + "/storage-class"
	annotationSize         = kbov1.GroupName + "/size"
)

var (
	volumeSnapshotGVK      = schema.GroupVersionKind{Group: snapshotGroup, Version: snapshotVersion, Kind: "VolumeSnapshot"}
	volumeSnapshotClassGVK = schema.GroupVersionKind{Group: snapshotGroup, Version: snapshotVersion, Kind: "VolumeSnapshotClass"}
)

// snapshotPlan is how one claim is snapshotted.
type snapshotPlan struct {
	// Class is the VolumeSnapshotClass of the snapshot.
	Class string
	// StorageClass provisions the temporary claim restored from it.
	StorageClass string
	// Size requested for the temporary claim, at least the claim's.
	Size resource.Quantity
}

// snapshotName returns the name of the VolumeSnapshot and of the temporary
// claim kbo creates to read one claim of a run. Both live in the claim's
// namespace; the name is the same at every reconcile.
func snapshotName(backupUID, namespace, claim string) string {
	return "kbo-snapshot-" + shortHash(10, backupUID, namespace, claim)
}

// snapshotLabels are on every VolumeSnapshot and temporary claim of a run.
func snapshotLabels(backup *kbov1.Backup) map[string]string {
	labels := commonLabels(RoleVolumeSnapshot)
	labels[kbov1.LabelBackup] = backup.Name
	return labels
}

// notServed reports an error that means the snapshot API does not exist in
// the cluster: no kind of that name is known, or the resource is gone.
func notServed(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}

// planSnapshot decides whether a claim can be read from a snapshot. It
// returns the plan, or the reason the claim cannot be snapshotted.
func (r *BackupReconciler) planSnapshot(ctx context.Context, spec *kbov1.VolumesBackupSpec, claim *corev1.PersistentVolumeClaim) (*snapshotPlan, string, error) {
	if claim.Spec.VolumeName == "" {
		return nil, "the claim is not bound to a volume", nil
	}
	var pv corev1.PersistentVolume
	if err := r.Reader.Get(ctx, types.NamespacedName{Name: claim.Spec.VolumeName}, &pv); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("its PersistentVolume %s does not exist", claim.Spec.VolumeName), nil
		}
		return nil, "", fmt.Errorf("read volume %s: %w", claim.Spec.VolumeName, err)
	}
	if pv.Spec.CSI == nil {
		return nil, "it is not a CSI volume", nil
	}
	driver := pv.Spec.CSI.Driver
	storageClass := firstNonEmpty(ptr.Deref(claim.Spec.StorageClassName, ""), pv.Spec.StorageClassName)
	if storageClass == "" {
		return nil, "it has no StorageClass to provision a claim from the snapshot with", nil
	}

	var classes unstructured.UnstructuredList
	classes.SetGroupVersionKind(volumeSnapshotClassGVK.GroupVersion().WithKind(volumeSnapshotClassGVK.Kind + "List"))
	if err := r.Reader.List(ctx, &classes); err != nil {
		if notServed(err) {
			return nil, "the VolumeSnapshot API (" + snapshotGroup + "/" + snapshotVersion + ") is not served", nil
		}
		if apierrors.IsForbidden(err) {
			// A ClusterRole older than snapshots, or one of the
			// administrator's own: no snapshot can be taken, and a
			// retry would not change that.
			return nil, "the operator may not list VolumeSnapshotClasses", nil
		}
		return nil, "", fmt.Errorf("list VolumeSnapshotClasses: %w", err)
	}
	class, reason := pickSnapshotClass(classes.Items, driver, spec.SnapshotClassName)
	if class == "" {
		return nil, reason, nil
	}

	size := pv.Spec.Capacity[corev1.ResourceStorage]
	if requested, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]; ok && requested.Cmp(size) > 0 {
		size = requested
	}
	if size.IsZero() {
		return nil, "the size of the volume is unknown", nil
	}
	return &snapshotPlan{Class: class, StorageClass: storageClass, Size: size}, "", nil
}

// pickSnapshotClass returns the VolumeSnapshotClass for a CSI driver: the
// one named, which must be the driver's, or else the driver's class
// annotated as the default, or else the driver's first class by name.
func pickSnapshotClass(classes []unstructured.Unstructured, driver, named string) (string, string) {
	var candidates []string
	defaults := map[string]bool{}
	for i := range classes {
		c := &classes[i]
		d, _, _ := unstructured.NestedString(c.Object, "driver")
		if named != "" && c.GetName() == named {
			if d != driver {
				return "", fmt.Sprintf("VolumeSnapshotClass %s is for driver %s, the volume's driver is %s", named, d, driver)
			}
			return named, ""
		}
		if d == driver && c.GetDeletionTimestamp() == nil {
			candidates = append(candidates, c.GetName())
			defaults[c.GetName()] = c.GetAnnotations()[annotationDefaultSnapshotClass] == "true"
		}
	}
	switch {
	case named != "":
		return "", fmt.Sprintf("VolumeSnapshotClass %s does not exist", named)
	case len(candidates) == 0:
		return "", "no VolumeSnapshotClass is for its driver " + driver
	}
	slices.Sort(candidates)
	for _, name := range candidates {
		if defaults[name] {
			return name, ""
		}
	}
	return candidates[0], ""
}

// startSnapshot creates the VolumeSnapshot of a claim. One that exists
// already is this run's own: its name is derived from the run.
func (r *BackupReconciler) startSnapshot(ctx context.Context, backup *kbov1.Backup, item *kbov1.VolumeBackupStatus, plan *snapshotPlan) error {
	vs := &unstructured.Unstructured{}
	vs.SetGroupVersionKind(volumeSnapshotGVK)
	vs.SetNamespace(item.Namespace)
	vs.SetName(snapshotName(string(backup.UID), item.Namespace, item.Name))
	vs.SetLabels(snapshotLabels(backup))
	vs.SetAnnotations(map[string]string{
		kbov1.AnnotationVolume: item.Namespace + "/" + item.Name,
		annotationStorageClass: plan.StorageClass,
		annotationSize:         plan.Size.String(),
	})
	vs.Object["spec"] = map[string]any{
		"volumeSnapshotClassName": plan.Class,
		"source":                  map[string]any{"persistentVolumeClaimName": item.Name},
	}
	if err := controllerutil.SetControllerReference(backup, vs, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, vs); err != nil && !apierrors.IsAlreadyExists(err) {
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || notServed(err) {
			// Refused for good (a quota, a policy, the API went away).
			r.snapshotUnavailable(backup, item, "the VolumeSnapshot was refused: "+err.Error())
			return nil
		}
		return fmt.Errorf("create VolumeSnapshot %s/%s: %w", vs.GetNamespace(), vs.GetName(), err)
	}
	item.Phase, item.Method, item.Node = kbov1.ComponentInProgress, kbov1.VolumeMethodSnapshot, ""
	item.Message = "waiting for VolumeSnapshot " + vs.GetName() + " to be ready to use"
	return nil
}

// getSnapshot reads a VolumeSnapshot from the API server; nil when it
// does not exist or the API is not served.
func getSnapshot(ctx context.Context, reader client.Reader, namespace, name string) (*unstructured.Unstructured, error) {
	vs := &unstructured.Unstructured{}
	vs.SetGroupVersionKind(volumeSnapshotGVK)
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, vs); err != nil {
		if notServed(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read VolumeSnapshot %s/%s: %w", namespace, name, err)
	}
	return vs, nil
}

// stepSnapshot moves a volume whose snapshot was requested and whose Job
// does not exist yet: it waits for the snapshot, then creates the
// temporary claim and the Job that reads it. startJob gets the claim and
// when the VolumeSnapshot object was created, which is not later than the
// moment the snapshot captured the volume.
func (r *BackupReconciler) stepSnapshot(ctx context.Context, backup *kbov1.Backup, item *kbov1.VolumeBackupStatus, timedOut bool, startJob func(claim string, taken time.Time) error) error {
	name := snapshotName(string(backup.UID), item.Namespace, item.Name)
	if timedOut {
		item.Phase, item.Message = kbov1.ComponentFailed, timedOutMessage
		return r.deleteSnapshotObjects(ctx, item.Namespace, name)
	}
	vs, err := getSnapshot(ctx, r.Reader, item.Namespace, name)
	if err != nil {
		return err
	}
	if vs == nil || vs.GetDeletionTimestamp() != nil {
		if err := r.deleteSnapshotObjects(ctx, item.Namespace, name); err != nil {
			return err
		}
		r.snapshotUnavailable(backup, item, "the VolumeSnapshot disappeared before it was read")
		return nil
	}
	if msg, _, _ := unstructured.NestedString(vs.Object, "status", "error", "message"); msg != "" {
		if err := r.deleteSnapshotObjects(ctx, item.Namespace, name); err != nil {
			return err
		}
		r.snapshotUnavailable(backup, item, "the VolumeSnapshot failed: "+msg)
		return nil
	}
	if ready, _, _ := unstructured.NestedBool(vs.Object, "status", "readyToUse"); !ready {
		item.Message = "waiting for VolumeSnapshot " + name + " to be ready to use"
		return nil
	}

	claim, err := r.temporaryClaim(backup, vs)
	if err != nil {
		return err
	}
	if err := r.Create(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			if err := r.deleteSnapshotObjects(ctx, item.Namespace, name); err != nil {
				return err
			}
			r.snapshotUnavailable(backup, item, "the claim restored from the snapshot was refused: "+err.Error())
			return nil
		}
		return fmt.Errorf("create claim %s/%s: %w", claim.Namespace, claim.Name, err)
	}
	if err := startJob(claim.Name, vs.GetCreationTimestamp().Time); err != nil {
		return err
	}
	item.Message = ""
	return nil
}

// temporaryClaim returns the claim restored from a ready VolumeSnapshot.
// It carries the exclude annotation, so that no other backup selects it.
func (r *BackupReconciler) temporaryClaim(backup *kbov1.Backup, vs *unstructured.Unstructured) (*corev1.PersistentVolumeClaim, error) {
	annotations := vs.GetAnnotations()
	size, err := resource.ParseQuantity(annotations[annotationSize])
	if err != nil {
		return nil, fmt.Errorf("VolumeSnapshot %s/%s: size %q: %w", vs.GetNamespace(), vs.GetName(), annotations[annotationSize], err)
	}
	if raw, _, _ := unstructured.NestedString(vs.Object, "status", "restoreSize"); raw != "" {
		if restore, err := resource.ParseQuantity(raw); err == nil && restore.Cmp(size) > 0 {
			size = restore
		}
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: vs.GetNamespace(),
			Name:      vs.GetName(),
			Labels:    snapshotLabels(backup),
			Annotations: map[string]string{
				kbov1.AnnotationVolume:  annotations[kbov1.AnnotationVolume],
				kbov1.AnnotationExclude: "true",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: new(annotations[annotationStorageClass]),
			VolumeMode:       ptr.To(corev1.PersistentVolumeFilesystem),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: new(snapshotGroup), Kind: volumeSnapshotGVK.Kind, Name: vs.GetName(),
			},
		},
	}
	if err := controllerutil.SetControllerReference(backup, claim, r.Scheme); err != nil {
		return nil, err
	}
	return claim, nil
}

// snapshotUnavailable handles a volume whose snapshot cannot be taken or
// used: with Always the volume fails, with IfAvailable it is read live.
func (r *BackupReconciler) snapshotUnavailable(backup *kbov1.Backup, item *kbov1.VolumeBackupStatus, reason string) {
	if backup.Spec.Volumes.SnapshotOrDefault() == kbov1.VolumeSnapshotAlways {
		item.Phase, item.Method, item.Message = kbov1.ComponentFailed, kbov1.VolumeMethodSnapshot, clip("cannot snapshot the claim: "+reason)
		return
	}
	item.Phase, item.Method, item.Message = kbov1.ComponentPending, kbov1.VolumeMethodLive, ""
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, nil, corev1.EventTypeWarning, "SnapshotUnavailable", "Backup",
			"Volume %s/%s is read live: %s", item.Namespace, item.Name, clip(reason))
	}
}

// deleteSnapshotObjects deletes the temporary claim and the VolumeSnapshot
// of one volume. Missing ones are fine.
func (r *BackupReconciler) deleteSnapshotObjects(ctx context.Context, namespace, name string) error {
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := r.Delete(ctx, claim); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete claim %s/%s: %w", namespace, name, err)
	}
	vs := &unstructured.Unstructured{}
	vs.SetGroupVersionKind(volumeSnapshotGVK)
	vs.SetNamespace(namespace)
	vs.SetName(name)
	if err := r.Delete(ctx, vs); err != nil && !notServed(err) {
		return fmt.Errorf("delete VolumeSnapshot %s/%s: %w", namespace, name, err)
	}
	return nil
}

// removeSnapshots deletes every VolumeSnapshot and temporary claim a run
// created that is still there. It runs when the run finishes and when the
// Backup is deleted, so that nothing is left behind even when a volume's
// own clean-up was interrupted; owner references cover the rest.
func (r *BackupReconciler) removeSnapshots(ctx context.Context, backup *kbov1.Backup) error {
	if backup.UID == "" {
		return nil
	}
	selector := client.MatchingLabels{kbov1.LabelManagedBy: kbov1.ManagedByValue, kbov1.LabelComponent: RoleVolumeSnapshot, kbov1.LabelBackup: backup.Name}
	var claims corev1.PersistentVolumeClaimList
	if err := r.Reader.List(ctx, &claims, selector); err != nil {
		return fmt.Errorf("list temporary claims: %w", err)
	}
	var leftovers []types.NamespacedName
	for i := range claims.Items {
		if ownedBy(&claims.Items[i], backup.UID) {
			leftovers = append(leftovers, client.ObjectKeyFromObject(&claims.Items[i]))
		}
	}
	var snapshots unstructured.UnstructuredList
	snapshots.SetGroupVersionKind(volumeSnapshotGVK.GroupVersion().WithKind(volumeSnapshotGVK.Kind + "List"))
	// Without the API, or without the right to see VolumeSnapshots (a
	// ClusterRole older than snapshots), the run cannot have used any; an
	// error here would hold up every finish and the Backup's deletion.
	if err := r.Reader.List(ctx, &snapshots, selector); err != nil && !notServed(err) && !apierrors.IsForbidden(err) {
		return fmt.Errorf("list VolumeSnapshots: %w", err)
	}
	for i := range snapshots.Items {
		if key := client.ObjectKeyFromObject(&snapshots.Items[i]); ownedBy(&snapshots.Items[i], backup.UID) && !slices.Contains(leftovers, key) {
			leftovers = append(leftovers, key)
		}
	}
	for _, key := range leftovers {
		if err := r.deleteSnapshotObjects(ctx, key.Namespace, key.Name); err != nil {
			return err
		}
	}
	return nil
}

// ownedBy reports whether the controller of an object has the given UID.
func ownedBy(obj metav1.Object, uid types.UID) bool {
	owner := metav1.GetControllerOf(obj)
	return owner != nil && owner.UID == uid
}

// mayHaveSnapshots reports whether a run may have created VolumeSnapshots
// or temporary claims. It does not go by the volumes' methods: a snapshot
// requested by a reconcile whose status update was lost, and then given up
// for a live copy, has no item with the Snapshot method.
func mayHaveSnapshots(backup *kbov1.Backup) bool {
	return backup.Status.Volumes != nil && backup.Spec.Volumes.SnapshotOrDefault() != kbov1.VolumeSnapshotNever
}
