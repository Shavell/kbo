package volume

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
	// given; Backup fills in Entries, FileBytes, Files and Incremental.
	Details layout.VolumeDetails
	// Version is the kbo version, for the descriptor.
	Version string
	// Artifact tunes how the archive is stored.
	Artifact artifact.Options
	// Parent, when set, makes the copy incremental: only what changed
	// since the parent's copy is archived. A parent that cannot be used
	// yields a full copy and a warning.
	Parent *Parent
	// ChangeDetection is ChangeDetectionMetadata (when empty) or
	// ChangeDetectionContent.
	ChangeDetection string
	// ContentsAt is when the contents of Source were captured, for a
	// snapshot: not later than the moment the snapshot was taken. Zero
	// for a live volume, whose files are captured as they are read.
	ContentsAt time.Time
	// Log receives progress and every warning; nil discards them.
	Log *slog.Logger

	// afterStat runs for every entry after it was examined and before it
	// is opened, with its path in the volume. Tests change the tree there,
	// the way a workload does while its volume is read.
	afterStat func(rel string)
	// now replaces the clock that tells recently changed files.
	now func() time.Time
}

// Backup archives the tree below Source as the volume artifact in the
// directory prefix of s, with its file index. The Result carries the
// number of archived entries (Files), the size of the archived file
// contents (Bytes), the stored size and the number of warnings; for an
// incremental copy also the parent, the depth in the chain and the size of
// the contents left to the parent chain. The first warnings are in the
// descriptor. An error means the artifact has no descriptor and does not
// exist for readers.
func Backup(ctx context.Context, s store.Store, prefix string, opts BackupOptions) (agent.Result, error) {
	log := logger(opts.Log)
	src, err := openDir(opts.Source)
	if err != nil {
		return failed(fmt.Errorf("open the volume: %w", err))
	}
	defer src.Close()

	var fallback string
	if opts.Parent != nil {
		parent, err := openParent(ctx, opts.Parent, &opts.Details)
		if err == nil {
			log.Info("archiving the changes since the parent copy", "parent", opts.Parent.Backup)
			var result agent.Result
			if result, err = backup(ctx, s, prefix, src, opts, parent, ""); !errors.Is(err, errParent) {
				return result, err
			}
		}
		if ctx.Err() != nil {
			return failed(ctx.Err())
		}
		fallback = fmt.Sprintf("the parent copy in backup %s cannot be used, so this is a full copy: %v", opts.Parent.Backup, err)
		log.Warn("making a full copy instead of an incremental one", "parent", opts.Parent.Backup, "error", err.Error())
	}
	return backup(ctx, s, prefix, src, opts, nil, fallback)
}

// backup makes one attempt at the copy: incremental with parent, full
// without. fallback is a warning to record first.
func backup(ctx context.Context, s store.Store, prefix string, src *dir, opts BackupOptions, parent *parentIndex, fallback string) (agent.Result, error) {
	log := logger(opts.Log)
	defer parent.close()
	if _, err := src.file.Seek(0, 0); err != nil {
		return failed(fmt.Errorf("read the volume: %w", err))
	}
	w, err := artifact.NewWriter(ctx, s, prefix, layout.VolumeName, opts.Artifact)
	if err != nil {
		return failed(err)
	}
	writers := []*artifact.Writer{w}
	abort := func() {
		for _, w := range writers {
			w.Abort()
		}
	}
	files, err := artifact.NewStream(ctx, s, prefix, layout.FilesName, opts.Artifact)
	if err != nil {
		abort()
		return failed(err)
	}
	writers = append(writers, files)
	index := &fileIndex{files: files}
	if parent != nil {
		deletions, err := artifact.NewStream(ctx, s, prefix, layout.DeletionsName, opts.Artifact)
		if err != nil {
			abort()
			return failed(err)
		}
		writers = append(writers, deletions)
		index.deletions, index.parent, index.layer = deletions, parent, parent.depth+1
	}

	log.Info("archiving the volume", "source", opts.Source, "prefix", prefix, "incremental", parent != nil)
	a := &archiver{
		ctx:        ctx,
		tw:         tar.NewWriter(w),
		warn:       &warnings{log: log},
		afterStat:  opts.afterStat,
		now:        opts.now,
		contentsAt: opts.ContentsAt,
		index:      index,
		hashAll:    opts.ChangeDetection == ChangeDetectionContent,
		links:      make(map[inode]string),
		emitted:    make(map[inode]bool),
		buf:        make([]byte, copyBufferSize),
		sum:        sha256.New(),
	}
	if fallback != "" {
		a.warn.add("", "%s", fallback)
	}
	if err := a.archive(src); err != nil {
		abort()
		return failed(err)
	}

	details := opts.Details
	details.Entries = a.entries
	details.FileBytes = a.fileBytes
	filesStream, err := files.Finish()
	if err != nil {
		abort()
		return failed(err)
	}
	filesStream.Entries = index.entries
	details.Files = &filesStream
	version := layout.BaseFormatVersion
	if parent != nil {
		deletions, err := writers[2].Finish()
		if err != nil {
			abort()
			return failed(err)
		}
		deletions.Entries = index.deleted
		changeDetection := opts.ChangeDetection
		if changeDetection == "" {
			changeDetection = ChangeDetectionMetadata
		}
		details.Incremental = &layout.IncrementalDetails{
			Parent:            opts.Parent.Backup,
			ParentSHA256:      parent.desc.SHA256,
			ParentFilesSHA256: parent.desc.Volume.Files.SHA256,
			Depth:             index.layer,
			ChangeDetection:   changeDetection,
			Deletions:         &deletions,
			UnchangedEntries:  a.unchangedEntries,
			UnchangedBytes:    a.unchangedBytes,
		}
		version = layout.IncrementalFormatVersion
	}
	desc, err := w.Commit(layout.Artifact{
		FormatVersion: version,
		Kind:          layout.KindVolume,
		Encoding:      layout.EncodingTarZstd,
		Version:       opts.Version,
		WarningCount:  a.warn.count,
		Warnings:      a.warn.texts,
		Volume:        &details,
	})
	if err != nil {
		return failed(err)
	}
	log.Info("archived the volume", "entries", a.entries, "bytes", a.fileBytes,
		"storedBytes", desc.StoredBytes, "warnings", a.warn.count,
		"unchangedEntries", a.unchangedEntries, "unchangedBytes", a.unchangedBytes)
	result := agent.Result{
		OK:          true,
		Files:       a.entries,
		Bytes:       a.fileBytes,
		StoredBytes: desc.StoredBytes + filesStream.StoredBytes,
		Warnings:    a.warn.total(),
	}
	if inc := details.Incremental; inc != nil {
		result.Parent, result.Depth, result.BytesSaved = inc.Parent, int32(inc.Depth), inc.UnchangedBytes
		result.StoredBytes += inc.Deletions.StoredBytes
	}
	return result, nil
}
