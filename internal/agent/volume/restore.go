package volume

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"log/slog"

	"golang.org/x/sys/unix"

	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// RestoreOptions configure Restore.
type RestoreOptions struct {
	// Target is the directory the volume is mounted at.
	Target string
	// Overwrite allows a restore into a volume that holds files: files of
	// the archive replace files with the same path, other files stay.
	Overwrite bool
	// Log receives progress and every warning; nil discards them.
	Log *slog.Logger
}

// Restore extracts the volume artifact in the directory prefix of s into
// Target. A target that holds files, with Overwrite false, yields
// agent.Skip with the reason and no error. The Result carries the number
// of restored entries (Files), the size of the file contents (Bytes) and
// the number of warnings: attributes the process was not allowed to set.
//
// An error after the first entry leaves what was extracted until then in
// the volume, and says so.
func Restore(ctx context.Context, s store.Store, prefix string, opts RestoreOptions) (agent.Result, error) {
	log := logger(opts.Log)
	target, err := openDir(opts.Target)
	if err != nil {
		return failed(fmt.Errorf("open the volume: %w", err))
	}
	defer target.Close()

	desc, data, err := artifact.Open(ctx, s, prefix)
	if err != nil {
		return failed(err)
	}
	defer data.Close()
	if desc.Kind != layout.KindVolume || desc.Encoding != layout.EncodingTarZstd {
		return failed(fmt.Errorf("%s holds an artifact of kind %q (%s), not the archive of a volume", prefix, desc.Kind, desc.Encoding))
	}
	if !opts.Overwrite {
		found, err := firstEntry(target)
		if err != nil {
			return failed(fmt.Errorf("list the volume: %w", err))
		}
		if found != "" {
			return agent.Skip(fmt.Sprintf("the volume is not empty (it holds %q) and overwrite is not set", found)), nil
		}
	}

	log.Info("restoring the volume", "target", opts.Target, "prefix", prefix, "overwrite", opts.Overwrite)
	r := &restorer{
		ctx:       ctx,
		warn:      &warnings{log: log},
		top:       target,
		overwrite: opts.Overwrite,
		xattrs:    target.procUsable(),
		dest:      chain{top: target},
		sources:   chain{top: target},
		buf:       make([]byte, copyBufferSize),
		zeros:     make([]byte, copyBufferSize),
	}
	defer r.close()

	err = r.extractAll(data)
	// Directories get their final mode and time also after a failure, so
	// that what was extracted is as the archive says. A cancelled restore
	// has no time left for it.
	if ctx.Err() == nil {
		r.finishDirs()
	}
	if err == nil {
		// The restore is reported as done; make sure it is on the disk.
		if err = retry(func() error { return unix.Syncfs(target.fd()) }); err != nil {
			err = fmt.Errorf("flush the volume to its disk: %w", err)
		}
	}
	if err != nil {
		if r.entries > 0 || r.dest.created {
			err = fmt.Errorf("the volume holds a partial restore of %d entries: %w", r.entries, err)
		}
		return failed(err)
	}
	log.Info("restored the volume", "entries", r.entries, "bytes", r.bytes, "warnings", r.warn.count)
	return agent.Result{OK: true, Files: r.entries, Bytes: r.bytes, Warnings: r.warn.total()}, nil
}

// firstEntry returns the name of something the volume holds, or "" for an
// empty volume. A directory lost+found at the top does not count.
func firstEntry(d *dir) (string, error) {
	for {
		names, err := d.file.Readdirnames(16)
		for _, name := range names {
			if name == lostAndFound {
				if info, err := d.root.Lstat(name); err == nil && info.IsDir() {
					continue
				}
			}
			return name, nil
		}
		if err == io.EOF {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
}

// extractAll extracts every entry of the archive read from data.
func (r *restorer) extractAll(data io.Reader) error {
	tr := tar.NewReader(data)
	for {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if err := r.extract(hdr, tr); err != nil {
			return fmt.Errorf("entry %q: %w", hdr.Name, err)
		}
	}
	// The tar reader stops at the end marker of the archive. The checksum
	// of the artifact is verified where its data ends, which is later.
	if _, err := io.Copy(io.Discard, data); err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	return nil
}
