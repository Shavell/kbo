package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// importBackups creates a Backup object for every backup in the storage
// that this cluster does not know: backups another cluster took, or this
// cluster before it was rebuilt. That is what makes them restorable here.
// It returns how many of them are encrypted although the storage has no
// spec.encryption: their indexes come back as ciphertext.
func (r *StorageReconciler) importBackups(ctx context.Context, storage *kbov1.BackupStorage) (encrypted int, err error) {
	log := logf.FromContext(ctx)
	gw, err := r.open(ctx, storage.Name)
	if err != nil {
		return 0, err
	}
	defer gw.Close()

	listing, err := gw.List(ctx, layout.BackupsDir)
	if err != nil {
		return 0, fmt.Errorf("list backups: %w", err)
	}
	found := 0
	for _, dir := range listing.Prefixes {
		name := path.Base(dir)
		if len(validation.IsDNS1123Subdomain(name)) > 0 || len(name) > 63 {
			continue // not a name a Backup can have
		}
		var existing kbov1.Backup
		err := r.Get(ctx, types.NamespacedName{Name: name}, &existing)
		if err == nil {
			if existing.Spec.StorageRef.Name == storage.Name && existing.Status.Phase.Restorable() {
				found++
			}
			continue
		}
		if !apierrors.IsNotFound(err) {
			return 0, err
		}
		index, err := readIndex(ctx, gw, name)
		if errors.Is(err, store.ErrNotFound) {
			continue // a run in progress elsewhere, or one that never finished
		}
		if errors.Is(err, layout.ErrEncrypted) && storage.Spec.Encryption == nil {
			encrypted++ // the storage's status says so, once for all of them
			continue
		}
		if err != nil {
			log.Error(err, "backup in the storage cannot be imported", "backup", name)
			r.Recorder.Eventf(storage, nil, corev1.EventTypeWarning, "ImportFailed", "Import", "Backup %s cannot be imported: %v", name, err)
			continue
		}
		if exp := index.Backup.Status.ExpiresAt; exp != nil && exp.Time.Before(r.Config.now()) {
			continue // expired; its data was retained on purpose
		}
		if err := r.createImported(ctx, storage, index); err != nil {
			return 0, err
		}
		found++
		log.Info("imported backup", "backup", name)
		r.Recorder.Eventf(storage, nil, corev1.EventTypeNormal, "Imported", "Import", "Imported backup %s", name)
	}
	storage.Status.Backups = int32(min(found, 1<<31-1))
	return encrypted, nil
}

// readIndex reads the index of a backup that can be restored.
func readIndex(ctx context.Context, s store.Store, name string) (*layout.Index, error) {
	index, err := layout.ReadIndex(ctx, s, name)
	if err != nil {
		return nil, err
	}
	if !index.Backup.Status.Phase.Restorable() {
		return nil, fmt.Errorf("the index records the phase %q", index.Backup.Status.Phase)
	}
	return index, nil
}

// createImported creates the Backup object of an index and sets its status.
func (r *StorageReconciler) createImported(ctx context.Context, storage *kbov1.BackupStorage, index *layout.Index) error {
	labels := map[string]string{}
	maps.Copy(labels, index.Backup.Labels)
	labels[kbov1.LabelImported] = "true"
	backup := &kbov1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:        index.Backup.Name,
			Labels:      labels,
			Annotations: index.Backup.Annotations,
			Finalizers:  []string{kbov1.Finalizer},
		},
		Spec: index.Backup.Spec,
	}
	backup.Spec.StorageRef.Name = storage.Name
	// The data may belong to another cluster: deleting the imported object
	// never deletes it, and it does not expire here.
	backup.Spec.DeletionPolicy = kbov1.DeletionPolicyRetain
	backup.Spec.TTL = nil
	delete(backup.Labels, kbov1.LabelSchedule)
	if err := r.Create(ctx, backup); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create imported backup %s: %w", backup.Name, err)
	}
	backup.Status = index.Backup.Status
	backup.Status.ObservedGeneration = backup.Generation
	// The index keeps the messages whole; the object holds what fits.
	fitStatus(&backup.Status)
	if err := r.Status().Update(ctx, backup); err != nil {
		// Without its status the object would look like a new run and
		// start one under the name of an existing backup: take it back.
		_ = r.Delete(ctx, backup)
		return fmt.Errorf("set status of imported backup %s: %w", backup.Name, err)
	}
	return nil
}
