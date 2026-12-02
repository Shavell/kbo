package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// maxIndexSize bounds an index read from a storage.
const maxIndexSize = 32 << 20

// importBackups creates a Backup object for every backup in the storage
// that this cluster does not know: backups another cluster took, or this
// cluster before it was rebuilt. That is what makes them restorable here.
func (r *StorageReconciler) importBackups(ctx context.Context, storage *kbov1.BackupStorage) error {
	log := logf.FromContext(ctx)
	gw, err := r.open(ctx, storage.Name)
	if err != nil {
		return err
	}
	defer gw.Close()

	listing, err := gw.List(ctx, layout.BackupsDir)
	if err != nil {
		return fmt.Errorf("list backups: %w", err)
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
			return err
		}
		index, err := readIndex(ctx, gw, name)
		if errors.Is(err, store.ErrNotFound) {
			continue // a run in progress elsewhere, or one that never finished
		}
		if err != nil {
			log.Error(err, "backup in the storage cannot be imported", "backup", name)
			r.Recorder.Eventf(storage, nil, corev1.EventTypeWarning, "ImportFailed", "Import", "Backup %s cannot be imported: %v", name, err)
			continue
		}
		if err := r.createImported(ctx, storage, index); err != nil {
			return err
		}
		found++
		log.Info("imported backup", "backup", name)
		r.Recorder.Eventf(storage, nil, corev1.EventTypeNormal, "Imported", "Import", "Imported backup %s", name)
	}
	storage.Status.Backups = int32(min(found, 1<<31-1)) //nolint:gosec // bounded
	return nil
}

// readIndex reads and checks the index of a backup.
func readIndex(ctx context.Context, s store.Store, name string) (*layout.Index, error) {
	rc, _, err := s.Get(ctx, layout.IndexKey(name))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxIndexSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxIndexSize {
		return nil, fmt.Errorf("the index is larger than %d bytes", maxIndexSize)
	}
	var index layout.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("the index is not valid JSON: %w", err)
	}
	switch {
	case index.FormatVersion < 1:
		return nil, errors.New("the index has no format version")
	case index.FormatVersion > layout.FormatVersion:
		return nil, fmt.Errorf("the backup uses storage format %d; this version of kbo reads up to format %d", index.FormatVersion, layout.FormatVersion)
	case index.Backup.Name != name:
		return nil, fmt.Errorf("the index describes the backup %q", index.Backup.Name)
	case !index.Backup.Status.Phase.Restorable():
		return nil, fmt.Errorf("the index records the phase %q", index.Backup.Status.Phase)
	}
	return &index, nil
}

// createImported creates the Backup object of an index and sets its status.
func (r *StorageReconciler) createImported(ctx context.Context, storage *kbov1.BackupStorage, index *layout.Index) error {
	labels := map[string]string{}
	for k, v := range index.Backup.Labels {
		labels[k] = v
	}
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
	if err := r.Create(ctx, backup); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create imported backup %s: %w", backup.Name, err)
	}
	backup.Status = index.Backup.Status
	backup.Status.ObservedGeneration = backup.Generation
	if err := r.Status().Update(ctx, backup); err != nil {
		// Without its status the object would look like a new run and
		// start one under the name of an existing backup: take it back.
		_ = r.Delete(ctx, backup)
		return fmt.Errorf("set status of imported backup %s: %w", backup.Name, err)
	}
	return nil
}
