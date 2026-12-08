package volume

import (
	"archive/tar"
	"context"
	"fmt"
	"log/slog"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// BackupOptions configure Backup.
type BackupOptions struct {
	// Source is the directory the volume is mounted at.
	Source string
	// Details go into the descriptor: Namespace, Claim, Node and RunAs as
	// given; Backup fills in Entries and FileBytes.
	Details layout.VolumeDetails
	// Version is the kbo version, for the descriptor.
	Version string
	// Artifact tunes how the archive is stored.
	Artifact artifact.Options
	// Log receives progress and every warning; nil discards them.
	Log *slog.Logger

	// afterStat runs for every entry after it was examined and before it
	// is opened, with its path in the volume. Tests change the tree there,
	// the way a workload does while its volume is read.
	afterStat func(rel string)
}

// Backup archives the tree below Source as the volume artifact in the
// directory prefix of s. The Result carries the number of entries (Files),
// the size of the file contents (Bytes), the stored size and the number of
// warnings; the first warnings are in the descriptor. An error means the
// artifact has no descriptor and does not exist for readers.
func Backup(ctx context.Context, s store.Store, prefix string, opts BackupOptions) (agent.Result, error) {
	log := logger(opts.Log)
	src, err := openDir(opts.Source)
	if err != nil {
		return failed(fmt.Errorf("open the volume: %w", err))
	}
	defer src.Close()

	w, err := artifact.NewWriter(ctx, s, prefix, layout.VolumeName, opts.Artifact)
	if err != nil {
		return failed(err)
	}
	log.Info("archiving the volume", "source", opts.Source, "prefix", prefix)
	a := &archiver{
		ctx:       ctx,
		tw:        tar.NewWriter(w),
		warn:      &warnings{log: log},
		afterStat: opts.afterStat,
		links:     make(map[inode]string),
		buf:       make([]byte, copyBufferSize),
	}
	if err := a.archive(src); err != nil {
		w.Abort()
		return failed(err)
	}

	details := opts.Details
	details.Entries = a.entries
	details.FileBytes = a.fileBytes
	desc, err := w.Commit(layout.Artifact{
		Kind:         layout.KindVolume,
		Encoding:     layout.EncodingTarZstd,
		Version:      opts.Version,
		WarningCount: a.warn.count,
		Warnings:     a.warn.texts,
		Volume:       &details,
	})
	if err != nil {
		return failed(err)
	}
	log.Info("archived the volume", "entries", a.entries, "bytes", a.fileBytes,
		"storedBytes", desc.StoredBytes, "warnings", a.warn.count)
	return agent.Result{
		OK:          true,
		Files:       a.entries,
		Bytes:       a.fileBytes,
		StoredBytes: desc.StoredBytes,
		Warnings:    a.warn.total(),
	}, nil
}
